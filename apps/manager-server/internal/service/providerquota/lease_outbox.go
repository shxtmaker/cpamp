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
	"sync/atomic"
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
	maxOutboxAttempts           = 5
	defaultDeliveryClaimTTL     = 45 * time.Second
	defaultDispatchBatchLimit   = 64
	cpaWriterClaimPath          = "/v8/management/extensions/writer/claim"
	cpaWriterFencePath          = "/v8/management/extensions/writer/fence"
	cpaRuntimeOverridesBasePath = "/v8/management/routing/runtime-overrides"
)

var (
	// ErrScopeFenced indicates this scope is disabled or fenced and cannot enqueue new leases.
	ErrScopeFenced = errors.New("providerquota: lease scope is fenced and enqueueing is disabled")
	// ErrLeaseTTLNonPositive indicates the effective lease lifetime is < 1s and must be dropped.
	ErrLeaseTTLNonPositive = errors.New("providerquota: computed lease TTL is non-positive")
	// ErrConnectionPaused indicates delivery for the connection is paused after 401/403.
	ErrConnectionPaused = errors.New("providerquota: outbox delivery paused after auth rejection")
)

// OutboxCommandKey uniquely identifies a single outbox command for exact receipt waiting.
type OutboxCommandKey struct {
	ServerID    string
	BootID      string
	SlotID      string
	WriterEpoch uint64
	Revision    uint64
}

func commandKeyFromRecord(rec extquota.LeaseOutboxRecord) OutboxCommandKey {
	return OutboxCommandKey{
		ServerID:    rec.ServerID,
		BootID:      rec.BootID,
		SlotID:      rec.SlotID,
		WriterEpoch: rec.WriterEpoch,
		Revision:    rec.Revision,
	}
}

// ComputeSlotID computes the canonical lowercase hex sha256 slot ID matching
// CLIProxyAPI internal/routingoverride, joining fields with \x00:
// (server_id, target_kind, target_id, binding_rev, normalized_model_scope, source, reason, constraint_id).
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

// ComputeEffectiveDeadlineMS computes the absolute lease expiration deadline (Unix ms)
// anchored at nowMS for the evidence bound (for callers without an older observed_at_ms).
func ComputeEffectiveDeadlineMS(
	pollIntervalSec int,
	policyDeadlineMS int64,
	writerExpiresAtMS int64,
	resetAtMS *int64,
	nowMS int64,
) int64 {
	return ComputeEffectiveDeadlineFromEvidenceMS(pollIntervalSec, nowMS, policyDeadlineMS, writerExpiresAtMS, resetAtMS, nowMS)
}

// ComputeEffectiveDeadlineFromEvidenceMS computes the absolute lease expiration
// deadline (Unix ms) as the minimum of all valid upper bounds (V17):
//   - now + 900s (MaxLeaseTTLSeconds)
//   - observedAt + min(2 * pollIntervalSec, 600s)
//   - policyDeadlineMS (hard deadline, when > 0)
//   - writerExpiresAtMS (writer expiry, when > 0)
//   - resetAtMS (window reset_at, when non-nil and > 0)
//
// Returns 0 when any upper bound is already elapsed or remaining time is < 1s.
func ComputeEffectiveDeadlineFromEvidenceMS(
	pollIntervalSec int,
	observedAtMS int64,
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
	anchorMS := observedAtMS
	if anchorMS <= 0 {
		anchorMS = nowMS
	}
	evidenceDeadline := anchorMS + int64(evidenceTrustSec)*1000
	if evidenceDeadline-nowMS < 1000 {
		return 0
	}
	if evidenceDeadline < deadline {
		deadline = evidenceDeadline
	}

	if policyDeadlineMS > 0 {
		if policyDeadlineMS-nowMS < 1000 {
			return 0
		}
		if policyDeadlineMS < deadline {
			deadline = policyDeadlineMS
		}
	}

	if writerExpiresAtMS > 0 {
		if writerExpiresAtMS-nowMS < 1000 {
			return 0
		}
		if writerExpiresAtMS < deadline {
			deadline = writerExpiresAtMS
		}
	}

	if resetAtMS != nil && *resetAtMS > 0 {
		if *resetAtMS-nowMS < 1000 {
			return 0
		}
		if *resetAtMS < deadline {
			deadline = *resetAtMS
		}
	}

	if deadline-nowMS < 1000 {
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

// requiresAlternativeForAction enforces F13/V20 safety: both cooldown and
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

func hasStrictLeaseGuard(snap cpaext.AuthoritySnapshot) bool {
	return snap.Capabilities.HasCapability(cpaext.CapLeaseGuardV1)
}

// LeasePutInput describes parameters for enqueueing a runtime lease create/renew PUT.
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
	ObservedAtMS       int64
	SampleID           string
	ScopeKey           string
	PolicyKind         string
	InputKind          string
	InputID            string
	InputBindingRev    string
	OperationID        string
	ResetAtMS          *int64
	RequireAlternative bool
}

// LeaseDeleteInput describes parameters for enqueueing an immediate runtime lease DELETE.
type LeaseDeleteInput struct {
	InstallationID          string
	ConnectionID            string
	ServerID                string
	BootID                  string
	SlotID                  string
	TargetKind              string
	TargetID                string
	BindingRev              string
	ModelScope              string
	Source                  string
	Reason                  string
	ConstraintID            string
	Action                  string
	PolicyRev               uint64
	ExpectedSlotRevision    uint64
	HasExpectedSlotRevision bool
	OperationID             string
	ScopeKey                string
	PolicyKind              string
	InputKind               string
	InputID                 string
	InputBindingRev         string
}

// FenceRequest describes a pre-disable or gateway-switch fence request.
type FenceRequest struct {
	InstallationID string `json:"installation_id,omitempty"`
	ConnectionID   string `json:"connection_id,omitempty"`
	Source         string `json:"source,omitempty"`
	TargetKind     string `json:"target_kind,omitempty"`
	TargetID       string `json:"target_id,omitempty"`
	RevokeAll      bool   `json:"revoke_all,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// FenceResult describes the confirmed or pending reconciliation outcome of fencing.
type FenceResult struct {
	Status              string   `json:"status"`
	ReconcileStatus     string   `json:"reconcile_status"`
	ControlRev          uint64   `json:"control_rev,omitempty"`
	ControlRevAdvanced  bool     `json:"control_rev_advanced,omitempty"`
	FencedEpoch         uint64   `json:"fenced_epoch"`
	RevokedSlots        int      `json:"revoked_slots"`
	CancelledOutbox     int64    `json:"cancelled_outbox"`
	PendingReconcile    bool     `json:"pending_reconcile"`
	FencedAtMS          int64    `json:"fenced_at_ms,omitempty"`
	FenceOpIDs          []string `json:"fence_op_ids,omitempty"`
	SkippedSharedScopes []string `json:"skipped_shared_scopes,omitempty"`
	LastCode            string   `json:"last_code,omitempty"`
	ErrorMessage        string   `json:"error_message,omitempty"`
}

// FreshEvidenceChecker is retained solely for unit tests exercising TTL/2 gating directly;
// production renewal uses the unified RefreshTarget pipeline instead of summary snapshots.
type FreshEvidenceChecker func(ctx context.Context, slot extquota.LeaseSlotRecord) (stillExhausted bool, pollIntervalSec int, resetAtMS *int64, err error)

type outboxEpochAnchor struct {
	InstallationID  string
	ConnectionID    string
	ConnectionEpoch uint64
}

// LeaseOutboxWorker owns writer_epoch claiming, atomic policy fencing, and the
// single instance-level outbox dispatcher serialized via ext_cpa_delivery_guards.
type LeaseOutboxWorker struct {
	authority cpaext.GatewayExtensionAuthority
	repo      *extquota.Repository
	writerID  string
	nowFunc   func() time.Time
	tickEvery time.Duration
	claimTTL  time.Duration
	jitterFn  func(attempt int) int64

	dispatchMu sync.Mutex // Single instance-level dispatcher mutex.
	wakeCh     chan struct{}

	mu                  sync.Mutex
	fencedAll           bool
	fencedScopes        map[string]bool
	outboxEpochs        map[string]outboxEpochAnchor
	pausedConnections   map[string]string
	writerNeedsReclaim  bool
	startupCleanupDone  bool
	reconcileOnStartReq bool
	waiters             map[OutboxCommandKey][]chan extquota.LeaseOutboxRecord
	opSeq               atomic.Uint64
	claimSeq            atomic.Uint64

	wg     sync.WaitGroup
	stopCh chan struct{}
	once   sync.Once
}

// NewLeaseOutboxWorker constructs a LeaseOutboxWorker with a single instance-level dispatcher.
func NewLeaseOutboxWorker(authority cpaext.GatewayExtensionAuthority, repo *extquota.Repository, writerID string) *LeaseOutboxWorker {
	if strings.TrimSpace(writerID) == "" {
		writerID = "cpamp-manager-quota"
	}
	return &LeaseOutboxWorker{
		authority:           authority,
		repo:                repo,
		writerID:            writerID,
		nowFunc:             func() time.Time { return time.Now().UTC() },
		tickEvery:           5 * time.Second,
		claimTTL:            defaultDeliveryClaimTTL,
		jitterFn:            deterministicJitterMS,
		wakeCh:              make(chan struct{}, 1),
		fencedScopes:        make(map[string]bool),
		outboxEpochs:        make(map[string]outboxEpochAnchor),
		pausedConnections:   make(map[string]string),
		waiters:             make(map[OutboxCommandKey][]chan extquota.LeaseOutboxRecord),
		reconcileOnStartReq: true,
		stopCh:              make(chan struct{}),
	}
}

func (w *LeaseOutboxWorker) nextOperationID(prefix string) string {
	seq := w.opSeq.Add(1)
	ts := w.nowFunc().UTC().UnixMilli()
	return fmt.Sprintf("%s_%s_%d_%d", prefix, sanitizeIDSegment(w.writerID), ts, seq)
}

func (w *LeaseOutboxWorker) nextClaimToken() string {
	seq := w.claimSeq.Add(1)
	ts := w.nowFunc().UTC().UnixMilli()
	return fmt.Sprintf("clm_%s_%d_%d", sanitizeIDSegment(w.writerID), ts, seq)
}

func sanitizeIDSegment(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 24 {
			break
		}
	}
	if b.Len() == 0 {
		return "w"
	}
	return b.String()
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

func (w *LeaseOutboxWorker) resolveOutboxEpoch(ctx context.Context, item extquota.LeaseOutboxRecord, guard *extquota.DeliveryGuardRecord) (outboxEpochAnchor, bool, error) {
	if guard != nil && (guard.InstallationID != "" || guard.ConnectionID != "") {
		return outboxEpochAnchor{
			InstallationID:  guard.InstallationID,
			ConnectionID:    guard.ConnectionID,
			ConnectionEpoch: guard.ConnectionEpoch,
		}, true, nil
	}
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

// WakeDispatcher triggers a non-blocking pass on the single instance-level dispatcher.
func (w *LeaseOutboxWorker) WakeDispatcher() {
	if w == nil {
		return
	}
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// PauseConnection pauses outbox deliveries for the given connection (e.g. after HTTP 401/403).
func (w *LeaseOutboxWorker) PauseConnection(connectionID, code string) {
	if w == nil {
		return
	}
	connKey := firstNonEmptyStr(connectionID, "default")
	w.mu.Lock()
	if w.pausedConnections == nil {
		w.pausedConnections = make(map[string]string)
	}
	w.pausedConnections[connKey] = firstNonEmptyStr(code, "auth_rejected")
	w.mu.Unlock()
}

// ResumeConnection clears an auth pause for the given connection so deliveries may reconcile.
func (w *LeaseOutboxWorker) ResumeConnection(connectionID string) {
	if w == nil {
		return
	}
	connKey := firstNonEmptyStr(connectionID, "default")
	w.mu.Lock()
	delete(w.pausedConnections, connKey)
	w.mu.Unlock()
}

// IsConnectionPaused reports whether deliveries for connectionID are paused due to 401/403.
func (w *LeaseOutboxWorker) IsConnectionPaused(connectionID string) (bool, string) {
	if w == nil {
		return false, ""
	}
	connKey := firstNonEmptyStr(connectionID, "default")
	w.mu.Lock()
	code, paused := w.pausedConnections[connKey]
	w.mu.Unlock()
	return paused, code
}

func (w *LeaseOutboxWorker) markWriterNeedsReclaim() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.writerNeedsReclaim = true
	w.mu.Unlock()
}

func (w *LeaseOutboxWorker) clearWriterNeedsReclaim() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.writerNeedsReclaim = false
	w.mu.Unlock()
}

func (w *LeaseOutboxWorker) writerReclaimPending() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	pending := w.writerNeedsReclaim
	w.mu.Unlock()
	return pending
}

func (w *LeaseOutboxWorker) notifyWaiters(rec extquota.LeaseOutboxRecord) {
	if w == nil {
		return
	}
	key := commandKeyFromRecord(rec)
	w.mu.Lock()
	chans := w.waiters[key]
	if len(chans) > 0 {
		delete(w.waiters, key)
	}
	w.mu.Unlock()
	for _, ch := range chans {
		select {
		case ch <- rec:
		default:
		}
	}
}

// WaitForCommand wakes the single instance-level dispatcher and waits for the
// terminal/updated receipt of the exact command key (never using batch counts).
func (w *LeaseOutboxWorker) WaitForCommand(ctx context.Context, key OutboxCommandKey) (extquota.LeaseOutboxRecord, error) {
	if w == nil || w.repo == nil {
		return extquota.LeaseOutboxRecord{}, cpaext.ErrAuthorityNotConfigured
	}
	// If already terminal before registering waiter, return immediately.
	if existing, err := w.repo.GetOutboxRecord(ctx, key.ServerID, key.BootID, key.SlotID, key.WriterEpoch, key.Revision); err == nil {
		if existing.Status != extquota.OutboxStatusPending {
			return existing, nil
		}
	}

	ch := make(chan extquota.LeaseOutboxRecord, 1)
	w.mu.Lock()
	if w.waiters == nil {
		w.waiters = make(map[OutboxCommandKey][]chan extquota.LeaseOutboxRecord)
	}
	w.waiters[key] = append(w.waiters[key], ch)
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		list := w.waiters[key]
		for i, c := range list {
			if c == ch {
				w.waiters[key] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(w.waiters[key]) == 0 {
			delete(w.waiters, key)
		}
		w.mu.Unlock()
	}()

	_, _ = w.DispatchNow(ctx, key.ServerID, key.BootID)
	select {
	case rec := <-ch:
		return rec, nil
	default:
	}
	if rec, err := w.repo.GetOutboxRecord(ctx, key.ServerID, key.BootID, key.SlotID, key.WriterEpoch, key.Revision); err == nil {
		return rec, nil
	} else {
		return extquota.LeaseOutboxRecord{}, err
	}
}

func actionForPutSource(source string) cpaext.ExtAction {
	if strings.EqualFold(strings.TrimSpace(source), "codex_degradation") {
		return cpaext.ActionProbeAuto
	}
	return cpaext.ActionQuotaAuto
}

func policyKindForSource(source, override string) string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed
	}
	if strings.EqualFold(strings.TrimSpace(source), "codex_degradation") {
		return extquota.GuardPolicyKindProbe
	}
	return extquota.GuardPolicyKindQuota
}

// Start launches the single instance-level background dispatcher loop.
// Before flushing any outbox command, restart recovery reconciles pending/unknown
// ext_cpa_fence_ops and isolates stale boot_id entries (V13).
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
		needReconcile := w.reconcileOnStartReq
		w.mu.Unlock()

		var snap cpaext.AuthoritySnapshot
		var snapOK bool
		if w.authority != nil {
			if s, sErr := w.authority.Snapshot(ctx); sErr == nil {
				snap = s
				snapOK = s.Writable && s.IdentityPersisted && s.ServerID != ""
			}
		}

		if needStartupCleanup {
			if pendingPuts, pErr := w.repo.ListPendingOutboxPuts(ctx, ""); pErr == nil && len(pendingPuts) == 0 {
				w.mu.Lock()
				w.startupCleanupDone = true
				w.mu.Unlock()
			} else if pErr == nil {
				if _, cErr := w.CleanupStalePendingPuts(ctx, snap.ServerID, snap.BootID); cErr == nil {
					w.mu.Lock()
					w.startupCleanupDone = true
					w.mu.Unlock()
				}
			}
		}

		// Observe mode prohibits all background remote writes/fences/renewals.
		if !cpaext.IsGuardedWriteMode(w.authority) || !snapOK {
			return
		}

		// V13: Reconcile pending/unknown fence ops BEFORE polling or flushing outbox.
		if needReconcile {
			if _, recErr := w.ReconcileFenceOps(ctx, snap); recErr == nil {
				w.mu.Lock()
				w.reconcileOnStartReq = false
				w.mu.Unlock()
			}
		}

		if freshChecker != nil {
			_, _ = w.RenewDueLeases(ctx, snap, freshChecker)
		}
		_, _ = w.DispatchNow(ctx, snap.ServerID, snap.BootID)
	}

	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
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
			case <-w.wakeCh:
				runCycle()
			case <-ticker.C:
				runCycle()
			}
		}
	}()
}

// ReconcileFenceOps reconciles pending/unknown ext_cpa_fence_ops on startup
// before normal polling or outbox delivery proceeds (V13).
//   - Same server_id + boot_id + connection_epoch: replays POST /writer/fence with original op_id.
//   - Different boot_id (same server): marks old-boot op released (boot_id_mismatch), never replays to new boot.
//   - Different server_id or connection_epoch: leaves isolated without sending to new connection.
func (w *LeaseOutboxWorker) ReconcileFenceOps(ctx context.Context, snap cpaext.AuthoritySnapshot) (int, error) {
	if w == nil || w.repo == nil {
		return 0, nil
	}
	if w3Ready, err := w.repo.Wave3SchemaReady(ctx); err != nil || !w3Ready {
		return 0, err
	}
	ops, err := w.repo.ListFenceOps(ctx, "", "", []string{extquota.FenceOpStatePending, extquota.FenceOpStateUnknown})
	if err != nil {
		return 0, err
	}
	if len(ops) == 0 {
		return 0, nil
	}
	nowMS := w.nowFunc().UTC().UnixMilli()
	reconciled := 0
	for _, op := range ops {
		if ctx.Err() != nil {
			return reconciled, ctx.Err()
		}
		// Different server or connection epoch: strictly isolate; never send across connections.
		if snap.ServerID == "" || op.ServerID != snap.ServerID {
			continue
		}
		if op.ConnectionEpoch != snap.ConnectionEpoch {
			continue
		}
		// Different boot_id: CPA restarted, old memory leases gone; release old op without replaying.
		if snap.BootID != "" && op.BootID != "" && op.BootID != snap.BootID {
			_, cErr := w.repo.CompleteFence(ctx, extquota.CompleteFenceRequest{
				OpID:             op.OpID,
				InstallationID:   op.InstallationID,
				ConnectionID:     op.ConnectionID,
				ConnectionEpoch:  op.ConnectionEpoch,
				ServerID:         op.ServerID,
				BootID:           op.BootID,
				ControlRev:       op.ControlRev,
				FencedEpoch:      op.FenceThrough,
				State:            extquota.FenceOpStateReleased,
				LastCode:         "boot_id_mismatch",
				MarkSlotsRevoked: false,
				NowMS:            nowMS,
			})
			if cErr == nil {
				reconciled++
			}
			continue
		}
		res, _ := w.ExecuteFenceOps(ctx, snap, []extquota.FenceOpRecord{op})
		if !res.PendingReconcile {
			reconciled++
		}
	}
	return reconciled, nil
}

// CleanupStalePendingPuts cancels pending PUT outbox rows whose effective
// deadline is missing, expired, has empty/legacy binding_rev, invalid payload,
// or stale boot_id. Pending DELETE revocations are NEVER cancelled.
func (w *LeaseOutboxWorker) CleanupStalePendingPuts(ctx context.Context, serverID, currentBootID string) (int64, error) {
	if w == nil || w.repo == nil {
		return 0, nil
	}
	nowMS := w.nowFunc().UTC().UnixMilli()
	var cancelledCount int64
	if w3Ready, w3Err := w.repo.Wave3SchemaReady(ctx); w3Err == nil && w3Ready {
		qCount, qErr := w.repo.QuarantineLegacyUnguardedOutboxPuts(ctx, serverID, nowMS)
		if qErr != nil {
			return 0, qErr
		}
		cancelledCount += qCount
	}
	puts, err := w.repo.ListPendingOutboxPuts(ctx, serverID)
	if err != nil {
		return cancelledCount, err
	}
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

// Stop stops the background dispatcher loop and waits for exit.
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

// ReconcileRuntimeOverrides queries GET /v8/management/routing/runtime-overrides
// to inspect live writer_epoch, fenced_epoch, and slot states (preserving tri-state
// binding verification fields).
func (w *LeaseOutboxWorker) ReconcileRuntimeOverrides(ctx context.Context, snap cpaext.AuthoritySnapshot) (cpaext.RuntimeOverrideListResponseDTO, error) {
	if w == nil || w.authority == nil {
		return cpaext.RuntimeOverrideListResponseDTO{}, cpaext.ErrAuthorityNotConfigured
	}
	hdr := http.Header{}
	if snap.BootID != "" {
		hdr.Set(cpaext.BootIDHeader, snap.BootID)
	}
	resp, err := w.authority.Do(ctx, cpaext.ManagementRequest{
		Method:  http.MethodGet,
		Path:    cpaRuntimeOverridesBasePath,
		Headers: hdr,
	})
	if err != nil {
		return cpaext.RuntimeOverrideListResponseDTO{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cpaext.RuntimeOverrideListResponseDTO{}, cpaext.NewManagementStatusError(cpaRuntimeOverridesBasePath, resp.StatusCode, http.StatusText(resp.StatusCode), resp.Headers, resp.Body)
	}
	var out cpaext.RuntimeOverrideListResponseDTO
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return cpaext.RuntimeOverrideListResponseDTO{}, fmt.Errorf("providerquota: decode runtime overrides: %w", err)
	}
	if snap.ServerID != "" && out.ServerID != "" && out.ServerID != snap.ServerID {
		return cpaext.RuntimeOverrideListResponseDTO{}, fmt.Errorf("%w: list server_id=%q expected=%q", cpaext.ErrServerIDMismatch, out.ServerID, snap.ServerID)
	}
	return out, nil
}

// EnsureWriterClaim acquires or renews the CPA exclusive writer_epoch lease.
// After a local or remote fence invalidates the instance writer_epoch (V11),
// it first reconciles via GET /runtime-overrides and then re-claims a strictly
// higher writer_epoch omitting expected_writer_epoch.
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
	strictGuard := hasStrictLeaseGuard(snap)
	reqCaps := []string{cpaext.CapRuntimeLeaseV1}
	if strictGuard {
		reqCaps = append(reqCaps, cpaext.CapLeaseGuardV1)
	}
	guardSpec := cpaext.WriteGuardSpec{
		Action:                  action,
		RequiredCapabilities:    reqCaps,
		InstallationID:          snap.InstallationID,
		ConnectionID:            snap.ConnectionID,
		ExpectedServerID:        snap.ServerID,
		ExpectedBootID:          snap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(snap.ConnectionEpoch),
		RequirePersisted:        true,
		StrictGuard:             strictGuard,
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
	writerInvalidated := w.writerReclaimPending() || (err == nil && existing.WriterEpoch > 0 && existing.WriterEpoch <= existing.FencedEpoch)

	// Reuse current writer_epoch when same server/boot/conn_epoch, unfenced, and > 1/3 TTL remains.
	if err == nil &&
		!writerInvalidated &&
		existing.ServerID == snap.ServerID &&
		existing.BootID == snap.BootID &&
		existing.ConnectionEpoch == snap.ConnectionEpoch &&
		existing.WriterEpoch > 0 &&
		existing.WriterEpoch > existing.FencedEpoch &&
		existing.WriterExpiresAtMS-nowMS > int64(DefaultWriterClaimTTLSec/3)*1000 {
		return existing, nil
	}

	observedFencedEpoch := existing.FencedEpoch
	claimReq := cpaext.WriterClaimRequestDTO{
		OperationID: w.nextOperationID("clm"),
		WriterID:    w.writerID,
		TTLSeconds:  DefaultWriterClaimTTLSec,
	}
	if writerInvalidated {
		// V11: Reconcile live writer/fenced epochs via GET first, then omit
		// expected_writer_epoch so CPA issues a strictly higher epoch.
		if listResp, lErr := w.ReconcileRuntimeOverrides(ctx, snap); lErr == nil {
			if listResp.FencedEpoch > observedFencedEpoch {
				observedFencedEpoch = listResp.FencedEpoch
			}
			if listResp.BootID != "" && snap.BootID != "" && listResp.BootID != snap.BootID {
				return extquota.ControlEpoch{}, fmt.Errorf("%w: list boot_id=%q expected=%q", cpaext.ErrBootIDMismatch, listResp.BootID, snap.BootID)
			}
		}
		claimReq.ExpectedWriterEpoch = 0
	} else if err == nil && existing.ServerID == snap.ServerID && existing.BootID == snap.BootID && existing.WriterEpoch > 0 {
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
		return extquota.ControlEpoch{}, cpaext.NewManagementStatusError(cpaWriterClaimPath, resp.StatusCode, http.StatusText(resp.StatusCode), resp.Headers, resp.Body)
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
	if writerInvalidated && claimResp.WriterEpoch <= observedFencedEpoch {
		return extquota.ControlEpoch{}, fmt.Errorf("providerquota: reclaimed writer_epoch %d did not exceed fenced_epoch %d", claimResp.WriterEpoch, observedFencedEpoch)
	}
	expiresAtMS := claimResp.ExpiresAtMS
	if expiresAtMS == 0 {
		ttl := claimResp.TTLSeconds
		if ttl <= 0 || ttl > MaxWriterClaimTTLSec {
			ttl = DefaultWriterClaimTTLSec
		}
		expiresAtMS = nowMS + int64(ttl)*1000
	}

	// Re-read latest control row immediately before persisting so we never regress policy_rev or fenced_epoch.
	latest, latestErr := w.repo.GetControlEpoch(ctx, instID, connID)
	latestPolicyRev := existing.PolicyRev
	latestFenced := observedFencedEpoch
	if latestErr == nil {
		if latest.PolicyRev > latestPolicyRev {
			latestPolicyRev = latest.PolicyRev
		}
		if latest.FencedEpoch > latestFenced {
			latestFenced = latest.FencedEpoch
		}
	}
	next := extquota.ControlEpoch{
		InstallationID:    instID,
		ConnectionID:      connID,
		ServerID:          snap.ServerID,
		BootID:            firstNonEmptyStr(claimResp.BootID, snap.BootID),
		ConnectionEpoch:   snap.ConnectionEpoch,
		PolicyRev:         latestPolicyRev,
		WriterEpoch:       claimResp.WriterEpoch,
		WriterExpiresAtMS: expiresAtMS,
		FencedEpoch:       latestFenced,
		ReconcileStatus:   extquota.ReconcileStatusActive,
		UpdatedAtMS:       nowMS,
	}
	if err := w.repo.UpsertControlEpoch(ctx, next); err != nil {
		return extquota.ControlEpoch{}, err
	}
	w.clearWriterNeedsReclaim()
	return next, nil
}

// EnqueuePut atomically advances slot revision, creates the outbox PUT row, and
// inserts its ext_cpa_delivery_guards row. Retries always reuse the exact same
// payload bytes and pinned PolicyDeadlineUnixMS.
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
	observedMS := in.ObservedAtMS
	if observedMS <= 0 {
		observedMS = nowMS
	}
	effectiveDeadlineMS := ComputeEffectiveDeadlineFromEvidenceMS(in.PollIntervalSec, observedMS, in.PolicyDeadlineMS, epoch.WriterExpiresAtMS, in.ResetAtMS, nowMS)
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
	opID := firstNonEmptyStr(in.OperationID, w.nextOperationID("put"))
	instID := firstNonEmptyStr(in.InstallationID, snap.InstallationID, "default")
	connID := firstNonEmptyStr(in.ConnectionID, snap.ConnectionID, "default")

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
			OperationID:          opID,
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
	if enqErr != nil {
		return slotOut, boxOut, enqErr
	}
	w.rememberOutboxEpoch(boxOut, instID, connID, snap.ConnectionEpoch)
	if w3Ready, w3Err := w.repo.Wave3SchemaReady(ctx); w3Err == nil && w3Ready {
		_ = w.repo.InsertDeliveryGuard(ctx, extquota.DeliveryGuardRecord{
			ServerID:        boxOut.ServerID,
			BootID:          boxOut.BootID,
			SlotID:          boxOut.SlotID,
			WriterEpoch:     boxOut.WriterEpoch,
			Revision:        boxOut.Revision,
			InstallationID:  instID,
			ConnectionID:    connID,
			ConnectionEpoch: snap.ConnectionEpoch,
			ControlRev:      in.PolicyRev,
			PolicyKind:      policyKindForSource(slotRec.Source, in.PolicyKind),
			PolicyRev:       in.PolicyRev,
			ScopeKey:        firstNonEmptyStr(in.ScopeKey, extquota.DefaultScopeKey),
			InputKind:       firstNonEmptyStr(in.InputKind, slotRec.TargetKind),
			InputID:         firstNonEmptyStr(in.InputID, slotRec.TargetID),
			InputBindingRev: firstNonEmptyStr(in.InputBindingRev, slotRec.BindingRev),
			GuardState:      extquota.GuardStateReady,
		})
	}
	return slotOut, boxOut, nil
}

// EnqueueDelete atomically advances slot revision, creates the outbox DELETE row
// (capturing optional ExpectedSlotRevision), and inserts its delivery guard row.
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
	opID := firstNonEmptyStr(in.OperationID, w.nextOperationID("del"))
	instID := firstNonEmptyStr(in.InstallationID, snap.InstallationID, "default")
	connID := firstNonEmptyStr(in.ConnectionID, snap.ConnectionID, "default")

	var expectedSlotRev *uint64
	if in.HasExpectedSlotRevision || in.ExpectedSlotRevision > 0 {
		v := in.ExpectedSlotRevision
		expectedSlotRev = &v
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
		meta := map[string]any{
			"operation_id": opID,
			"writer_epoch": epoch.WriterEpoch,
			"revision":     rev,
			"boot_id":      epoch.BootID,
		}
		if expectedSlotRev != nil {
			meta["expected_slot_revision"] = *expectedSlotRev
		}
		b, mErr := json.Marshal(meta)
		return string(b), mErr
	}, nowMS)
	if enqErr != nil {
		return slotOut, boxOut, enqErr
	}
	w.rememberOutboxEpoch(boxOut, instID, connID, snap.ConnectionEpoch)
	if w3Ready, w3Err := w.repo.Wave3SchemaReady(ctx); w3Err == nil && w3Ready {
		_ = w.repo.InsertDeliveryGuard(ctx, extquota.DeliveryGuardRecord{
			ServerID:        boxOut.ServerID,
			BootID:          boxOut.BootID,
			SlotID:          boxOut.SlotID,
			WriterEpoch:     boxOut.WriterEpoch,
			Revision:        boxOut.Revision,
			InstallationID:  instID,
			ConnectionID:    connID,
			ConnectionEpoch: snap.ConnectionEpoch,
			ControlRev:      in.PolicyRev,
			PolicyKind:      policyKindForSource(slotRec.Source, in.PolicyKind),
			PolicyRev:       in.PolicyRev,
			ScopeKey:        firstNonEmptyStr(in.ScopeKey, extquota.DefaultScopeKey),
			ExpectedSlotRev: expectedSlotRev,
			InputKind:       firstNonEmptyStr(in.InputKind, slotRec.TargetKind),
			InputID:         firstNonEmptyStr(in.InputID, slotRec.TargetID),
			InputBindingRev: firstNonEmptyStr(in.InputBindingRev, slotRec.BindingRev),
			GuardState:      extquota.GuardStateReady,
		})
	}
	return slotOut, boxOut, nil
}

// FlushOutbox delegates directly to the single instance-level dispatcher DispatchNow.
func (w *LeaseOutboxWorker) FlushOutbox(ctx context.Context, serverID, currentBootID string) (int, error) {
	return w.DispatchNow(ctx, serverID, currentBootID)
}

// DispatchNow runs one serialized pass of the single instance-level dispatcher (V25).
// All timer, immediate refresh, and probe dispatch callers route through here.
func (w *LeaseOutboxWorker) DispatchNow(ctx context.Context, serverID, currentBootID string) (int, error) {
	if w == nil || w.authority == nil || w.repo == nil {
		return 0, cpaext.ErrAuthorityNotConfigured
	}
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return 0, nil
	}
	if !cpaext.IsGuardedWriteMode(w.authority) {
		return 0, nil
	}

	w.dispatchMu.Lock()
	defer w.dispatchMu.Unlock()

	w3Ready, _ := w.repo.Wave3SchemaReady(ctx)
	if !w3Ready {
		return w.dispatchLegacyOutboxLocked(ctx, serverID, currentBootID)
	}

	listNowMS := w.nowFunc().UTC().UnixMilli()
	// V29: Quarantine legacy pre-Wave-3 pending PUTs without delivery guards
	// before claiming so they are never auto-replayed; legacy DELETEs remain
	// pending for explicit standalone reconciliation.
	_, _ = w.repo.QuarantineLegacyUnguardedOutboxPuts(ctx, serverID, listNowMS)
	claimTTL := w.claimTTL
	if claimTTL <= 0 {
		claimTTL = defaultDeliveryClaimTTL
	}
	token := w.nextClaimToken()
	claimed, err := w.repo.ClaimDeliveries(ctx, extquota.ClaimDeliveryRequest{
		ServerID:     serverID,
		BootID:       "", // Include mismatched boot_id rows so we explicitly retire them.
		ClaimToken:   token,
		ClaimUntilMS: listNowMS + claimTTL.Milliseconds(),
		NowMS:        listNowMS,
		Limit:        defaultDispatchBatchLimit,
	})
	if err != nil {
		return 0, err
	}

	ackedCount := 0
	for _, entry := range claimed {
		if ctx.Err() != nil {
			return ackedCount, ctx.Err()
		}
		item := entry.Outbox
		guard := entry.Guard
		dispatchNowMS := w.nowFunc().UTC().UnixMilli()

		ack := func(status, guardState, code, lastErr string, attempts int, nextRetryMS, ackedMS int64, syncUp *extquota.LeaseSlotSyncUpdate) {
			finalErr := cpaext.SanitizeLegacyErrorText(lastErr)
			if status == extquota.OutboxStatusDead || status == extquota.OutboxStatusCancelled || status == extquota.OutboxStatusAcked {
				finalErr = lastErr
			}
			res, aErr := w.repo.AckDelivery(ctx, extquota.AckDeliveryRequest{
				Outbox:        item,
				ClaimToken:    token,
				OutboxStatus:  status,
				GuardState:    guardState,
				LastCode:      code,
				LastError:     finalErr,
				Attempts:      attempts,
				NextRetryAtMS: nextRetryMS,
				AckedAtMS:     ackedMS,
				SyncUpdate:    syncUp,
				NowMS:         w.nowFunc().UTC().UnixMilli(),
			})
			if errors.Is(aErr, extquota.ErrStaleClaimToken) {
				return
			}
			_ = res
			if status != extquota.OutboxStatusPending {
				w.forgetOutboxEpoch(item)
				updated := item
				updated.Status = status
				updated.Attempts = attempts
				updated.LastError = finalErr
				updated.AckedAtMS = ackedMS
				w.notifyWaiters(updated)
			}
		}

		// 1. CPA restarted (boot_id changed): old boot leases no longer exist in CPA memory.
		if currentBootID != "" && item.BootID != "" && item.BootID != currentBootID {
			var syncUp *extquota.LeaseSlotSyncUpdate
			if item.Op == extquota.OutboxOpPut {
				syncUp = &extquota.LeaseSlotSyncUpdate{
					ExpectedDesiredState: extquota.LeaseStateActive,
					NewDesiredState:      extquota.LeaseStateExpired,
					LeaseExpiresAtMS:     0,
				}
			}
			ack(extquota.OutboxStatusDead, extquota.GuardStateDone, "boot_id_mismatch", "boot_id changed on CPA restart", item.Attempts+1, 0, 0, syncUp)
			continue
		}

		// 2. Skip connections paused after 401/403 (keep pending & ready for later reconciliation).
		if paused, pCode := w.IsConnectionPaused(guard.ConnectionID); paused {
			ack(extquota.OutboxStatusPending, extquota.GuardStateReady, pCode, "connection paused pending auth recovery", item.Attempts, dispatchNowMS+10_000, 0, nil)
			continue
		}

		hdr := http.Header{}
		if item.BootID != "" {
			hdr.Set(cpaext.BootIDHeader, item.BootID)
		}
		var (
			req           cpaext.ManagementRequest
			putDeadlineMS int64
			action        cpaext.ExtAction
			slotPath      = cpaRuntimeOverridesBasePath + "/" + url.PathEscape(item.SlotID)
		)

		switch item.Op {
		case extquota.OutboxOpPut:
			var wire cpaext.RuntimeOverridePutRequestDTO
			if uErr := json.Unmarshal([]byte(item.PayloadJSON), &wire); uErr != nil {
				ack(extquota.OutboxStatusDead, extquota.GuardStateBlocked, "invalid_put_payload", "invalid PUT outbox payload", item.Attempts+1, 0, 0, &extquota.LeaseSlotSyncUpdate{
					ExpectedDesiredState: extquota.LeaseStateActive,
					NewDesiredState:      extquota.LeaseStateExpired,
				})
				continue
			}
			putDeadlineMS = wire.PolicyDeadlineUnixMS
			if isLegacyOrEmptyBindingRev(wire.BindingRev) && !strings.EqualFold(strings.TrimSpace(wire.Source), "codex_degradation") {
				ack(extquota.OutboxStatusCancelled, extquota.GuardStateDone, "legacy_binding_rev", "legacy or empty binding_rev", item.Attempts+1, 0, 0, &extquota.LeaseSlotSyncUpdate{
					ExpectedDesiredState: extquota.LeaseStateActive,
					NewDesiredState:      extquota.LeaseStateExpired,
				})
				continue
			}
			if putDeadlineMS <= 0 || putDeadlineMS-dispatchNowMS < 1000 {
				reason := "effective policy deadline expired before dispatch"
				if putDeadlineMS <= 0 {
					reason = "missing effective policy deadline"
				}
				ack(extquota.OutboxStatusDead, extquota.GuardStateDone, "deadline_expired", reason, item.Attempts+1, 0, 0, &extquota.LeaseSlotSyncUpdate{
					ExpectedDesiredState: extquota.LeaseStateActive,
					NewDesiredState:      extquota.LeaseStateExpired,
				})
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
			if guard.ExpectedSlotRev != nil && *guard.ExpectedSlotRev > 0 {
				hdr.Set(cpaext.HeaderExpectedSlotRevision, strconv.FormatUint(*guard.ExpectedSlotRev, 10))
			}
			req = cpaext.ManagementRequest{
				Method:  http.MethodDelete,
				Path:    slotPath,
				Headers: hdr,
				Body:    nil, // DELETE carries preconditions in headers only.
			}

		default:
			ack(extquota.OutboxStatusDead, extquota.GuardStateBlocked, "unknown_outbox_op", "unknown outbox op", item.Attempts+1, 0, 0, nil)
			continue
		}

		if !cpaext.IsActionAllowedByPolicy(w.authority, action) {
			ack(extquota.OutboxStatusPending, extquota.GuardStateReady, cpaext.ReasonActionNotEnabled, "", item.Attempts, dispatchNowMS+10_000, 0, nil)
			continue
		}

		anchor, hasAnchor, anchorErr := w.resolveOutboxEpoch(ctx, item, &guard)
		if anchorErr != nil {
			ack(extquota.OutboxStatusPending, extquota.GuardStateReady, "epoch_lookup_error", "", item.Attempts, dispatchNowMS+5_000, 0, nil)
			return ackedCount, anchorErr
		}
		if !hasAnchor {
			ack(extquota.OutboxStatusPending, extquota.GuardStateBlocked, "missing_connection_epoch", "missing connection epoch anchor", item.Attempts, 0, 0, nil)
			continue
		}

		// Check cached capability ONLY (zero HTTP requests before DoGuardedWrite verifies live epoch!).
		strictGuard := false
		if ca, ok := w.authority.(interface{ HasCachedCapability(uint64, string) bool }); ok {
			strictGuard = ca.HasCachedCapability(anchor.ConnectionEpoch, cpaext.CapLeaseGuardV1)
		}
		reqCaps := []string{cpaext.CapRuntimeLeaseV1}
		if strictGuard {
			reqCaps = append(reqCaps, cpaext.CapLeaseGuardV1)
		}
		guardSpec := cpaext.WriteGuardSpec{
			Action:                  action,
			RequiredCapabilities:    reqCaps,
			InstallationID:          anchor.InstallationID,
			ConnectionID:            anchor.ConnectionID,
			ExpectedServerID:        item.ServerID,
			ExpectedBootID:          item.BootID,
			ExpectedConnectionEpoch: cpaext.Uint64Ptr(anchor.ConnectionEpoch),
			RequirePersisted:        true,
			StrictGuard:             strictGuard,
		}

		resp, doErr := cpaext.DoGuardedWrite(ctx, w.authority, guardSpec, req)
		ackNowMS := w.nowFunc().UTC().UnixMilli()
		attempt := item.Attempts + 1

		if doErr != nil {
			if cpaext.IsWritePolicyError(doErr) {
				ack(extquota.OutboxStatusPending, extquota.GuardStateReady, cpaext.ReasonWriteModeObserve, "", item.Attempts, ackNowMS+10_000, 0, nil)
				continue
			}
			if errors.Is(doErr, cpaext.ErrGenerationMismatch) || errors.Is(doErr, cpaext.ErrIdentityNotPersisted) {
				status := extquota.OutboxStatusDead
				var syncUp *extquota.LeaseSlotSyncUpdate
				if item.Op == extquota.OutboxOpPut {
					status = extquota.OutboxStatusCancelled
					syncUp = &extquota.LeaseSlotSyncUpdate{
						ExpectedDesiredState: extquota.LeaseStateActive,
						NewDesiredState:      extquota.LeaseStateExpired,
					}
				}
				ack(status, extquota.GuardStateDone, "generation_mismatch", "HTTP 409 (generation_mismatch)", attempt, 0, 0, syncUp)
				continue
			}
			var statusErr *cpaext.ManagementStatusError
			if errors.As(doErr, &statusErr) && (statusErr.StatusCode == http.StatusUnauthorized || statusErr.StatusCode == http.StatusForbidden) {
				proj := statusErr.SanitizedProjection()
				w.PauseConnection(anchor.ConnectionID, proj.Code)
				ack(extquota.OutboxStatusPending, extquota.GuardStateReady, proj.Code, proj.Summary(), attempt, ackNowMS+60_000, 0, nil)
				continue
			}
			// Transient network failure: retry with bounded jitter up to maxOutboxAttempts.
			w.handleRetryableFailure(item, putDeadlineMS, attempt, 0, "transient_network_error", "network_error", ackNowMS, ack)
			continue
		}

		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			var syncUp *extquota.LeaseSlotSyncUpdate
			if item.Op == extquota.OutboxOpPut {
				if len(resp.Body) > 0 {
					var slotDTO cpaext.RuntimeOverrideSlotDTO
					if uErr := json.Unmarshal(resp.Body, &slotDTO); uErr == nil {
						if resp.ServerID != "" && item.ServerID != "" && resp.ServerID != item.ServerID {
							ack(extquota.OutboxStatusPending, extquota.GuardStateBlocked, "server_id_mismatch", "HTTP 409 (server_id_mismatch)", attempt, 0, 0, nil)
							continue
						}
						exp := slotDTO.ExpiresAtUnixMS
						if exp == 0 && slotDTO.TTLSeconds > 0 {
							exp = ackNowMS + int64(slotDTO.TTLSeconds)*1000
						}
						if putDeadlineMS > 0 && (exp == 0 || exp > putDeadlineMS) {
							exp = putDeadlineMS
						}
						syncUp = &extquota.LeaseSlotSyncUpdate{
							ExpectedDesiredState: extquota.LeaseStateActive,
							NewDesiredState:      extquota.LeaseStateActive,
							LeaseExpiresAtMS:     exp,
							Suppressed:           slotDTO.Suppressed,
							SuppressedReason:     slotDTO.SuppressedReason,
						}
					} else {
						// Unreadable 2xx body: hold for reconcile instead of falsely declaring active.
						ack(extquota.OutboxStatusPending, extquota.GuardStateBlocked, "invalid_ack_body", "invalid 2xx response body", attempt, 0, 0, nil)
						continue
					}
				}
			} else if item.Op == extquota.OutboxOpDelete {
				syncUp = &extquota.LeaseSlotSyncUpdate{
					ExpectedDesiredState: extquota.LeaseStateRevoked,
					NewDesiredState:      extquota.LeaseStateRevoked,
				}
			}
			ack(extquota.OutboxStatusAcked, extquota.GuardStateDone, "ok", "", attempt, 0, ackNowMS, syncUp)
			ackedCount++

		case item.Op == extquota.OutboxOpDelete && resp.StatusCode == http.StatusNotFound:
			// V26/V27: DELETE 404 is idempotent ONLY when same-instance target slot is absent,
			// NEVER when the route itself is missing or capability disappeared.
			proj := cpaext.ProjectManagementError(resp.StatusCode, resp.Headers, resp.Body, "not_found", ackNowMS)
			sameInstance := resp.ServerID == "" || item.ServerID == "" || resp.ServerID == item.ServerID
			if !sameInstance {
				ack(extquota.OutboxStatusPending, extquota.GuardStateBlocked, "server_id_mismatch", proj.Summary(), attempt, 0, 0, nil)
				continue
			}
			if proj.Code == "route_not_found" || isPlainRouteNotFound(resp.Body) {
				ack(extquota.OutboxStatusPending, extquota.GuardStateBlocked, "route_not_found", proj.Summary(), attempt, 0, 0, nil)
				continue
			}
			syncUp := &extquota.LeaseSlotSyncUpdate{
				ExpectedDesiredState: extquota.LeaseStateRevoked,
				NewDesiredState:      extquota.LeaseStateRevoked,
			}
			ack(extquota.OutboxStatusAcked, extquota.GuardStateDone, "slot_not_found", "", attempt, 0, ackNowMS, syncUp)
			ackedCount++

		case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity:
			// Permanent client/validation failure: block immediately so head-of-line 64 rows never starve.
			proj := cpaext.ProjectManagementError(resp.StatusCode, resp.Headers, resp.Body, "invalid_request", ackNowMS)
			ack(extquota.OutboxStatusDead, extquota.GuardStateBlocked, proj.Code, proj.Summary(), attempt, 0, 0, nil)

		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			// Auth rejection: pause connection deliveries without killing the command.
			proj := cpaext.ProjectManagementError(resp.StatusCode, resp.Headers, resp.Body, "unauthorized", ackNowMS)
			w.PauseConnection(anchor.ConnectionID, proj.Code)
			ack(extquota.OutboxStatusPending, extquota.GuardStateReady, proj.Code, proj.Summary(), attempt, ackNowMS+60_000, 0, nil)

		case resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusPreconditionFailed:
			// Branch strictly by stable canonical error code.
			proj := cpaext.ProjectManagementError(resp.StatusCode, resp.Headers, resp.Body, "conflict", ackNowMS)
			switch proj.Code {
			case "boot_id_mismatch", "server_id_mismatch", "binding_rev_mismatch", "catalog_drift", "deadline_expired":
				status := extquota.OutboxStatusDead
				var syncUp *extquota.LeaseSlotSyncUpdate
				if item.Op == extquota.OutboxOpPut {
					status = extquota.OutboxStatusCancelled
					syncUp = &extquota.LeaseSlotSyncUpdate{
						ExpectedDesiredState: extquota.LeaseStateActive,
						NewDesiredState:      extquota.LeaseStateExpired,
					}
				}
				ack(status, extquota.GuardStateDone, proj.Code, proj.Summary(), attempt, 0, 0, syncUp)
			case "writer_epoch_conflict", "writer_fenced", "fenced_epoch":
				w.markWriterNeedsReclaim()
				retryDelay := w.backoffMillisWithJitter(attempt, 0)
				ack(extquota.OutboxStatusPending, extquota.GuardStateReady, proj.Code, proj.Summary(), attempt, ackNowMS+retryDelay, 0, nil)
			default:
				// Version/revision/ETag/operation_id conflict: stop retrying and require reconcile.
				ack(extquota.OutboxStatusDead, extquota.GuardStateBlocked, proj.Code, proj.Summary(), attempt, 0, 0, nil)
			}

		case resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode <= 599):
			proj := cpaext.ProjectManagementError(resp.StatusCode, resp.Headers, resp.Body, "", ackNowMS)
			retryAfter := cpaext.ParseRetryAfterHeaderWithClock(resp.Headers, w.nowFunc())
			w.handleRetryableFailure(item, putDeadlineMS, attempt, retryAfter, proj.Code, proj.Summary(), ackNowMS, ack)

		default:
			proj := cpaext.ProjectManagementError(resp.StatusCode, resp.Headers, resp.Body, "unexpected_status", ackNowMS)
			w.handleRetryableFailure(item, putDeadlineMS, attempt, 0, proj.Code, proj.Summary(), ackNowMS, ack)
		}
	}
	return ackedCount, nil
}

func (w *LeaseOutboxWorker) handleRetryableFailure(
	item extquota.LeaseOutboxRecord,
	putDeadlineMS int64,
	attempt int,
	retryAfterSec int,
	code string,
	summary string,
	ackNowMS int64,
	ack func(status, guardState, code, lastErr string, attempts int, nextRetryMS, ackedMS int64, syncUp *extquota.LeaseSlotSyncUpdate),
) {
	if item.Op == extquota.OutboxOpPut && putDeadlineMS > 0 && putDeadlineMS-ackNowMS < 1000 {
		ack(extquota.OutboxStatusDead, extquota.GuardStateDone, "deadline_expired", "deadline expired during retry", attempt, 0, 0, &extquota.LeaseSlotSyncUpdate{
			ExpectedDesiredState: extquota.LeaseStateActive,
			NewDesiredState:      extquota.LeaseStateExpired,
		})
		return
	}
	if attempt >= maxOutboxAttempts {
		if item.Op == extquota.OutboxOpDelete {
			// DELETE revocation intent is NEVER dropped after max attempts; block for reconcile.
			ack(extquota.OutboxStatusPending, extquota.GuardStateBlocked, "delete_max_attempts_reconcile", summary, attempt, 0, 0, nil)
			return
		}
		ack(extquota.OutboxStatusDead, extquota.GuardStateBlocked, code, summary, attempt, 0, 0, nil)
		return
	}
	delayMS := w.backoffMillisWithJitter(attempt, retryAfterSec)
	nextRetry := ackNowMS + delayMS
	if item.Op == extquota.OutboxOpPut && putDeadlineMS > 0 && nextRetry >= putDeadlineMS {
		// Retries never extend past the pinned absolute deadline.
		ack(extquota.OutboxStatusDead, extquota.GuardStateDone, "deadline_expired", summary, attempt, 0, 0, &extquota.LeaseSlotSyncUpdate{
			ExpectedDesiredState: extquota.LeaseStateActive,
			NewDesiredState:      extquota.LeaseStateExpired,
		})
		return
	}
	ack(extquota.OutboxStatusPending, extquota.GuardStateReady, code, summary, attempt, nextRetry, 0, nil)
}

func isPlainRouteNotFound(body []byte) bool {
	s := strings.ToLower(strings.TrimSpace(string(body)))
	return s == "404 page not found" || strings.Contains(s, "route_not_found")
}

// dispatchLegacyOutboxLocked handles pre-Wave3 schema test environments without
// ext_cpa_delivery_guards while preserving strict header sanitization and error projection.
func (w *LeaseOutboxWorker) dispatchLegacyOutboxLocked(ctx context.Context, serverID, currentBootID string) (int, error) {
	listNowMS := w.nowFunc().UTC().UnixMilli()
	items, err := w.repo.ListPendingOutbox(ctx, serverID, listNowMS, defaultDispatchBatchLimit)
	if err != nil {
		return 0, err
	}
	ackedCount := 0
	for _, item := range items {
		if ctx.Err() != nil {
			return ackedCount, ctx.Err()
		}
		dispatchNowMS := w.nowFunc().UTC().UnixMilli()
		if currentBootID != "" && item.BootID != "" && item.BootID != currentBootID {
			var syncUpdate *extquota.LeaseSlotSyncUpdate
			if item.Op == extquota.OutboxOpPut {
				syncUpdate = &extquota.LeaseSlotSyncUpdate{
					ExpectedDesiredState: extquota.LeaseStateActive,
					NewDesiredState:      extquota.LeaseStateExpired,
				}
			}
			_, _ = w.repo.AckOutboxAndSyncSlotIfCurrent(ctx, item, extquota.OutboxStatusDead, "boot_id changed on CPA restart", item.Attempts+1, 0, syncUpdate, dispatchNowMS)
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
				_, _ = w.repo.AckOutboxAndSyncSlotIfCurrent(ctx, item, extquota.OutboxStatusDead, "invalid PUT outbox payload", item.Attempts+1, 0, nil, dispatchNowMS)
				continue
			}
			putDeadlineMS = wire.PolicyDeadlineUnixMS
			if putDeadlineMS <= 0 || putDeadlineMS-dispatchNowMS < 1000 {
				_, _ = w.repo.AckOutboxAndSyncSlotIfCurrent(ctx, item, extquota.OutboxStatusDead, "effective policy deadline expired before dispatch", item.Attempts+1, 0, nil, dispatchNowMS)
				continue
			}
			action = actionForPutSource(wire.Source)
			req = cpaext.ManagementRequest{Method: http.MethodPut, Path: slotPath, Headers: hdr, Body: []byte(item.PayloadJSON)}
		case extquota.OutboxOpDelete:
			action = cpaext.ActionAutoRecover
			hdr.Set(cpaext.HeaderWriterEpoch, strconv.FormatUint(item.WriterEpoch, 10))
			hdr.Set(cpaext.HeaderSlotRevision, strconv.FormatUint(item.Revision, 10))
			req = cpaext.ManagementRequest{Method: http.MethodDelete, Path: slotPath, Headers: hdr}
		default:
			_, _ = w.repo.AckOutboxAndSyncSlotIfCurrent(ctx, item, extquota.OutboxStatusDead, "unknown outbox op", item.Attempts+1, 0, nil, dispatchNowMS)
			continue
		}
		if !cpaext.IsActionAllowedByPolicy(w.authority, action) {
			continue
		}
		anchor, hasAnchor, anchorErr := w.resolveOutboxEpoch(ctx, item, nil)
		if anchorErr != nil || !hasAnchor {
			continue
		}
		resp, doErr := cpaext.DoGuardedWrite(ctx, w.authority, cpaext.WriteGuardSpec{
			Action:                  action,
			RequiredCapabilities:    []string{cpaext.CapRuntimeLeaseV1},
			InstallationID:          anchor.InstallationID,
			ConnectionID:            anchor.ConnectionID,
			ExpectedServerID:        item.ServerID,
			ExpectedBootID:          item.BootID,
			ExpectedConnectionEpoch: cpaext.Uint64Ptr(anchor.ConnectionEpoch),
			RequirePersisted:        true,
		}, req)
		ackNowMS := w.nowFunc().UTC().UnixMilli()
		if doErr != nil {
			if cpaext.IsWritePolicyError(doErr) {
				continue
			}
			if errors.Is(doErr, cpaext.ErrGenerationMismatch) || errors.Is(doErr, cpaext.ErrIdentityNotPersisted) {
				status := extquota.OutboxStatusDead
				if item.Op == extquota.OutboxOpPut {
					status = extquota.OutboxStatusCancelled
				}
				_, _ = w.repo.AckOutboxAndSyncSlotIfCurrent(ctx, item, status, "HTTP 409 (generation_mismatch)", item.Attempts+1, 0, nil, ackNowMS)
				w.forgetOutboxEpoch(item)
				continue
			}
			_ = w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusPending, "network_error", item.Attempts+1, ackNowMS+w.backoffMillisWithJitter(item.Attempts+1, 0), 0, ackNowMS)
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var syncUp *extquota.LeaseSlotSyncUpdate
			if item.Op == extquota.OutboxOpPut && len(resp.Body) > 0 {
				var slotDTO cpaext.RuntimeOverrideSlotDTO
				if json.Unmarshal(resp.Body, &slotDTO) == nil {
					exp := slotDTO.ExpiresAtUnixMS
					if putDeadlineMS > 0 && (exp == 0 || exp > putDeadlineMS) {
						exp = putDeadlineMS
					}
					syncUp = &extquota.LeaseSlotSyncUpdate{
						ExpectedDesiredState: extquota.LeaseStateActive,
						NewDesiredState:      extquota.LeaseStateActive,
						LeaseExpiresAtMS:     exp,
						Suppressed:           slotDTO.Suppressed,
						SuppressedReason:     slotDTO.SuppressedReason,
					}
				}
			}
			_, _ = w.repo.AckOutboxAndSyncSlotIfCurrent(ctx, item, extquota.OutboxStatusAcked, "", item.Attempts+1, ackNowMS, syncUp, ackNowMS)
			ackedCount++
		} else {
			proj := cpaext.ProjectManagementError(resp.StatusCode, resp.Headers, resp.Body, "", ackNowMS)
			_ = w.repo.MarkOutboxStatus(ctx, item.ServerID, item.BootID, item.SlotID, item.WriterEpoch, item.Revision,
				extquota.OutboxStatusPending, proj.Summary(), item.Attempts+1, ackNowMS+w.backoffMillisWithJitter(item.Attempts+1, proj.RetryAfterSeconds), 0, ackNowMS)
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
			_, _ = w.repo.ExpireLeaseSlotIfCurrent(ctx, slot.ServerID, slot.SlotID, slot.BootID, slot.WriterEpoch, slot.MaxRevision, nowMS)
			continue
		}
		if nowMS >= slot.LeaseExpiresAtMS {
			_, _ = w.repo.ExpireLeaseSlotIfCurrent(ctx, slot.ServerID, slot.SlotID, slot.BootID, slot.WriterEpoch, slot.MaxRevision, nowMS)
			continue
		}
		halfPointMS := slot.UpdatedAtMS + (slot.LeaseExpiresAtMS-slot.UpdatedAtMS)/2
		if nowMS < halfPointMS {
			continue
		}
		if w.isScopeFenced(slot.Source, slot.TargetKind, slot.TargetID) {
			continue
		}

		stillExhausted, pollSec, resetAtMS, checkErr := freshChecker(ctx, slot)
		if checkErr != nil || !stillExhausted {
			continue
		}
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

// FenceAndDisable performs atomic policy-change fencing using BeginPolicyChange
// and conditional CompleteFence (V09-V13). It never overwrites whole control_epochs rows.
func (w *LeaseOutboxWorker) FenceAndDisable(ctx context.Context, snap cpaext.AuthoritySnapshot, req FenceRequest) (FenceResult, error) {
	if w == nil || w.repo == nil {
		return FenceResult{}, cpaext.ErrAuthorityNotConfigured
	}
	nowMS := w.nowFunc().UTC().UnixMilli()

	// Step 1: Immediately engage local scope fence before any DB or network call.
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
	bootID := snap.BootID

	var epoch extquota.ControlEpoch
	if existing, err := w.repo.GetControlEpoch(ctx, instID, connID); err == nil {
		epoch = existing
		if serverID == "" {
			serverID = existing.ServerID
		}
		if bootID == "" {
			bootID = existing.BootID
		}
	}
	if serverID == "" {
		serverID = "local"
	}

	// If local writer_epoch is unknown (0), query CPA GET /runtime-overrides before fencing
	// rather than sending min_writer_epoch=0 (which strict CPA rejects).
	var fenceThrough uint64 = epoch.WriterEpoch
	if fenceThrough == 0 && w.authority != nil && cpaext.IsGuardedWriteMode(w.authority) && snap.ServerID != "" {
		if listResp, lErr := w.ReconcileRuntimeOverrides(ctx, snap); lErr == nil {
			if listResp.WriterEpoch > fenceThrough {
				fenceThrough = listResp.WriterEpoch
			}
			if listResp.FencedEpoch > fenceThrough {
				fenceThrough = listResp.FencedEpoch
			}
		}
	}

	// Step 2: Atomic single-tx BeginPolicyChange (increments control_rev once, cancels pending PUTs,
	// invalidates held claims, inserts ext_cpa_fence_ops + audit atomically).
	var candidates []string
	if !req.RevokeAll && strings.TrimSpace(req.Source) != "" {
		candidates = []string{strings.ToLower(strings.TrimSpace(req.Source))}
	}
	var fenceOverride *uint64
	if fenceThrough > 0 {
		v := fenceThrough
		fenceOverride = &v
	}
	beginRes, err := w.repo.BeginPolicyChange(ctx, extquota.BeginPolicyChangeRequest{
		InstallationID:        instID,
		ConnectionID:          connID,
		ConnectionEpoch:       snap.ConnectionEpoch,
		ServerID:              serverID,
		BootID:                bootID,
		WriterID:              w.writerID,
		FenceTargetKind:       strings.TrimSpace(req.TargetKind),
		FenceTargetID:         strings.TrimSpace(req.TargetID),
		CandidateFenceSources: candidates,
		RevokeAll:             req.RevokeAll,
		OpIDPrefix:            "fence",
		FenceThroughOverride:  fenceOverride,
		Reason:                firstNonEmptyStr(req.Reason, "operator_disable_or_switch"),
		AuditCategory:         "lease",
		AuditAction:           "fence",
		NowMS:                 nowMS,
	})
	if err != nil {
		return FenceResult{}, err
	}

	res, execErr := w.ExecuteFenceOps(ctx, snap, beginRes.FenceOps)
	res.ControlRev = beginRes.ControlRev
	res.CancelledOutbox = beginRes.CancelledOutbox
	res.SkippedSharedScopes = beginRes.SkippedSharedScopes
	if len(beginRes.FenceOps) == 0 && len(beginRes.SkippedSharedScopes) > 0 {
		res.Status = "skipped_shared_scope"
		res.ReconcileStatus = beginRes.Control.ReconcileStatus
		res.PendingReconcile = false
	}
	return res, execErr
}

// ExecuteFenceOps sends POST /v8/management/extensions/writer/fence for each
// persisted FenceOpRecord and applies results conditionally via CompleteFence.
func (w *LeaseOutboxWorker) ExecuteFenceOps(ctx context.Context, snap cpaext.AuthoritySnapshot, ops []extquota.FenceOpRecord) (FenceResult, error) {
	result := FenceResult{
		Status:          "disabled",
		ReconcileStatus: extquota.ReconcileStatusFenced,
		FenceOpIDs:      make([]string, 0, len(ops)),
	}
	if len(ops) == 0 {
		return result, nil
	}
	nowMS := w.nowFunc().UTC().UnixMilli()
	strictGuard := hasStrictLeaseGuard(snap)
	reqCaps := []string{cpaext.CapRuntimeLeaseV1}
	if strictGuard {
		reqCaps = append(reqCaps, cpaext.CapLeaseGuardV1)
	}

	for _, op := range ops {
		result.FenceOpIDs = append(result.FenceOpIDs, op.OpID)
		if op.FenceThrough == 0 {
			// Strict fence forbids min_writer_epoch=0; preserve pending op for reconcile.
			cRes, _ := w.repo.CompleteFence(ctx, extquota.CompleteFenceRequest{
				OpID:            op.OpID,
				InstallationID:  op.InstallationID,
				ConnectionID:    op.ConnectionID,
				ConnectionEpoch: op.ConnectionEpoch,
				ServerID:        op.ServerID,
				BootID:          op.BootID,
				ControlRev:      op.ControlRev,
				State:           extquota.FenceOpStateUnknown,
				LastCode:        "writer_epoch_unknown",
				NowMS:           nowMS,
			})
			result.PendingReconcile = true
			result.Status = extquota.ReconcileStatusPendingReconcile
			result.ReconcileStatus = extquota.ReconcileStatusPendingReconcile
			result.LastCode = "writer_epoch_unknown"
			if cRes.FencedEpoch > result.FencedEpoch {
				result.FencedEpoch = cRes.FencedEpoch
			}
			continue
		}

		if w.authority == nil {
			cRes, _ := w.repo.CompleteFence(ctx, extquota.CompleteFenceRequest{
				OpID:            op.OpID,
				InstallationID:  op.InstallationID,
				ConnectionID:    op.ConnectionID,
				ConnectionEpoch: op.ConnectionEpoch,
				ServerID:        op.ServerID,
				BootID:          op.BootID,
				ControlRev:      op.ControlRev,
				State:           extquota.FenceOpStateUnknown,
				LastCode:        cpaext.ReasonAuthorityUnconfigured,
				NowMS:           nowMS,
			})
			result.PendingReconcile = true
			result.Status = extquota.ReconcileStatusPendingReconcile
			result.ReconcileStatus = extquota.ReconcileStatusPendingReconcile
			result.LastCode = cpaext.ReasonAuthorityUnconfigured
			if cRes.FencedEpoch > result.FencedEpoch {
				result.FencedEpoch = cRes.FencedEpoch
			}
			continue
		}

		fenceWire := cpaext.WriterFenceRequestDTO{
			OperationID:    op.OpID,
			WriterID:       op.WriterID,
			MinWriterEpoch: op.FenceThrough,
			Source:         op.Source,
			TargetKind:     op.TargetKind,
			TargetID:       op.TargetID,
			RevokeAll:      op.RevokeAll,
			Reason:         "policy_fence",
		}
		wireBody, mErr := json.Marshal(fenceWire)
		if mErr != nil {
			return result, mErr
		}
		hdr := http.Header{}
		if op.BootID != "" {
			hdr.Set(cpaext.BootIDHeader, op.BootID)
		}
		fenceSpec := cpaext.WriteGuardSpec{
			Action:                  cpaext.ActionControlledDisable,
			RequiredCapabilities:    reqCaps,
			InstallationID:          firstNonEmptyStr(snap.InstallationID, op.InstallationID),
			ConnectionID:            firstNonEmptyStr(snap.ConnectionID, op.ConnectionID),
			ExpectedServerID:        op.ServerID,
			ExpectedBootID:          op.BootID,
			ExpectedConnectionEpoch: cpaext.Uint64Ptr(snap.ConnectionEpoch),
			RequirePersisted:        false,
			StrictGuard:             strictGuard,
		}
		resp, doErr := cpaext.DoGuardedWrite(ctx, w.authority, fenceSpec, cpaext.ManagementRequest{
			Method:  http.MethodPost,
			Path:    cpaWriterFencePath,
			Headers: hdr,
			Body:    wireBody,
		})
		if doErr != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			code := "fence_request_failed"
			msg := cpaext.StaticErrorHint(0, code)
			if doErr != nil {
				var statusErr *cpaext.ManagementStatusError
				if errors.As(doErr, &statusErr) {
					proj := statusErr.SanitizedProjection()
					code = proj.Code
					msg = proj.Summary()
				} else if errors.Is(doErr, cpaext.ErrWriteModeObserve) {
					code = cpaext.ReasonWriteModeObserve
					msg = cpaext.StaticErrorHint(0, code)
				} else if errors.Is(doErr, cpaext.ErrWriteFrozen) {
					code = cpaext.ReasonTrialHoldActive
					msg = cpaext.StaticErrorHint(0, code)
				}
			} else {
				proj := cpaext.ProjectManagementError(resp.StatusCode, resp.Headers, resp.Body, "fence_request_failed", nowMS)
				code = proj.Code
				msg = proj.Summary()
			}
			cRes, _ := w.repo.CompleteFence(ctx, extquota.CompleteFenceRequest{
				OpID:            op.OpID,
				InstallationID:  op.InstallationID,
				ConnectionID:    op.ConnectionID,
				ConnectionEpoch: op.ConnectionEpoch,
				ServerID:        op.ServerID,
				BootID:          op.BootID,
				ControlRev:      op.ControlRev,
				State:           extquota.FenceOpStateUnknown,
				LastCode:        code,
				NowMS:           nowMS,
			})
			if cRes.FencedEpoch > result.FencedEpoch {
				result.FencedEpoch = cRes.FencedEpoch
			}
			if cRes.ControlRevAdvanced {
				result.ControlRevAdvanced = true
			}
			result.PendingReconcile = true
			result.Status = extquota.ReconcileStatusPendingReconcile
			result.ReconcileStatus = extquota.ReconcileStatusPendingReconcile
			result.LastCode = code
			result.ErrorMessage = msg
			continue
		}

		var fenceResp cpaext.WriterFenceResponseDTO
		if uErr := json.Unmarshal(resp.Body, &fenceResp); uErr != nil {
			_, _ = w.repo.CompleteFence(ctx, extquota.CompleteFenceRequest{
				OpID:            op.OpID,
				InstallationID:  op.InstallationID,
				ConnectionID:    op.ConnectionID,
				ConnectionEpoch: op.ConnectionEpoch,
				ServerID:        op.ServerID,
				BootID:          op.BootID,
				ControlRev:      op.ControlRev,
				State:           extquota.FenceOpStateUnknown,
				LastCode:        "invalid_fence_response",
				NowMS:           nowMS,
			})
			result.PendingReconcile = true
			result.Status = extquota.ReconcileStatusPendingReconcile
			result.ReconcileStatus = extquota.ReconcileStatusPendingReconcile
			result.LastCode = "invalid_fence_response"
			result.ErrorMessage = "failed to decode writer fence response"
			continue
		}

		cRes, _ := w.repo.CompleteFence(ctx, extquota.CompleteFenceRequest{
			OpID:             op.OpID,
			InstallationID:   op.InstallationID,
			ConnectionID:     op.ConnectionID,
			ConnectionEpoch:  op.ConnectionEpoch,
			ServerID:         op.ServerID,
			BootID:           op.BootID,
			ControlRev:       op.ControlRev,
			FencedEpoch:      fenceResp.FencedEpoch,
			State:            extquota.FenceOpStateConfirmed,
			LastCode:         "ok",
			MarkSlotsRevoked: true,
			NowMS:            nowMS,
		})
		if fenceResp.FencedEpoch >= op.FenceThrough || op.RevokeAll {
			// V11: Instance writer_epoch is now fenced; next claim for another target
			// will GET /runtime-overrides first and re-claim omitting expected_writer_epoch.
			w.markWriterNeedsReclaim()
		}
		if cRes.FencedEpoch > result.FencedEpoch {
			result.FencedEpoch = cRes.FencedEpoch
		}
		result.RevokedSlots += fenceResp.RevokedSlots
		if fenceResp.FencedAtUnixMS > result.FencedAtMS {
			result.FencedAtMS = fenceResp.FencedAtUnixMS
		}
		if cRes.ControlRevAdvanced {
			result.ControlRevAdvanced = true
			if !result.PendingReconcile {
				result.Status = "control_rev_advanced"
			}
		}
	}
	return result, nil
}

func scopeFenceKey(source, targetKind, targetID string) string {
	return strings.ToLower(strings.TrimSpace(source)) + "|" + strings.TrimSpace(targetKind) + "|" + strings.TrimSpace(targetID)
}

func deterministicJitterMS(attempt int) int64 {
	// Deterministic bounded jitter [0, 250ms * attempt%5] avoiding rand contention/flakiness.
	return int64(attempt%5) * 250
}

func (w *LeaseOutboxWorker) backoffMillisWithJitter(attempts int, retryAfterSec int) int64 {
	if retryAfterSec > 0 {
		jitter := int64(0)
		if w != nil && w.jitterFn != nil {
			jitter = w.jitterFn(attempts)
		}
		return int64(retryAfterSec)*1000 + jitter
	}
	if attempts < 1 {
		attempts = 1
	}
	baseMS := (int64(2) << min(attempts-1, 6)) * 1000
	jitter := int64(0)
	if w != nil && w.jitterFn != nil {
		jitter = w.jitterFn(attempts)
	}
	return baseMS + jitter
}
