package providerquota

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

const (
	MaxLeaseTTLSeconds          = 900
	MaxEvidenceTrustSeconds     = 600
	DefaultWriterClaimTTLSec    = 300
	MaxWriterClaimTTLSec        = 900
	cpaWriterClaimPath          = "/v8/management/extensions/writer/claim"
	cpaWriterFencePath          = "/v8/management/extensions/writer/fence"
	cpaRuntimeOverridesBasePath = "/v8/management/routing/runtime-overrides"
)

var (
	// ErrScopeFenced 表示该作用域正在停用或已被封存，禁止继续向 Outbox 入队新租约。
	ErrScopeFenced = errors.New("providerquota: lease scope is fenced and enqueueing is disabled")
	// ErrLeaseTTLNonPositive 表示计算出的有效租约时长 <= 0（策略或重置时间已到期），无需下发租约。
	ErrLeaseTTLNonPositive = errors.New("providerquota: computed lease TTL is non-positive")
)

// ComputeSlotID 按与 CLIProxyAPI internal/routingoverride 对齐的规范算法计算逻辑槽 ID：
// sha256 小写十六进制，字段以 \x00 分隔：
// (server_id, target_kind, target_id, binding_rev, normalized_model_scope, source, reason, constraint_id)。
func ComputeSlotID(serverID, targetKind, targetID, bindingRev, modelScope, source, reason, constraintID string) string {
	normScope := normalizeModelScope(modelScope)
	raw := strings.Join([]string{
		strings.TrimSpace(serverID),
		strings.ToLower(strings.TrimSpace(targetKind)),
		strings.TrimSpace(targetID),
		strings.TrimSpace(bindingRev),
		normScope,
		strings.ToLower(strings.TrimSpace(source)),
		strings.TrimSpace(reason),
		strings.TrimSpace(constraintID),
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ComputeEffectiveDeadlineMS computes the absolute expiration deadline (Unix ms)
// for a lease PUT by taking the minimum of:
// - now + MaxLeaseTTLSeconds (900s)
// - now + evidence validity (min(2 * pollIntervalSec, MaxEvidenceTrustSeconds=600s))
// - policyDeadlineMS (when > 0)
// - writerExpiresAtMS (when > 0)
// - resetAtMS (when non-nil and > 0)
// Returns 0 when any upper bound has already elapsed (<= nowMS).
func ComputeEffectiveDeadlineMS(
	pollIntervalSec int,
	policyDeadlineMS int64,
	writerExpiresAtMS int64,
	resetAtMS *int64,
	nowMS int64,
) int64 {
	deadline := nowMS + int64(MaxLeaseTTLSeconds)*1000

	if pollIntervalSec <= 0 {
		pollIntervalSec = DefaultPollIntervalSec
	}
	evidenceTrustSec := pollIntervalSec * 2
	if evidenceTrustSec > MaxEvidenceTrustSeconds {
		evidenceTrustSec = MaxEvidenceTrustSeconds
	}
	evidenceDeadline := nowMS + int64(evidenceTrustSec)*1000
	if evidenceDeadline < deadline {
		deadline = evidenceDeadline
	}

	if policyDeadlineMS > 0 {
		if policyDeadlineMS <= nowMS {
			return 0
		}
		if policyDeadlineMS < deadline {
			deadline = policyDeadlineMS
		}
	}

	if writerExpiresAtMS > 0 {
		if writerExpiresAtMS <= nowMS {
			return 0
		}
		if writerExpiresAtMS < deadline {
			deadline = writerExpiresAtMS
		}
	}

	if resetAtMS != nil && *resetAtMS > 0 {
		if *resetAtMS <= nowMS {
			return 0
		}
		if *resetAtMS < deadline {
			deadline = *resetAtMS
		}
	}

	if deadline <= nowMS {
		return 0
	}
	return deadline
}

// ComputeLeaseTTLSeconds computes the bounded lease TTL in seconds (<= 900s)
// from ComputeEffectiveDeadlineMS. Returns 0 when remaining lifetime is < 1s.
func ComputeLeaseTTLSeconds(
	pollIntervalSec int,
	policyDeadlineMS int64,
	writerExpiresAtMS int64,
	resetAtMS *int64,
	nowMS int64,
) int {
	effectiveDeadlineMS := ComputeEffectiveDeadlineMS(pollIntervalSec, policyDeadlineMS, writerExpiresAtMS, resetAtMS, nowMS)
	if effectiveDeadlineMS <= nowMS {
		return 0
	}
	rem := int((effectiveDeadlineMS - nowMS) / 1000)
	if rem <= 0 {
		return 0
	}
	if rem > MaxLeaseTTLSeconds {
		return MaxLeaseTTLSeconds
	}
	return rem
}

// requiresAlternativeForAction enforces F13 3-tier safety: both cooldown and
// deprioritize MUST pass RequireAlternative=true so the last healthy eligible
// candidate is never removed.
func requiresAlternativeForAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case AutoActionCooldown, AutoActionDeprioritize:
		return true
	default:
		return false
	}
}

// LeasePutInput 描述入队一条运行时租约创建/续期请求的参数。
type LeasePutInput struct {
	InstallationID     string
	ConnectionID       string
	ServerID           string
	BootID             string
	ConnectionEpoch    uint64
	PolicyRev          uint64
	TargetKind         string
	TargetID           string
	BindingRev         string
	ModelScope         string
	Source             string
	Reason             string
	ConstraintID       string
	Action             string
	PollIntervalSec    int
	PolicyDeadlineMS   int64
	ResetAtMS          *int64
	RequireAlternative bool
}

// LeaseDeleteInput 描述入队一条运行时租约立即撤销请求的参数。
type LeaseDeleteInput struct {
	InstallationID string
	ConnectionID   string
	ServerID       string
	BootID         string
	SlotID         string
	TargetKind     string
	TargetID       string
	BindingRev     string
	ModelScope     string
	Source         string
	Reason         string
	ConstraintID   string
	Action         string
	PolicyRev      uint64
}

// FenceRequest 描述停用自动动作或切换网关前的封存请求。
type FenceRequest struct {
	InstallationID string `json:"installation_id,omitempty"`
	ConnectionID   string `json:"connection_id,omitempty"`
	Source         string `json:"source,omitempty"`
	TargetKind     string `json:"target_kind,omitempty"`
	TargetID       string `json:"target_id,omitempty"`
	RevokeAll      bool   `json:"revoke_all,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// FenceResult 描述封存与撤销后的状态（明确区分 CPA 已确认 fenced 与断联 pending_reconcile）。
type FenceResult struct {
	Status           string `json:"status"`
	ReconcileStatus  string `json:"reconcile_status"`
	FencedEpoch      uint64 `json:"fenced_epoch"`
	RevokedSlots     int    `json:"revoked_slots"`
	CancelledOutbox  int64  `json:"cancelled_outbox"`
	PendingReconcile bool   `json:"pending_reconcile"`
	FencedAtMS       int64  `json:"fenced_at_ms,omitempty"`
	ErrorMessage     string `json:"error_message,omitempty"`
}

// FreshEvidenceChecker 供 TTL/2 续期检查当前槽位是否仍具备更新后的合格耗尽证据。
type FreshEvidenceChecker func(ctx context.Context, slot extquota.LeaseSlotRecord) (stillExhausted bool, pollIntervalSec int, resetAtMS *int64, err error)

type outboxEpochAnchor struct {
	InstallationID  string
	ConnectionID    string
	ConnectionEpoch uint64
}

// LeaseOutboxWorker 管理 CPA writer_epoch 租用、单调 Outbox 投递、TTL/2 凭证续期与停用前封存。
type LeaseOutboxWorker struct {
	authority cpaext.GatewayExtensionAuthority
	repo      *extquota.Repository
	writerID  string
	nowFunc   func() time.Time
	tickEvery time.Duration

	mu                 sync.Mutex
	fencedAll          bool
	fencedScopes       map[string]bool
	outboxEpochs       map[string]outboxEpochAnchor
	startupCleanupDone bool

	wg     sync.WaitGroup
	stopCh chan struct{}
	once   sync.Once
}

// NewLeaseOutboxWorker 创建 Lease Outbox 续撤器。
func NewLeaseOutboxWorker(authority cpaext.GatewayExtensionAuthority, repo *extquota.Repository, writerID string) *LeaseOutboxWorker {
	if strings.TrimSpace(writerID) == "" {
		writerID = "cpamp-manager-quota"
	}
	return &LeaseOutboxWorker{
		authority:    authority,
		repo:         repo,
		writerID:     writerID,
		nowFunc:      func() time.Time { return time.Now().UTC() },
		tickEvery:    5 * time.Second,
		fencedScopes: make(map[string]bool),
		outboxEpochs: make(map[string]outboxEpochAnchor),
		stopCh:       make(chan struct{}),
	}
}

func outboxItemKey(serverID, bootID, slotID string, writerEpoch, revision uint64) string {
	return serverID + "|" + bootID + "|" + slotID + "|" + strconv.FormatUint(writerEpoch, 10) + "|" + strconv.FormatUint(revision, 10)
}

func (w *LeaseOutboxWorker) rememberOutboxEpoch(rec extquota.LeaseOutboxRecord, instID, connID string, connEpoch uint64) {
	if w == nil {
		return
	}
	key := outboxItemKey(rec.ServerID, rec.BootID, rec.SlotID, rec.WriterEpoch, rec.Revision)
	w.mu.Lock()
	if w.outboxEpochs == nil {
		w.outboxEpochs = make(map[string]outboxEpochAnchor)
	}
	w.outboxEpochs[key] = outboxEpochAnchor{
		InstallationID:  instID,
		ConnectionID:    connID,
		ConnectionEpoch: connEpoch,
	}
	w.mu.Unlock()
}

func (w *LeaseOutboxWorker) forgetOutboxEpoch(rec extquota.LeaseOutboxRecord) {
	if w == nil {
		return
	}
	key := outboxItemKey(rec.ServerID, rec.BootID, rec.SlotID, rec.WriterEpoch, rec.Revision)
	w.mu.Lock()
	delete(w.outboxEpochs, key)
	w.mu.Unlock()
}

func (w *LeaseOutboxWorker) resolveOutboxEpoch(ctx context.Context, item extquota.LeaseOutboxRecord) (outboxEpochAnchor, bool, error) {
	if w != nil {
		key := outboxItemKey(item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision)
		w.mu.Lock()
		anchor, ok := w.outboxEpochs[key]
		w.mu.Unlock()
		if ok {
			return anchor, true, nil
		}
	}
	if w != nil && w.repo != nil {
		ep, err := w.repo.GetControlEpochByServer(ctx, item.ServerID)
		if err == nil {
			return outboxEpochAnchor{
				InstallationID:  ep.InstallationID,
				ConnectionID:    ep.ConnectionID,
				ConnectionEpoch: ep.ConnectionEpoch,
			}, true, nil
		}
		if !errors.Is(err, extquota.ErrNotFound) {
			return outboxEpochAnchor{}, false, err
		}
	}
	return outboxEpochAnchor{}, false, nil
}

func actionForPutSource(source string) cpaext.ExtAction {
	if strings.EqualFold(strings.TrimSpace(source), "codex_degradation") {
		return cpaext.ActionProbeAuto
	}
	return cpaext.ActionQuotaAuto
}

// Start launches the background outbox delivery and TTL/2 renewal loop.
// Writes are skipped while 60s Trial Hold / startup write freeze is active or
// before Wave 1 tables are ready. On first eligible run, stale pending PUTs
// with missing or expired effective deadlines are cancelled while DELETEs remain intact.
func (w *LeaseOutboxWorker) Start(ctx context.Context, freshChecker FreshEvidenceChecker) {
	if w == nil {
		return
	}
	runCycle := func() {
		if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
			return
		}
		if w.repo == nil {
			return
		}
		ready, err := w.repo.SchemaReady(ctx)
		if err != nil || !ready {
			return
		}
		done, blocked := middleware.BeginBackgroundMutation()
		if blocked {
			return
		}
		defer done()

		w.mu.Lock()
		needStartupCleanup := !w.startupCleanupDone
		w.mu.Unlock()
		if needStartupCleanup {
			if pendingPuts, pErr := w.repo.ListPendingOutboxPuts(ctx, ""); pErr == nil && len(pendingPuts) == 0 {
				w.mu.Lock()
				w.startupCleanupDone = true
				w.mu.Unlock()
			} else if pErr == nil {
				var cleanServerID, cleanBootID string
				if w.authority != nil {
					if s, sErr := w.authority.Snapshot(ctx); sErr == nil {
						cleanServerID = s.ServerID
						cleanBootID = s.BootID
					}
				}
				if _, cErr := w.CleanupStalePendingPuts(ctx, cleanServerID, cleanBootID); cErr == nil {
					w.mu.Lock()
					w.startupCleanupDone = true
					w.mu.Unlock()
				}
			}
		}

		// observe 模式下严格禁止后台触发任何远端租约续期或 Outbox 投递。
		if !cpaext.IsGuardedWriteMode(w.authority) {
			return
		}

		var snap cpaext.AuthoritySnapshot
		var snapOK bool
		if w.authority != nil {
			if s, sErr := w.authority.Snapshot(ctx); sErr == nil {
				snap = s
				snapOK = s.Writable && s.IdentityPersisted && s.ServerID != ""
			}
		}

		if !snapOK {
			return
		}
		if freshChecker != nil {
			_, _ = w.RenewDueLeases(ctx, snap, freshChecker)
		}
		_, _ = w.FlushOutbox(ctx, snap.ServerID, snap.BootID)
	}

	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		// 仅当本地数据库确实存在待发 PUT 项时才执行启动清理，避免在空闲/未配置连接上触发多余远端探测。
		if !middleware.IsProcessTrialHoldActive() && !middleware.IsProcessStartupWriteFreezeActive() && w.repo != nil {
			if ready, err := w.repo.SchemaReady(ctx); err == nil && ready {
				if pendingPuts, pErr := w.repo.ListPendingOutboxPuts(ctx, ""); pErr == nil && len(pendingPuts) == 0 {
					w.mu.Lock()
					w.startupCleanupDone = true
					w.mu.Unlock()
				} else if pErr == nil && len(pendingPuts) > 0 {
					if done, blocked := middleware.BeginBackgroundMutation(); !blocked {
						var serverID, bootID string
						if w.authority != nil {
							if s, sErr := w.authority.Snapshot(ctx); sErr == nil {
								serverID = s.ServerID
								bootID = s.BootID
							}
						}
						if _, cErr := w.CleanupStalePendingPuts(ctx, serverID, bootID); cErr == nil {
							w.mu.Lock()
							w.startupCleanupDone = true
							w.mu.Unlock()
						}
						done()
					}
				}
			}
		}

		interval := w.tickEvery
		if interval <= 0 {
			interval = 5 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-w.stopCh:
				return
			case <-ticker.C:
				runCycle()
			}
		}
	}()
}

// CleanupStalePendingPuts cancels pending PUT outbox rows whose effective
// deadline is missing (<= 0), already expired (nowMS >= deadlineMS), whose
// binding_rev is empty or legacy "default", whose payload cannot be decoded, or
// whose boot_id no longer matches currentBootID.
// Pending DELETE revocations are NEVER cancelled.
func (w *LeaseOutboxWorker) CleanupStalePendingPuts(ctx context.Context, serverID, currentBootID string) (int64, error) {
	if w == nil || w.repo == nil {
		return 0, nil
	}
	nowMS := w.nowFunc().UTC().UnixMilli()
	puts, err := w.repo.ListPendingOutboxPuts(ctx, serverID)
	if err != nil {
		return 0, err
	}
	var cancelledCount int64
	for _, item := range puts {
		if ctx.Err() != nil {
			return cancelledCount, ctx.Err()
		}
		var reason string
		if currentBootID != "" && item.BootID != "" && item.BootID != currentBootID {
			reason = "startup_cleanup_stale_boot_id"
		} else {
			var wire cpaext.RuntimeOverridePutRequestDTO
			if uErr := json.Unmarshal([]byte(item.PayloadJSON), &wire); uErr != nil {
				reason = "startup_cleanup_invalid_put_payload"
			} else if isLegacyOrEmptyBindingRev(wire.BindingRev) {
				reason = "startup_cleanup_legacy_or_empty_binding_rev"
			} else if wire.PolicyDeadlineUnixMS <= 0 {
				reason = "startup_cleanup_missing_effective_deadline"
			} else if nowMS >= wire.PolicyDeadlineUnixMS {
				reason = "startup_cleanup_expired_effective_deadline"
			}
		}
		if reason == "" {
			continue
		}
		ok, cErr := w.repo.CancelStalePendingOutboxPutIfCurrent(ctx, item, reason, nowMS)
		if cErr != nil {
			return cancelledCount, cErr
		}
		if ok {
			cancelledCount++
		}
	}
	return cancelledCount, nil
}

func isLegacyOrEmptyBindingRev(rev string) bool {
	trimmed := strings.TrimSpace(rev)
	return trimmed == "" || strings.EqualFold(trimmed, "default")
}

// Stop 停止后台 Outbox 续撤循环并等待退出。
func (w *LeaseOutboxWorker) Stop() {
	if w == nil {
		return
	}
	w.once.Do(func() { close(w.stopCh) })
	w.wg.Wait()
}

// FenceScopeLocal immediately blocks local enqueueing for the specified scope
// before persisting config updates or dispatching external writer/fence calls.
func (w *LeaseOutboxWorker) FenceScopeLocal(source, targetKind, targetID string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if source == "" && targetKind == "" && targetID == "" {
		w.fencedAll = true
		return
	}
	w.fencedScopes[scopeFenceKey(source, targetKind, targetID)] = true
}

// UnfenceScope clears a local scope fence (e.g. when re-enabling auto action).
func (w *LeaseOutboxWorker) UnfenceScope(source, targetKind, targetID string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if source == "" && targetKind == "" && targetID == "" {
		w.fencedAll = false
		clear(w.fencedScopes)
		return
	}
	delete(w.fencedScopes, scopeFenceKey(source, targetKind, targetID))
}

func (w *LeaseOutboxWorker) isScopeFenced(source, targetKind, targetID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fencedAll {
		return true
	}
	if w.fencedScopes[scopeFenceKey(source, targetKind, targetID)] {
		return true
	}
	if w.fencedScopes[scopeFenceKey(source, "", "")] {
		return true
	}
	if w.fencedScopes[scopeFenceKey("", targetKind, targetID)] {
		return true
	}
	return false
}

// EnsureWriterClaim 申请或续期 CPA 独占 writer_epoch（默认 300s，上限 900s），并持久化到 ext_cpa_control_epochs。
func (w *LeaseOutboxWorker) EnsureWriterClaim(ctx context.Context, snap cpaext.AuthoritySnapshot) (extquota.ControlEpoch, error) {
	return w.ensureWriterClaimForAction(ctx, snap, cpaext.ActionQuotaAuto)
}

func (w *LeaseOutboxWorker) ensureWriterClaimForAction(ctx context.Context, snap cpaext.AuthoritySnapshot, action cpaext.ExtAction) (extquota.ControlEpoch, error) {
	if w == nil || w.authority == nil || w.repo == nil {
		return extquota.ControlEpoch{}, cpaext.ErrAuthorityNotConfigured
	}
	if !snap.Writable || !snap.IdentityPersisted || snap.ServerID == "" {
		return extquota.ControlEpoch{}, cpaext.ErrIdentityNotPersisted
	}
	guardSpec := cpaext.WriteGuardSpec{
		Action:                  action,
		RequiredCapabilities:    []string{cpaext.CapRuntimeLeaseV1},
		InstallationID:          snap.InstallationID,
		ConnectionID:            snap.ConnectionID,
		ExpectedServerID:        snap.ServerID,
		ExpectedBootID:          snap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(snap.ConnectionEpoch),
		RequirePersisted:        true,
	}
	if _, guardErr := cpaext.GuardWrite(ctx, w.authority, guardSpec); guardErr != nil {
		return extquota.ControlEpoch{}, guardErr
	}

	nowMS := w.nowFunc().UTC().UnixMilli()
	instID := firstNonEmptyStr(snap.InstallationID, "default")
	connID := firstNonEmptyStr(snap.ConnectionID, "default")

	existing, err := w.repo.GetControlEpoch(ctx, instID, connID)
	if err != nil && !errors.Is(err, extquota.ErrNotFound) {
		return extquota.ControlEpoch{}, err
	}
	// 同一 server_id + boot_id + connection_epoch 且剩余有效期大于 1/3 TTL 时直接复用当前 writer_epoch。
	if err == nil &&
		existing.ServerID == snap.ServerID &&
		existing.BootID == snap.BootID &&
		existing.ConnectionEpoch == snap.ConnectionEpoch &&
		existing.WriterEpoch > 0 &&
		existing.WriterEpoch > existing.FencedEpoch &&
		existing.WriterExpiresAtMS-nowMS > int64(DefaultWriterClaimTTLSec/3)*1000 {
		return existing, nil
	}

	claimReq := cpaext.WriterClaimRequestDTO{
		WriterID:   w.writerID,
		TTLSeconds: DefaultWriterClaimTTLSec,
	}
	if err == nil && existing.ServerID == snap.ServerID && existing.BootID == snap.BootID {
		claimReq.ExpectedWriterEpoch = existing.WriterEpoch
	}
	body, err := json.Marshal(claimReq)
	if err != nil {
		return extquota.ControlEpoch{}, err
	}
	hdr := http.Header{}
	if snap.BootID != "" {
		hdr.Set(cpaext.BootIDHeader, snap.BootID)
	}
	resp, err := cpaext.DoGuardedWrite(ctx, w.authority, guardSpec, cpaext.ManagementRequest{
		Method:  http.MethodPost,
		Path:    cpaWriterClaimPath,
		Headers: hdr,
		Body:    body,
	})
	if err != nil {
		return extquota.ControlEpoch{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return extquota.ControlEpoch{}, &cpaext.ManagementStatusError{
			Path:       cpaWriterClaimPath,
			StatusCode: resp.StatusCode,
			Status:     http.StatusText(resp.StatusCode),
			Body:       string(resp.Body),
		}
	}
	var claimResp cpaext.WriterClaimResponseDTO
	if err := json.Unmarshal(resp.Body, &claimResp); err != nil {
		return extquota.ControlEpoch{}, fmt.Errorf("providerquota: decode writer claim: %w", err)
	}
	if claimResp.ServerID != "" && claimResp.ServerID != snap.ServerID {
		return extquota.ControlEpoch{}, fmt.Errorf("%w: claim server_id=%q expected=%q", cpaext.ErrServerIDMismatch, claimResp.ServerID, snap.ServerID)
	}
	if claimResp.BootID != "" && snap.BootID != "" && claimResp.BootID != snap.BootID {
		return extquota.ControlEpoch{}, fmt.Errorf("%w: claim boot_id=%q expected=%q", cpaext.ErrBootIDMismatch, claimResp.BootID, snap.BootID)
	}
	expiresAtMS := claimResp.ExpiresAtMS
	if expiresAtMS == 0 {
		ttl := claimResp.TTLSeconds
		if ttl <= 0 || ttl > MaxWriterClaimTTLSec {
			ttl = DefaultWriterClaimTTLSec
		}
		expiresAtMS = nowMS + int64(ttl)*1000
	}

	next := extquota.ControlEpoch{
		InstallationID:    instID,
		ConnectionID:      connID,
		ServerID:          snap.ServerID,
		BootID:            firstNonEmptyStr(claimResp.BootID, snap.BootID),
		ConnectionEpoch:   snap.ConnectionEpoch,
		PolicyRev:         existing.PolicyRev,
		WriterEpoch:       claimResp.WriterEpoch,
		WriterExpiresAtMS: expiresAtMS,
		FencedEpoch:       existing.FencedEpoch,
		ReconcileStatus:   extquota.ReconcileStatusActive,
		UpdatedAtMS:       nowMS,
	}
	if err := w.repo.UpsertControlEpoch(ctx, next); err != nil {
		return extquota.ControlEpoch{}, err
	}
	return next, nil
}

// EnqueuePut atomically advances the slot's monotonic revision and persists a
// PUT outbox item whose wire PolicyDeadlineUnixMS and LeaseSlotRecord.PolicyDeadlineMS
// are pinned to ComputeEffectiveDeadlineMS so retries carry the exact same payload
// and cannot extend past reset_at or other upper bounds.
func (w *LeaseOutboxWorker) EnqueuePut(ctx context.Context, snap cpaext.AuthoritySnapshot, in LeasePutInput) (extquota.LeaseSlotRecord, extquota.LeaseOutboxRecord, error) {
	if w.isScopeFenced(in.Source, in.TargetKind, in.TargetID) {
		return extquota.LeaseSlotRecord{}, extquota.LeaseOutboxRecord{}, ErrScopeFenced
	}
	if isLegacyOrEmptyBindingRev(in.BindingRev) && in.Source != "codex_degradation" {
		return extquota.LeaseSlotRecord{}, extquota.LeaseOutboxRecord{}, ErrBindingUnverified
	}
	action := actionForPutSource(in.Source)
	epoch, err := w.ensureWriterClaimForAction(ctx, snap, action)
	if err != nil {
		return extquota.LeaseSlotRecord{}, extquota.LeaseOutboxRecord{}, err
	}
	nowMS := w.nowFunc().UTC().UnixMilli()
	effectiveDeadlineMS := ComputeEffectiveDeadlineMS(in.PollIntervalSec, in.PolicyDeadlineMS, epoch.WriterExpiresAtMS, in.ResetAtMS, nowMS)
	if effectiveDeadlineMS <= nowMS {
		return extquota.LeaseSlotRecord{}, extquota.LeaseOutboxRecord{}, ErrLeaseTTLNonPositive
	}
	ttlSec := int((effectiveDeadlineMS - nowMS) / 1000)
	if ttlSec <= 0 {
		return extquota.LeaseSlotRecord{}, extquota.LeaseOutboxRecord{}, ErrLeaseTTLNonPositive
	}
	if ttlSec > MaxLeaseTTLSeconds {
		ttlSec = MaxLeaseTTLSeconds
	}
	normScope := normalizeModelScope(in.ModelScope)
	slotID := ComputeSlotID(
		snap.ServerID, in.TargetKind, in.TargetID, in.BindingRev,
		normScope, in.Source, in.Reason, in.ConstraintID,
	)

	leaseExpiresAtMS := nowMS + int64(ttlSec)*1000
	if leaseExpiresAtMS > effectiveDeadlineMS {
		leaseExpiresAtMS = effectiveDeadlineMS
	}

	slotRec := extquota.LeaseSlotRecord{
		ServerID:         snap.ServerID,
		SlotID:           slotID,
		BootID:           epoch.BootID,
		TargetKind:       in.TargetKind,
		TargetID:         in.TargetID,
		BindingRev:       in.BindingRev,
		ModelScope:       normScope,
		Source:           strings.ToLower(strings.TrimSpace(in.Source)),
		Reason:           in.Reason,
		ConstraintID:     in.ConstraintID,
		Action:           in.Action,
		DesiredState:     extquota.LeaseStateActive,
		WriterEpoch:      epoch.WriterEpoch,
		PolicyRev:        in.PolicyRev,
		PolicyDeadlineMS: effectiveDeadlineMS,
		LeaseExpiresAtMS: leaseExpiresAtMS,
		UpdatedAtMS:      nowMS,
	}

	slotOut, boxOut, enqErr := w.repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, slotRec, extquota.OutboxOpPut, func(rev uint64) (string, error) {
		wire := cpaext.RuntimeOverridePutRequestDTO{
			TargetKind:           slotRec.TargetKind,
			TargetID:             slotRec.TargetID,
			BindingRev:           slotRec.BindingRev,
			ModelScope:           slotRec.ModelScope,
			Source:               slotRec.Source,
			Reason:               slotRec.Reason,
			ConstraintID:         slotRec.ConstraintID,
			Action:               slotRec.Action,
			WriterEpoch:          epoch.WriterEpoch,
			Revision:             rev,
			TTLSeconds:           ttlSec,
			PolicyDeadlineUnixMS: effectiveDeadlineMS,
			RequireAlternative:   in.RequireAlternative,
		}
		b, mErr := json.Marshal(wire)
		return string(b), mErr
	}, nowMS)
	if enqErr == nil {
		w.rememberOutboxEpoch(boxOut, firstNonEmptyStr(in.InstallationID, snap.InstallationID), firstNonEmptyStr(in.ConnectionID, snap.ConnectionID), snap.ConnectionEpoch)
	}
	return slotOut, boxOut, enqErr
}

// EnqueueDelete 在本地原子递增槽位单调 revision 并将 DELETE 撤销请求写入 ext_cpa_lease_outbox。
func (w *LeaseOutboxWorker) EnqueueDelete(ctx context.Context, snap cpaext.AuthoritySnapshot, in LeaseDeleteInput) (extquota.LeaseSlotRecord, extquota.LeaseOutboxRecord, error) {
	epoch, err := w.ensureWriterClaimForAction(ctx, snap, cpaext.ActionAutoRecover)
	if err != nil {
		return extquota.LeaseSlotRecord{}, extquota.LeaseOutboxRecord{}, err
	}
	nowMS := w.nowFunc().UTC().UnixMilli()
	normScope := normalizeModelScope(in.ModelScope)
	slotID := strings.TrimSpace(in.SlotID)
	if slotID == "" {
		slotID = ComputeSlotID(
			snap.ServerID, in.TargetKind, in.TargetID, in.BindingRev,
			normScope, in.Source, in.Reason, in.ConstraintID,
		)
	}
	slotRec := extquota.LeaseSlotRecord{
		ServerID:         snap.ServerID,
		SlotID:           slotID,
		BootID:           epoch.BootID,
		TargetKind:       in.TargetKind,
		TargetID:         in.TargetID,
		BindingRev:       in.BindingRev,
		ModelScope:       normScope,
		Source:           strings.ToLower(strings.TrimSpace(in.Source)),
		Reason:           in.Reason,
		ConstraintID:     in.ConstraintID,
		Action:           in.Action,
		DesiredState:     extquota.LeaseStateRevoked,
		WriterEpoch:      epoch.WriterEpoch,
		PolicyRev:        in.PolicyRev,
		LeaseExpiresAtMS: 0,
		UpdatedAtMS:      nowMS,
	}
	slotOut, boxOut, enqErr := w.repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, slotRec, extquota.OutboxOpDelete, func(rev uint64) (string, error) {
		// DELETE 请求通过请求头 X-CPA-Writer-Epoch / X-CPA-Slot-Revision / X-CPA-Boot-ID 传递条件，不依赖 Body。
		meta := map[string]any{
			"writer_epoch": epoch.WriterEpoch,
			"revision":     rev,
			"boot_id":      epoch.BootID,
		}
		b, mErr := json.Marshal(meta)
		return string(b), mErr
	}, nowMS)
	if enqErr == nil {
		w.rememberOutboxEpoch(boxOut, firstNonEmptyStr(in.InstallationID, snap.InstallationID), firstNonEmptyStr(in.ConnectionID, snap.ConnectionID), snap.ConnectionEpoch)
	}
	return slotOut, boxOut, enqErr
}

// FlushOutbox dispatches pending outbox entries ordered by (writer_epoch, revision).
// Every outbound PUT or DELETE must pass the unified write gate (write freeze,
// CPAMP_EXT_WRITE_MODE, action allowlist, live connection epoch, and verified
// X-CPA-SERVER-ID / X-CPA-Boot-ID headers) before any HTTP request is issued.
func (w *LeaseOutboxWorker) FlushOutbox(ctx context.Context, serverID, currentBootID string) (int, error) {
	if w == nil || w.authority == nil || w.repo == nil {
		return 0, cpaext.ErrAuthorityNotConfigured
	}
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return 0, nil
	}
	if !cpaext.IsGuardedWriteMode(w.authority) {
		return 0, nil
	}
	listNowMS := w.nowFunc().UTC().UnixMilli()
	items, err := w.repo.ListPendingOutbox(ctx, serverID, listNowMS, 64)
	if err != nil {
		return 0, err
	}
	ackedCount := 0
	for _, item := range items {
		if ctx.Err() != nil {
			return ackedCount, ctx.Err()
		}
		dispatchNowMS := w.nowFunc().UTC().UnixMilli()

		// If CPA restarted (boot_id changed), old boot leases no longer exist in CPA memory.
		if currentBootID != "" && item.BootID != "" && item.BootID != currentBootID {
			var syncUpdate *extquota.LeaseSlotSyncUpdate
			if item.Op == extquota.OutboxOpPut {
				syncUpdate = &extquota.LeaseSlotSyncUpdate{
					ExpectedDesiredState: extquota.LeaseStateActive,
					NewDesiredState:      extquota.LeaseStateExpired,
					LeaseExpiresAtMS:     0,
				}
			}
			if _, ackErr := w.repo.AckOutboxAndSyncSlotIfCurrent(
				ctx, item, extquota.OutboxStatusDead, "boot_id changed on CPA restart",
				item.Attempts+1, 0, syncUpdate, dispatchNowMS,
			); ackErr != nil && !errors.Is(ackErr, extquota.ErrNotFound) {
				return ackedCount, ackErr
			}
			w.forgetOutboxEpoch(item)
			continue
		}

		hdr := http.Header{}
		if item.BootID != "" {
			hdr.Set(cpaext.BootIDHeader, item.BootID)
		}
		var req cpaext.ManagementRequest
		var putDeadlineMS int64
		var action cpaext.ExtAction
		slotPath := cpaRuntimeOverridesBasePath + "/" + url.PathEscape(item.SlotID)
		switch item.Op {
		case extquota.OutboxOpPut:
			var wire cpaext.RuntimeOverridePutRequestDTO
			if uErr := json.Unmarshal([]byte(item.PayloadJSON), &wire); uErr != nil {
				if _, ackErr := w.repo.AckOutboxAndSyncSlotIfCurrent(
					ctx, item, extquota.OutboxStatusDead, "invalid PUT outbox payload",
					item.Attempts+1, 0, &extquota.LeaseSlotSyncUpdate{
						ExpectedDesiredState: extquota.LeaseStateActive,
						NewDesiredState:      extquota.LeaseStateExpired,
						LeaseExpiresAtMS:     0,
					}, dispatchNowMS,
				); ackErr != nil && !errors.Is(ackErr, extquota.ErrNotFound) {
					return ackedCount, ackErr
				}
				w.forgetOutboxEpoch(item)
				continue
			}
			putDeadlineMS = wire.PolicyDeadlineUnixMS
			if isLegacyOrEmptyBindingRev(wire.BindingRev) && !strings.EqualFold(strings.TrimSpace(wire.Source), "codex_degradation") {
				if _, ackErr := w.repo.AckOutboxAndSyncSlotIfCurrent(
					ctx, item, extquota.OutboxStatusCancelled, "legacy or empty binding_rev",
					item.Attempts+1, 0, &extquota.LeaseSlotSyncUpdate{
						ExpectedDesiredState: extquota.LeaseStateActive,
						NewDesiredState:      extquota.LeaseStateExpired,
						LeaseExpiresAtMS:     0,
					}, dispatchNowMS,
				); ackErr != nil && !errors.Is(ackErr, extquota.ErrNotFound) {
					return ackedCount, ackErr
				}
				w.forgetOutboxEpoch(item)
				continue
			}
			if putDeadlineMS <= 0 || dispatchNowMS >= putDeadlineMS {
				reason := "effective policy deadline expired before dispatch"
				if putDeadlineMS <= 0 {
					reason = "missing effective policy deadline"
				}
				if _, ackErr := w.repo.AckOutboxAndSyncSlotIfCurrent(
					ctx, item, extquota.OutboxStatusDead, reason,
					item.Attempts+1, 0, &extquota.LeaseSlotSyncUpdate{
						ExpectedDesiredState: extquota.LeaseStateActive,
						NewDesiredState:      extquota.LeaseStateExpired,
						LeaseExpiresAtMS:     0,
					}, dispatchNowMS,
				); ackErr != nil && !errors.Is(ackErr, extquota.ErrNotFound) {
					return ackedCount, ackErr
				}
				w.forgetOutboxEpoch(item)
				continue
			}
			action = actionForPutSource(wire.Source)
			req = cpaext.ManagementRequest{
				Method:  http.MethodPut,
				Path:    slotPath,
				Headers: hdr,
				Body:    []byte(item.PayloadJSON),
			}
		case extquota.OutboxOpDelete:
			action = cpaext.ActionAutoRecover
			hdr.Set(cpaext.HeaderWriterEpoch, strconv.FormatUint(item.WriterEpoch, 10))
			hdr.Set(cpaext.HeaderSlotRevision, strconv.FormatUint(item.Revision, 10))
			req = cpaext.ManagementRequest{
				Method:  http.MethodDelete,
				Path:    slotPath,
				Headers: hdr,
				Body:    nil, // Never rely on request body for DELETE.
			}
		default:
			if _, ackErr := w.repo.AckOutboxAndSyncSlotIfCurrent(
				ctx, item, extquota.OutboxStatusDead, "unknown outbox op: "+item.Op,
				item.Attempts+1, 0, nil, dispatchNowMS,
			); ackErr != nil && !errors.Is(ackErr, extquota.ErrNotFound) {
				return ackedCount, ackErr
			}
			w.forgetOutboxEpoch(item)
			continue
		}

		// 若当前动作未在写入策略白名单内启用，保持队列项待命且发 0 条远端请求。
		if !cpaext.IsActionAllowedByPolicy(w.authority, action) {
			continue
		}

		anchor, hasAnchor, anchorErr := w.resolveOutboxEpoch(ctx, item)
		if anchorErr != nil {
			return ackedCount, anchorErr
		}
		if !hasAnchor {
			// 失败关闭：缺少可验证连接代次的旧队列项严禁自动重放。
			continue
		}

		guardSpec := cpaext.WriteGuardSpec{
			Action:                  action,
			RequiredCapabilities:    []string{cpaext.CapRuntimeLeaseV1},
			InstallationID:          anchor.InstallationID,
			ConnectionID:            anchor.ConnectionID,
			ExpectedServerID:        item.ServerID,
			ExpectedBootID:          item.BootID,
			ExpectedConnectionEpoch: cpaext.Uint64Ptr(anchor.ConnectionEpoch),
			RequirePersisted:        true,
		}

		resp, doErr := cpaext.DoGuardedWrite(ctx, w.authority, guardSpec, req)
		ackNowMS := w.nowFunc().UTC().UnixMilli()
		if doErr != nil {
			// 写总闸/写冻结拦截：零远端写请求，保留队列项供后续核对，不消耗重试次数。
			if cpaext.IsWritePolicyError(doErr) {
				continue
			}
			// 连接代次/实例身份漂移（V19）：永久阻断发往新实例，清理陈旧 PUT / 终止陈旧 DELETE。
			if errors.Is(doErr, cpaext.ErrGenerationMismatch) || errors.Is(doErr, cpaext.ErrIdentityNotPersisted) {
				status := extquota.OutboxStatusDead
				var syncUpdate *extquota.LeaseSlotSyncUpdate
				if item.Op == extquota.OutboxOpPut {
					status = extquota.OutboxStatusCancelled
					syncUpdate = &extquota.LeaseSlotSyncUpdate{
						ExpectedDesiredState: extquota.LeaseStateActive,
						NewDesiredState:      extquota.LeaseStateExpired,
						LeaseExpiresAtMS:     0,
					}
				}
				if _, ackErr := w.repo.AckOutboxAndSyncSlotIfCurrent(
					ctx, item, status, doErr.Error(),
					item.Attempts+1, 0, syncUpdate, ackNowMS,
				); ackErr != nil && !errors.Is(ackErr, extquota.ErrNotFound) {
					return ackedCount, ackErr
				}
				w.forgetOutboxEpoch(item)
				continue
			}
			retryDelay := backoffMillis(item.Attempts + 1)
			if err := w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusPending, doErr.Error(), item.Attempts+1, ackNowMS+retryDelay, 0, ackNowMS); err != nil {
				return ackedCount, err
			}
			continue
		}

		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			var syncUpdate *extquota.LeaseSlotSyncUpdate
			if item.Op == extquota.OutboxOpPut && len(resp.Body) > 0 {
				var slotDTO cpaext.RuntimeOverrideSlotDTO
				if uErr := json.Unmarshal(resp.Body, &slotDTO); uErr == nil {
					exp := slotDTO.ExpiresAtUnixMS
					if exp == 0 && slotDTO.TTLSeconds > 0 {
						exp = ackNowMS + int64(slotDTO.TTLSeconds)*1000
					}
					if putDeadlineMS > 0 && (exp == 0 || exp > putDeadlineMS) {
						exp = putDeadlineMS
					}
					syncUpdate = &extquota.LeaseSlotSyncUpdate{
						ExpectedDesiredState: extquota.LeaseStateActive,
						NewDesiredState:      extquota.LeaseStateActive,
						LeaseExpiresAtMS:     exp,
						Suppressed:           slotDTO.Suppressed,
						SuppressedReason:     slotDTO.SuppressedReason,
					}
				}
			} else if item.Op == extquota.OutboxOpDelete {
				syncUpdate = &extquota.LeaseSlotSyncUpdate{
					ExpectedDesiredState: extquota.LeaseStateRevoked,
					NewDesiredState:      extquota.LeaseStateRevoked,
					LeaseExpiresAtMS:     0,
					Suppressed:           false,
					SuppressedReason:     "",
				}
			}
			if _, ackErr := w.repo.AckOutboxAndSyncSlotIfCurrent(
				ctx, item, extquota.OutboxStatusAcked, "",
				item.Attempts+1, ackNowMS, syncUpdate, ackNowMS,
			); ackErr != nil && !errors.Is(ackErr, extquota.ErrNotFound) {
				return ackedCount, ackErr
			}
			ackedCount++

		case item.Op == extquota.OutboxOpDelete && resp.StatusCode == http.StatusNotFound:
			// DELETE 404 is treated as idempotent revocation while guarding against stale acks.
			syncUpdate := &extquota.LeaseSlotSyncUpdate{
				ExpectedDesiredState: extquota.LeaseStateRevoked,
				NewDesiredState:      extquota.LeaseStateRevoked,
				LeaseExpiresAtMS:     0,
				Suppressed:           false,
				SuppressedReason:     "",
			}
			if _, ackErr := w.repo.AckOutboxAndSyncSlotIfCurrent(
				ctx, item, extquota.OutboxStatusAcked, "",
				item.Attempts+1, ackNowMS, syncUpdate, ackNowMS,
			); ackErr != nil && !errors.Is(ackErr, extquota.ErrNotFound) {
				return ackedCount, ackErr
			}
			ackedCount++

		case resp.StatusCode == http.StatusConflict:
			// 409 Conflict (stale revision, fenced epoch, boot mismatch, or deadline_expired):
			// archive outbox entry as dead without touching higher-revision slot state.
			if _, ackErr := w.repo.AckOutboxAndSyncSlotIfCurrent(
				ctx, item, extquota.OutboxStatusDead, fmt.Sprintf("HTTP 409 conflict: %s", truncateOutboxErr(resp.Body)),
				item.Attempts+1, 0, nil, ackNowMS,
			); ackErr != nil && !errors.Is(ackErr, extquota.ErrNotFound) {
				return ackedCount, ackErr
			}

		default:
			retryDelay := backoffMillis(item.Attempts + 1)
			if err := w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusPending, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateOutboxErr(resp.Body)),
				item.Attempts+1, ackNowMS+retryDelay, 0, ackNowMS); err != nil {
				return ackedCount, err
			}
		}
	}
	return ackedCount, nil
}

// RenewDueLeases scans active lease slots past TTL/2 and enqueues a renewal PUT
// only when freshChecker confirms newer valid exhausted evidence and write policy permits it.
func (w *LeaseOutboxWorker) RenewDueLeases(ctx context.Context, snap cpaext.AuthoritySnapshot, freshChecker FreshEvidenceChecker) (int, error) {
	if w == nil || w.repo == nil || freshChecker == nil {
		return 0, nil
	}
	if !cpaext.IsGuardedWriteMode(w.authority) {
		return 0, nil
	}
	nowMS := w.nowFunc().UTC().UnixMilli()
	slots, err := w.repo.ListLeaseSlots(ctx, snap.ServerID, true)
	if err != nil {
		return 0, err
	}
	renewed := 0
	for _, slot := range slots {
		if ctx.Err() != nil {
			return renewed, ctx.Err()
		}
		if slot.DesiredState != extquota.LeaseStateActive || slot.LeaseExpiresAtMS <= 0 {
			continue
		}
		if slot.BootID != "" && snap.BootID != "" && slot.BootID != snap.BootID {
			// Old boot leases are expired on CPA restart; conditionally expire local row.
			_, _ = w.repo.ExpireLeaseSlotIfCurrent(ctx, slot.ServerID, slot.SlotID, slot.BootID, slot.WriterEpoch, slot.MaxRevision, nowMS)
			continue
		}
		if nowMS >= slot.LeaseExpiresAtMS {
			_, _ = w.repo.ExpireLeaseSlotIfCurrent(ctx, slot.ServerID, slot.SlotID, slot.BootID, slot.WriterEpoch, slot.MaxRevision, nowMS)
			continue
		}
		// Check whether the slot has entered the TTL/2 renewal window.
		halfPointMS := slot.UpdatedAtMS + (slot.LeaseExpiresAtMS-slot.UpdatedAtMS)/2
		if nowMS < halfPointMS {
			continue
		}
		if w.isScopeFenced(slot.Source, slot.TargetKind, slot.TargetID) {
			continue
		}

		// Require fresh exhausted evidence before renewing.
		stillExhausted, pollSec, resetAtMS, checkErr := freshChecker(ctx, slot)
		if checkErr != nil || !stillExhausted {
			continue
		}
		// Pass PolicyDeadlineMS=0 on fresh-evidence renewal so the renewed lease recomputes
		// a new effective deadline bounded by fresh resetAtMS, evidence validity, writer_epoch, and 900s.
		_, _, enqErr := w.EnqueuePut(ctx, snap, LeasePutInput{
			InstallationID:     snap.InstallationID,
			ConnectionID:       snap.ConnectionID,
			ServerID:           snap.ServerID,
			BootID:             snap.BootID,
			ConnectionEpoch:    snap.ConnectionEpoch,
			PolicyRev:          slot.PolicyRev,
			TargetKind:         slot.TargetKind,
			TargetID:           slot.TargetID,
			BindingRev:         slot.BindingRev,
			ModelScope:         slot.ModelScope,
			Source:             slot.Source,
			Reason:             slot.Reason,
			ConstraintID:       slot.ConstraintID,
			Action:             slot.Action,
			PollIntervalSec:    pollSec,
			PolicyDeadlineMS:   0,
			ResetAtMS:          resetAtMS,
			RequireAlternative: requiresAlternativeForAction(slot.Action),
		})
		if enqErr == nil {
			renewed++
		}
	}
	return renewed, nil
}

// FenceAndDisable 执行安全的停用前封存流程：
// 1. 先在本地停用入队（设置本地封存标记 + 递增 policy_rev + 取消待发 PUT Outbox）；
// 2. 调用 CPA POST /v8/management/extensions/writer/fence 原子封存并撤销远端匹配租约；
// 3. 若 CPA 确认成功 -> 标记 fenced 并显示已停用；若断联/失败 -> 持久化 pending_reconcile（待远端到期/待对账）。
func (w *LeaseOutboxWorker) FenceAndDisable(ctx context.Context, snap cpaext.AuthoritySnapshot, req FenceRequest) (FenceResult, error) {
	if w == nil || w.repo == nil {
		return FenceResult{}, cpaext.ErrAuthorityNotConfigured
	}
	nowMS := w.nowFunc().UTC().UnixMilli()

	// 步骤 1：立即阻止本地继续向 Outbox 入队。
	w.mu.Lock()
	if req.RevokeAll || (req.Source == "" && req.TargetKind == "" && req.TargetID == "") {
		w.fencedAll = true
	} else {
		w.fencedScopes[scopeFenceKey(req.Source, req.TargetKind, req.TargetID)] = true
	}
	w.mu.Unlock()

	instID := firstNonEmptyStr(req.InstallationID, snap.InstallationID, "default")
	connID := firstNonEmptyStr(req.ConnectionID, snap.ConnectionID, "default")
	serverID := snap.ServerID

	var epoch extquota.ControlEpoch
	if existing, err := w.repo.GetControlEpoch(ctx, instID, connID); err == nil {
		epoch = existing
		if serverID == "" {
			serverID = existing.ServerID
		}
	}

	_, _ = w.repo.BumpPolicyRev(ctx, instID, connID, serverID, snap.BootID, snap.ConnectionEpoch, nowMS)
	cancelled, _ := w.repo.CancelPendingOutboxPuts(ctx, serverID, req.Source, req.TargetKind, req.TargetID, nowMS)

	// 步骤 2：调用 CPA writer/fence 请求临界区原子封存。
	fenceWire := cpaext.WriterFenceRequestDTO{
		WriterID:       w.writerID,
		MinWriterEpoch: epoch.WriterEpoch,
		Source:         strings.ToLower(strings.TrimSpace(req.Source)),
		TargetKind:     strings.TrimSpace(req.TargetKind),
		TargetID:       strings.TrimSpace(req.TargetID),
		RevokeAll:      req.RevokeAll,
		Reason:         firstNonEmptyStr(req.Reason, "operator_disable_or_switch"),
	}
	wireBody, err := json.Marshal(fenceWire)
	if err != nil {
		return FenceResult{}, err
	}
	hdr := http.Header{}
	if snap.BootID != "" {
		hdr.Set(cpaext.BootIDHeader, snap.BootID)
	}

	if w.authority == nil {
		return w.markPendingReconcile(ctx, instID, connID, serverID, snap, epoch, cancelled, nowMS, "authority unavailable")
	}

	// 受控停用/封存必须通过统一写前门禁：observe 模式下零远端写请求，落盘 pending_reconcile 待对账；
	// guarded 模式下仍严格校验写冻结、实例身份、连接代次与能力位。
	fenceSpec := cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionControlledDisable,
		RequiredCapabilities:    []string{cpaext.CapRuntimeLeaseV1},
		InstallationID:          snap.InstallationID,
		ConnectionID:            snap.ConnectionID,
		ExpectedServerID:        serverID,
		ExpectedBootID:          firstNonEmptyStr(snap.BootID, epoch.BootID),
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(snap.ConnectionEpoch),
		RequirePersisted:        false,
	}
	resp, doErr := cpaext.DoGuardedWrite(ctx, w.authority, fenceSpec, cpaext.ManagementRequest{
		Method:  http.MethodPost,
		Path:    cpaWriterFencePath,
		Headers: hdr,
		Body:    wireBody,
	})
	if doErr != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errMsg := ""
		if doErr != nil {
			errMsg = doErr.Error()
		} else {
			errMsg = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateOutboxErr(resp.Body))
		}
		return w.markPendingReconcile(ctx, instID, connID, serverID, snap, epoch, cancelled, nowMS, errMsg)
	}

	var fenceResp cpaext.WriterFenceResponseDTO
	if err := json.Unmarshal(resp.Body, &fenceResp); err != nil {
		return w.markPendingReconcile(ctx, instID, connID, serverID, snap, epoch, cancelled, nowMS, "decode writer/fence response failed")
	}

	// 步骤 3：CPA 临界区封存已确认 -> 更新本地状态为已停用/已封存。
	nextEpoch := epoch
	nextEpoch.InstallationID = instID
	nextEpoch.ConnectionID = connID
	nextEpoch.ServerID = firstNonEmptyStr(fenceResp.ServerID, serverID)
	nextEpoch.BootID = firstNonEmptyStr(fenceResp.BootID, snap.BootID, epoch.BootID)
	if snap.ServerID != "" || snap.BootID != "" || snap.ConnectionEpoch != 0 {
		nextEpoch.ConnectionEpoch = snap.ConnectionEpoch
	}
	if fenceResp.FencedEpoch > nextEpoch.FencedEpoch {
		nextEpoch.FencedEpoch = fenceResp.FencedEpoch
	}
	nextEpoch.ReconcileStatus = extquota.ReconcileStatusFenced
	nextEpoch.UpdatedAtMS = nowMS
	_ = w.repo.UpsertControlEpoch(ctx, nextEpoch)
	_, _ = w.repo.MarkMatchingLeaseSlotsRevoked(ctx, nextEpoch.ServerID, req.Source, req.TargetKind, req.TargetID, nowMS)

	return FenceResult{
		Status:           "disabled",
		ReconcileStatus:  extquota.ReconcileStatusFenced,
		FencedEpoch:      nextEpoch.FencedEpoch,
		RevokedSlots:     fenceResp.RevokedSlots,
		CancelledOutbox:  cancelled,
		PendingReconcile: false,
		FencedAtMS:       fenceResp.FencedAtUnixMS,
	}, nil
}

func (w *LeaseOutboxWorker) markPendingReconcile(
	ctx context.Context,
	instID, connID, serverID string,
	snap cpaext.AuthoritySnapshot,
	epoch extquota.ControlEpoch,
	cancelled int64,
	nowMS int64,
	errMsg string,
) (FenceResult, error) {
	nextEpoch := epoch
	nextEpoch.InstallationID = instID
	nextEpoch.ConnectionID = connID
	nextEpoch.ServerID = firstNonEmptyStr(serverID, epoch.ServerID)
	nextEpoch.BootID = firstNonEmptyStr(snap.BootID, epoch.BootID)
	if snap.ServerID != "" || snap.BootID != "" || snap.ConnectionEpoch != 0 {
		nextEpoch.ConnectionEpoch = snap.ConnectionEpoch
	}
	nextEpoch.ReconcileStatus = extquota.ReconcileStatusPendingReconcile
	nextEpoch.UpdatedAtMS = nowMS
	_ = w.repo.UpsertControlEpoch(ctx, nextEpoch)

	return FenceResult{
		Status:           extquota.ReconcileStatusPendingReconcile,
		ReconcileStatus:  extquota.ReconcileStatusPendingReconcile,
		FencedEpoch:      nextEpoch.FencedEpoch,
		CancelledOutbox:  cancelled,
		PendingReconcile: true,
		ErrorMessage:     errMsg,
	}, nil
}

func scopeFenceKey(source, targetKind, targetID string) string {
	return strings.ToLower(strings.TrimSpace(source)) + "|" + strings.TrimSpace(targetKind) + "|" + strings.TrimSpace(targetID)
}

func backoffMillis(attempts int) int64 {
	if attempts < 1 {
		attempts = 1
	}
	sec := int64(2) << min(attempts-1, 6) // 2s, 4s, 8s, ..., 128s
	return sec * 1000
}

func truncateOutboxErr(b []byte) string {
	const maxLen = 200
	s := strings.TrimSpace(string(b))
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
