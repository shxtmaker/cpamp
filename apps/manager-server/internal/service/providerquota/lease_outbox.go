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

// ComputeLeaseTTLSeconds 严格按第 4.2 节计算有界租约 TTL（硬上限 <= 900s）：
// 取 900s、证据剩余可信期 (2 * pollIntervalSec <= 600s)、策略剩余总时长、writer_epoch 剩余期、
// 以及已知 reset_at 剩余时间的最小值。
func ComputeLeaseTTLSeconds(
	pollIntervalSec int,
	policyDeadlineMS int64,
	writerExpiresAtMS int64,
	resetAtMS *int64,
	nowMS int64,
) int {
	ttl := MaxLeaseTTLSeconds

	if pollIntervalSec <= 0 {
		pollIntervalSec = DefaultPollIntervalSec
	}
	evidenceTrust := pollIntervalSec * 2
	if evidenceTrust > MaxEvidenceTrustSeconds {
		evidenceTrust = MaxEvidenceTrustSeconds
	}
	if evidenceTrust < ttl {
		ttl = evidenceTrust
	}

	if policyDeadlineMS > 0 {
		rem := int((policyDeadlineMS - nowMS) / 1000)
		if rem <= 0 {
			return 0
		}
		if rem < ttl {
			ttl = rem
		}
	}

	if writerExpiresAtMS > 0 {
		rem := int((writerExpiresAtMS - nowMS) / 1000)
		if rem <= 0 {
			return 0
		}
		if rem < ttl {
			ttl = rem
		}
	}

	if resetAtMS != nil && *resetAtMS > 0 {
		rem := int((*resetAtMS - nowMS) / 1000)
		if rem <= 0 {
			return 0
		}
		if rem < ttl {
			ttl = rem
		}
	}

	if ttl > MaxLeaseTTLSeconds {
		ttl = MaxLeaseTTLSeconds
	}
	if ttl < 1 {
		return 1
	}
	return ttl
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

// LeaseOutboxWorker 管理 CPA writer_epoch 租用、单调 Outbox 投递、TTL/2 凭证续期与停用前封存。
type LeaseOutboxWorker struct {
	authority cpaext.GatewayExtensionAuthority
	repo      *extquota.Repository
	writerID  string
	nowFunc   func() time.Time
	tickEvery time.Duration

	mu           sync.Mutex
	fencedAll    bool
	fencedScopes map[string]bool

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
		stopCh:       make(chan struct{}),
	}
}

// Start 启动后台 Outbox 投递与 TTL/2 续期循环；在 60s Trial Hold 写冻结或表未建时自动挂起不执行写入。
func (w *LeaseOutboxWorker) Start(ctx context.Context, freshChecker FreshEvidenceChecker) {
	if w == nil {
		return
	}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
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
				if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
					continue
				}
				if w.repo == nil {
					continue
				}
				ready, err := w.repo.SchemaReady(ctx)
				if err != nil || !ready {
					continue
				}
				done, blocked := middleware.BeginBackgroundMutation()
				if blocked {
					continue
				}
				func() {
					defer done()
					if w.authority == nil {
						return
					}
					snap, sErr := w.authority.Snapshot(ctx)
					if sErr != nil || !snap.Writable || !snap.IdentityPersisted || snap.ServerID == "" {
						return
					}
					if freshChecker != nil {
						_, _ = w.RenewDueLeases(ctx, snap, freshChecker)
					}
					_, _ = w.FlushOutbox(ctx, snap.ServerID, snap.BootID)
				}()
			}
		}
	}()
}

// Stop 停止后台 Outbox 续撤循环并等待退出。
func (w *LeaseOutboxWorker) Stop() {
	if w == nil {
		return
	}
	w.once.Do(func() { close(w.stopCh) })
	w.wg.Wait()
}

// UnfenceScope 解除本地作用域封存（例如管理员重新启用该目标的自动处置时调用）。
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
	if w == nil || w.authority == nil || w.repo == nil {
		return extquota.ControlEpoch{}, cpaext.ErrAuthorityNotConfigured
	}
	if !snap.Writable || !snap.IdentityPersisted || snap.ServerID == "" {
		return extquota.ControlEpoch{}, cpaext.ErrIdentityNotPersisted
	}
	nowMS := w.nowFunc().UTC().UnixMilli()
	instID := firstNonEmptyStr(snap.InstallationID, "default")
	connID := firstNonEmptyStr(snap.ConnectionID, "default")

	existing, err := w.repo.GetControlEpoch(ctx, instID, connID)
	if err != nil && !errors.Is(err, extquota.ErrNotFound) {
		return extquota.ControlEpoch{}, err
	}
	// 同一 server_id + boot_id 且剩余有效期大于 1/3 TTL 时直接复用当前 writer_epoch。
	if err == nil &&
		existing.ServerID == snap.ServerID &&
		existing.BootID == snap.BootID &&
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
	resp, err := w.authority.Do(ctx, cpaext.ManagementRequest{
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

// EnqueuePut 在本地原子递增槽位单调 revision 并将 PUT 租约请求写入 ext_cpa_lease_outbox。
func (w *LeaseOutboxWorker) EnqueuePut(ctx context.Context, snap cpaext.AuthoritySnapshot, in LeasePutInput) (extquota.LeaseSlotRecord, extquota.LeaseOutboxRecord, error) {
	if w.isScopeFenced(in.Source, in.TargetKind, in.TargetID) {
		return extquota.LeaseSlotRecord{}, extquota.LeaseOutboxRecord{}, ErrScopeFenced
	}
	epoch, err := w.EnsureWriterClaim(ctx, snap)
	if err != nil {
		return extquota.LeaseSlotRecord{}, extquota.LeaseOutboxRecord{}, err
	}
	nowMS := w.nowFunc().UTC().UnixMilli()
	ttlSec := ComputeLeaseTTLSeconds(in.PollIntervalSec, in.PolicyDeadlineMS, epoch.WriterExpiresAtMS, in.ResetAtMS, nowMS)
	if ttlSec <= 0 {
		return extquota.LeaseSlotRecord{}, extquota.LeaseOutboxRecord{}, ErrLeaseTTLNonPositive
	}
	normScope := normalizeModelScope(in.ModelScope)
	slotID := ComputeSlotID(
		snap.ServerID, in.TargetKind, in.TargetID, in.BindingRev,
		normScope, in.Source, in.Reason, in.ConstraintID,
	)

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
		PolicyDeadlineMS: in.PolicyDeadlineMS,
		LeaseExpiresAtMS: nowMS + int64(ttlSec)*1000,
		UpdatedAtMS:      nowMS,
	}

	return w.repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, slotRec, extquota.OutboxOpPut, func(rev uint64) (string, error) {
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
			PolicyDeadlineUnixMS: in.PolicyDeadlineMS,
			RequireAlternative:   in.RequireAlternative,
		}
		b, mErr := json.Marshal(wire)
		return string(b), mErr
	}, nowMS)
}

// EnqueueDelete 在本地原子递增槽位单调 revision 并将 DELETE 撤销请求写入 ext_cpa_lease_outbox。
func (w *LeaseOutboxWorker) EnqueueDelete(ctx context.Context, snap cpaext.AuthoritySnapshot, in LeaseDeleteInput) (extquota.LeaseSlotRecord, extquota.LeaseOutboxRecord, error) {
	epoch, err := w.EnsureWriterClaim(ctx, snap)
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
	return w.repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, slotRec, extquota.OutboxOpDelete, func(rev uint64) (string, error) {
		// DELETE 请求通过请求头 X-CPA-Writer-Epoch / X-CPA-Slot-Revision / X-CPA-Boot-ID 传递条件，不依赖 Body。
		meta := map[string]any{
			"writer_epoch": epoch.WriterEpoch,
			"revision":     rev,
			"boot_id":      epoch.BootID,
		}
		b, mErr := json.Marshal(meta)
		return string(b), mErr
	}, nowMS)
}

// FlushOutbox 按 (writer_epoch, revision) 顺序投递所有到期 pending Outbox 条目。
func (w *LeaseOutboxWorker) FlushOutbox(ctx context.Context, serverID, currentBootID string) (int, error) {
	if w == nil || w.authority == nil || w.repo == nil {
		return 0, cpaext.ErrAuthorityNotConfigured
	}
	nowMS := w.nowFunc().UTC().UnixMilli()
	items, err := w.repo.ListPendingOutbox(ctx, serverID, nowMS, 64)
	if err != nil {
		return 0, err
	}
	ackedCount := 0
	for _, item := range items {
		if ctx.Err() != nil {
			return ackedCount, ctx.Err()
		}
		// 若 CPA 已重启（boot_id 变化），旧 boot_id 的内存租约已自然失效，标记为 dead 不重放防 R05 碰撞。
		if currentBootID != "" && item.BootID != "" && item.BootID != currentBootID {
			_ = w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusDead, "boot_id changed on CPA restart", item.Attempts+1, 0, 0, nowMS)
			continue
		}

		hdr := http.Header{}
		if item.BootID != "" {
			hdr.Set(cpaext.BootIDHeader, item.BootID)
		}
		var req cpaext.ManagementRequest
		slotPath := cpaRuntimeOverridesBasePath + "/" + url.PathEscape(item.SlotID)
		switch item.Op {
		case extquota.OutboxOpPut:
			req = cpaext.ManagementRequest{
				Method:  http.MethodPut,
				Path:    slotPath,
				Headers: hdr,
				Body:    []byte(item.PayloadJSON),
			}
		case extquota.OutboxOpDelete:
			hdr.Set(cpaext.HeaderWriterEpoch, strconv.FormatUint(item.WriterEpoch, 10))
			hdr.Set(cpaext.HeaderSlotRevision, strconv.FormatUint(item.Revision, 10))
			req = cpaext.ManagementRequest{
				Method:  http.MethodDelete,
				Path:    slotPath,
				Headers: hdr,
				Body:    nil, // 严禁在 DELETE 中依赖请求体。
			}
		default:
			_ = w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusDead, "unknown outbox op: "+item.Op, item.Attempts+1, 0, 0, nowMS)
			continue
		}

		resp, doErr := w.authority.Do(ctx, req)
		if doErr != nil {
			retryDelay := backoffMillis(item.Attempts + 1)
			_ = w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusPending, doErr.Error(), item.Attempts+1, nowMS+retryDelay, 0, nowMS)
			continue
		}

		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			_ = w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusAcked, "", item.Attempts+1, 0, nowMS, nowMS)
			if item.Op == extquota.OutboxOpPut && len(resp.Body) > 0 {
				var slotDTO cpaext.RuntimeOverrideSlotDTO
				if err := json.Unmarshal(resp.Body, &slotDTO); err == nil {
					exp := slotDTO.ExpiresAtUnixMS
					if exp == 0 && slotDTO.TTLSeconds > 0 {
						exp = nowMS + int64(slotDTO.TTLSeconds)*1000
					}
					_ = w.repo.UpdateLeaseSlotSync(ctx, item.ServerID, item.SlotID, extquota.LeaseStateActive,
						exp, slotDTO.Suppressed, slotDTO.SuppressedReason, nowMS)
				}
			} else if item.Op == extquota.OutboxOpDelete {
				_ = w.repo.UpdateLeaseSlotSync(ctx, item.ServerID, item.SlotID, extquota.LeaseStateRevoked,
					0, false, "", nowMS)
			}
			ackedCount++

		case item.Op == extquota.OutboxOpDelete && resp.StatusCode == http.StatusNotFound:
			// DELETE 目标槽位已不存在视为幂等撤销成功。
			_ = w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusAcked, "", item.Attempts+1, 0, nowMS, nowMS)
			_ = w.repo.UpdateLeaseSlotSync(ctx, item.ServerID, item.SlotID, extquota.LeaseStateRevoked,
				0, false, "", nowMS)
			ackedCount++

		case resp.StatusCode == http.StatusConflict:
			// 409 Conflict：低版本、已被封存或 boot_id 冲突，终止该旧条目不再重试。
			_ = w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusDead, fmt.Sprintf("HTTP 409 conflict: %s", truncateOutboxErr(resp.Body)),
				item.Attempts+1, 0, 0, nowMS)

		default:
			retryDelay := backoffMillis(item.Attempts + 1)
			_ = w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusPending, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncateOutboxErr(resp.Body)),
				item.Attempts+1, nowMS+retryDelay, 0, nowMS)
		}
	}
	return ackedCount, nil
}

// RenewDueLeases 扫描已到达 TTL/2 的活跃租约槽位：仅当 freshChecker 确认存在更新的合格耗尽证据时才入队续期 PUT；
// 若无新证据则绝不盲目续期，让租约在 CPA 侧自然到期退出。
func (w *LeaseOutboxWorker) RenewDueLeases(ctx context.Context, snap cpaext.AuthoritySnapshot, freshChecker FreshEvidenceChecker) (int, error) {
	if w == nil || w.repo == nil || freshChecker == nil {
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
			// CPA 重启后旧 boot 租约已失效，同步标记本地过期。
			_ = w.repo.UpdateLeaseSlotSync(ctx, slot.ServerID, slot.SlotID, extquota.LeaseStateExpired, 0, false, "", nowMS)
			continue
		}
		if nowMS >= slot.LeaseExpiresAtMS {
			_ = w.repo.UpdateLeaseSlotSync(ctx, slot.ServerID, slot.SlotID, extquota.LeaseStateExpired, 0, false, "", nowMS)
			continue
		}
		// 判断是否到达 TTL / 2 续期窗口。
		halfPointMS := slot.UpdatedAtMS + (slot.LeaseExpiresAtMS-slot.UpdatedAtMS)/2
		if nowMS < halfPointMS {
			continue
		}
		if w.isScopeFenced(slot.Source, slot.TargetKind, slot.TargetID) {
			continue
		}

		// 关键安全不变量：必须凭更新后的合格耗尽证据才允许续期。
		stillExhausted, pollSec, resetAtMS, checkErr := freshChecker(ctx, slot)
		if checkErr != nil || !stillExhausted {
			continue
		}
		_, _, enqErr := w.EnqueuePut(ctx, snap, LeasePutInput{
			InstallationID:   snap.InstallationID,
			ConnectionID:     snap.ConnectionID,
			ServerID:         snap.ServerID,
			BootID:           snap.BootID,
			ConnectionEpoch:  snap.ConnectionEpoch,
			PolicyRev:        slot.PolicyRev,
			TargetKind:       slot.TargetKind,
			TargetID:         slot.TargetID,
			BindingRev:       slot.BindingRev,
			ModelScope:       slot.ModelScope,
			Source:           slot.Source,
			Reason:           slot.Reason,
			ConstraintID:     slot.ConstraintID,
			Action:           slot.Action,
			PollIntervalSec:  pollSec,
			PolicyDeadlineMS: slot.PolicyDeadlineMS,
			ResetAtMS:        resetAtMS,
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

	resp, doErr := w.authority.Do(ctx, cpaext.ManagementRequest{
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
	if snap.ConnectionEpoch > 0 {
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
	if snap.ConnectionEpoch > 0 {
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
