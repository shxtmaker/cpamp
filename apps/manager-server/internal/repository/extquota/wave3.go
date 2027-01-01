package extquota

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const (
	// FenceOpStatePending marks a fence intent waiting for remote execution.
	FenceOpStatePending = "pending"
	// FenceOpStateUnknown marks a fence op whose remote outcome is unconfirmed.
	FenceOpStateUnknown = "unknown"
	// FenceOpStateConfirmed marks a fence op confirmed by CPA.
	FenceOpStateConfirmed = "confirmed"
	// FenceOpStateReleased marks a confirmed fence op superseded by re-enablement.
	FenceOpStateReleased = "released"

	// GuardPolicyKindQuota identifies quota-driven lease deliveries.
	GuardPolicyKindQuota = "quota"
	// GuardPolicyKindProbe identifies probe-driven lease deliveries.
	GuardPolicyKindProbe = "probe"
	// GuardPolicyKindCleanup identifies explicit cleanup revocations.
	GuardPolicyKindCleanup = "cleanup"

	// GuardStateReady marks a delivery guard eligible for claiming.
	GuardStateReady = "ready"
	// GuardStateHeld marks a delivery guard leased to a single dispatcher attempt.
	GuardStateHeld = "held"
	// GuardStateBlocked marks a delivery guard permanently blocked (excluded from LIMIT 64).
	GuardStateBlocked = "blocked"
	// GuardStateDone marks a terminal delivery guard.
	GuardStateDone = "done"
)

var (
	// ErrControlRevConflict indicates ext_cpa_control_epochs.policy_rev did not match expected version.
	ErrControlRevConflict = errors.New("extquota: control_rev conflict")
	// ErrConfigRevConflict indicates ext_cpa_provider_quota_configs.policy_rev did not match expected version.
	ErrConfigRevConflict = errors.New("extquota: config policy_rev conflict")
	// ErrSharedSlotOwnership indicates a shared slot is still owned by another active auto scope.
	ErrSharedSlotOwnership = errors.New("extquota: shared slot still owned by another active scope")
	// ErrAmbiguousSlotOwnership indicates slot ownership cannot be uniquely resolved.
	ErrAmbiguousSlotOwnership = errors.New("extquota: slot ownership is ambiguous")
	// ErrStaleClaimToken indicates an ack attempted to commit with a missing, expired, or replaced claim token.
	ErrStaleClaimToken = errors.New("extquota: stale or expired delivery guard claim token")
	// ErrFenceOpNotFound indicates the requested fence op does not exist.
	ErrFenceOpNotFound = errors.New("extquota: fence op not found")
	// ErrFenceOpConflict indicates fence op identity or control_rev did not match.
	ErrFenceOpConflict = errors.New("extquota: fence op state or identity mismatch")
	// ErrEvidenceRegression indicates an older or conflicting observation attempted to regress evidence head state.
	ErrEvidenceRegression = errors.New("extquota: evidence observation regressed or stale")
	// ErrWave3SchemaNotReady indicates Wave 3 extension tables are not migrated or verified yet.
	ErrWave3SchemaNotReady = errors.New("extquota: ext_cpa wave3 tables not initialized")
	// ErrLegacyWindowStateTableMissing indicates legacy ext_cpa_provider_quota_window_states does not exist.
	ErrLegacyWindowStateTableMissing = errors.New("extquota: legacy window state table does not exist")
)

// FenceOpRecord maps to ext_cpa_fence_ops.
type FenceOpRecord struct {
	OpID            string
	InstallationID  string
	ConnectionID    string
	ConnectionEpoch uint64
	ServerID        string
	BootID          string
	WriterID        string
	FenceThrough    uint64
	ControlRev      uint64
	Source          string
	TargetKind      string
	TargetID        string
	RevokeAll       bool
	State           string
	UpdatedAtMS     int64
	LastCode        string
}

// EvidenceHeadKey is the full primary key of ext_cpa_evidence_heads.
type EvidenceHeadKey struct {
	InstallationID  string
	ConnectionID    string
	ConnectionEpoch uint64
	ServerID        string
	BootID          string
	Source          string
	TargetKind      string
	TargetID        string
	BindingRev      string
	ScopeKey        string
	ConstraintID    string
	ModelScope      string
	SlotID          string
}

// EvidenceHeadRecord maps to ext_cpa_evidence_heads, including last_sample_id
// and consumed_sample_id for timestamp-less direct subscription sources.
type EvidenceHeadRecord struct {
	EvidenceHeadKey
	ConfigRev        uint64
	ObservedMS       int64
	ConsumedMS       int64
	LastSampleID     string
	ConsumedSampleID string
	Streak           int
	ResetAtMS        int64
}

// DeliveryGuardRecord maps to ext_cpa_delivery_guards.
type DeliveryGuardRecord struct {
	ServerID        string
	BootID          string
	SlotID          string
	WriterEpoch     uint64
	Revision        uint64
	InstallationID  string
	ConnectionID    string
	ConnectionEpoch uint64
	ControlRev      uint64
	PolicyKind      string
	PolicyRev       uint64
	ScopeKey        string
	ExpectedSlotRev *uint64
	InputKind       string
	InputID         string
	InputBindingRev string
	GuardState      string
	ClaimToken      string
	ClaimUntilMS    int64
	LastCode        string
}

// ClaimedDelivery bundles a claimed outbox row, its guard row, and the optional slot snapshot.
type ClaimedDelivery struct {
	Outbox LeaseOutboxRecord
	Guard  DeliveryGuardRecord
	Slot   *LeaseSlotRecord
}

// BeginPolicyChangeRequest specifies one atomic policy save/disable/switch transition.
type BeginPolicyChangeRequest struct {
	InstallationID        string
	ConnectionID          string
	ConnectionEpoch       uint64
	ServerID              string
	BootID                string
	WriterID              string
	ExpectedControlRev    *uint64
	ExpectedConfigRev     *uint64
	UpsertConfig          *QuotaConfigRecord
	DisableKeys           []QuotaConfigDisableKey
	CandidateFenceSources []string
	FenceTargetKind       string
	FenceTargetID         string
	RevokeAll             bool
	OpIDPrefix            string
	FenceOpIDs            []string
	FenceThroughOverride  *uint64
	Reason                string
	ActorSession          string
	AuditCategory         string
	AuditAction           string
	AuditDetailJSON       string
	NowMS                 int64
}

// BeginPolicyChangeResult reports the committed outcome of BeginPolicyChange.
type BeginPolicyChangeResult struct {
	ControlRev          uint64
	Control             ControlEpoch
	DisabledConfigs     []QuotaConfigRecord
	FencedSources       []string
	SkippedSharedScopes []string
	CancelledOutbox     int64
	InvalidatedClaims   int64
	FenceOps            []FenceOpRecord
	AuditEventID        string
}

// CompleteFenceRequest carries a remote fence execution outcome to be applied
// conditionally without ever overwriting the whole control epoch row.
type CompleteFenceRequest struct {
	OpID             string
	InstallationID   string
	ConnectionID     string
	ConnectionEpoch  uint64
	ServerID         string
	BootID           string
	ControlRev       uint64
	FencedEpoch      uint64
	State            string
	LastCode         string
	MarkSlotsRevoked bool
	NowMS            int64
}

// CompleteFenceResult reports the outcome of CompleteFence.
type CompleteFenceResult struct {
	Op                 FenceOpRecord
	ControlRevCurrent  uint64
	ControlRevAdvanced bool
	FencedEpoch        uint64
	RevokedSlots       int64
	Updated            bool
}

// CommitEvidenceAndEnqueueRequest atomically updates ext_cpa_evidence_heads and,
// when EnqueueOp is non-empty, advances the slot revision and creates the outbox
// row and ext_cpa_delivery_guards row inside a single IMMEDIATE transaction.
type CommitEvidenceAndEnqueueRequest struct {
	ExpectedControlRev *uint64
	ExpectedConfigRev  *uint64
	Head               EvidenceHeadRecord
	AdvanceConsumed    bool
	EvidenceLog        *PolicyEvidenceRecord
	Slot               *LeaseSlotRecord
	EnqueueOp          string
	PayloadFn          func(revision uint64) (string, error)
	Guard              *DeliveryGuardRecord
	NowMS              int64
}

// CommitEvidenceAndEnqueueResult returns the persisted records after atomic commit.
type CommitEvidenceAndEnqueueResult struct {
	Head   EvidenceHeadRecord
	Slot   *LeaseSlotRecord
	Outbox *LeaseOutboxRecord
	Guard  *DeliveryGuardRecord
}

// ClaimDeliveryRequest configures an atomic batch claim of eligible delivery guards.
type ClaimDeliveryRequest struct {
	ServerID     string
	BootID       string
	ClaimToken   string
	ClaimUntilMS int64
	NowMS        int64
	Limit        int
	SlotIDFilter string
}

// AckDeliveryRequest records the result of a claimed delivery attempt.
// It fails with ErrStaleClaimToken unless the guard is currently held by ClaimToken.
type AckDeliveryRequest struct {
	Outbox        LeaseOutboxRecord
	ClaimToken    string
	OutboxStatus  string
	GuardState    string
	LastCode      string
	LastError     string
	Attempts      int
	NextRetryAtMS int64
	AckedAtMS     int64
	SyncUpdate    *LeaseSlotSyncUpdate
	NowMS         int64
}

// AckDeliveryResult reports which dependent records were updated by AckDelivery.
type AckDeliveryResult struct {
	GuardUpdated bool
	SlotUpdated  bool
}

func (r *Repository) guardWave3Read(ctx context.Context) error {
	if err := r.guardRead(ctx); err != nil {
		return err
	}
	ready, err := r.Wave3SchemaReady(ctx)
	if err != nil {
		return err
	}
	if !ready {
		return ErrWave3SchemaNotReady
	}
	return nil
}

func (r *Repository) guardWave3Write(ctx context.Context) error {
	if err := r.guardWrite(ctx); err != nil {
		return err
	}
	ready, err := r.Wave3SchemaReady(ctx)
	if err != nil {
		return err
	}
	if !ready {
		return ErrWave3SchemaNotReady
	}
	return nil
}

// BeginPolicyChange atomically validates expected versions, increments control_rev
// exactly once, disables/upserts config rows, verifies multi-scope_key shared slot
// ownership before fencing, cancels matching pending PUTs, invalidates held claim
// tokens, inserts ext_cpa_fence_ops rows, and records an audit event inside one
// IMMEDIATE transaction with zero network calls.
func (r *Repository) BeginPolicyChange(ctx context.Context, req BeginPolicyChangeRequest) (BeginPolicyChangeResult, error) {
	if err := r.guardWave3Write(ctx); err != nil {
		return BeginPolicyChangeResult{}, err
	}
	instID := defaultString(req.InstallationID, "default")
	connID := defaultString(req.ConnectionID, "default")
	serverID := strings.TrimSpace(req.ServerID)
	bootID := strings.TrimSpace(req.BootID)
	writerID := defaultString(req.WriterID, "cpamp-manager")
	targetKind := strings.TrimSpace(req.FenceTargetKind)
	targetID := strings.TrimSpace(req.FenceTargetID)
	if req.UpsertConfig != nil {
		if serverID == "" {
			serverID = strings.TrimSpace(req.UpsertConfig.ServerID)
		}
		if targetKind == "" {
			targetKind = strings.TrimSpace(req.UpsertConfig.TargetKind)
		}
		if targetID == "" {
			targetID = strings.TrimSpace(req.UpsertConfig.TargetID)
		}
	}
	if serverID == "" {
		return BeginPolicyChangeResult{}, errors.New("extquota: BeginPolicyChange requires server_id")
	}
	nowMS := req.NowMS
	if nowMS == 0 {
		nowMS = nowMillis()
	}

	var out BeginPolicyChangeResult
	err := r.withImmediateTx(ctx, func(txCtx context.Context, conn *sql.Conn) error {
		// 1. Re-read control epoch row and verify expected control_rev.
		var cur ControlEpoch
		var curConnEpoch, curPolicyRev, curWriterEpoch, curFencedEpoch int64
		scanErr := conn.QueryRowContext(txCtx,
			`SELECT installation_id, connection_id, server_id, boot_id, connection_epoch, policy_rev,
			        writer_epoch, writer_expires_at_ms, fenced_epoch, reconcile_status, updated_at_ms
			 FROM ext_cpa_control_epochs
			 WHERE installation_id = ? AND connection_id = ?`,
			instID, connID,
		).Scan(
			&cur.InstallationID, &cur.ConnectionID, &cur.ServerID, &cur.BootID,
			&curConnEpoch, &curPolicyRev, &curWriterEpoch, &cur.WriterExpiresAtMS,
			&curFencedEpoch, &cur.ReconcileStatus, &cur.UpdatedAtMS,
		)
		rowExists := true
		if errors.Is(scanErr, sql.ErrNoRows) {
			rowExists = false
			cur = ControlEpoch{
				InstallationID:  instID,
				ConnectionID:    connID,
				ServerID:        serverID,
				BootID:          bootID,
				ConnectionEpoch: req.ConnectionEpoch,
				PolicyRev:       0,
				ReconcileStatus: ReconcileStatusIdle,
				UpdatedAtMS:     nowMS,
			}
		} else if scanErr != nil {
			return scanErr
		} else {
			cur.ConnectionEpoch = uint64(max(0, curConnEpoch))
			cur.PolicyRev = uint64(max(0, curPolicyRev))
			cur.WriterEpoch = uint64(max(0, curWriterEpoch))
			cur.FencedEpoch = uint64(max(0, curFencedEpoch))
		}

		if req.ExpectedControlRev != nil && cur.PolicyRev != *req.ExpectedControlRev {
			return fmt.Errorf("%w: have=%d want=%d", ErrControlRevConflict, cur.PolicyRev, *req.ExpectedControlRev)
		}

		// 2. Increment control_rev ONCE.
		nextControlRev := cur.PolicyRev + 1
		effectiveBootID := bootID
		if effectiveBootID == "" {
			effectiveBootID = cur.BootID
		}
		effectiveConnEpoch := req.ConnectionEpoch
		if effectiveConnEpoch == 0 && cur.ConnectionEpoch > 0 {
			effectiveConnEpoch = cur.ConnectionEpoch
		}

		if !rowExists {
			if _, execErr := conn.ExecContext(txCtx,
				`INSERT INTO ext_cpa_control_epochs
				 (installation_id, connection_id, server_id, boot_id, connection_epoch, policy_rev,
				  writer_epoch, writer_expires_at_ms, fenced_epoch, reconcile_status, updated_at_ms)
				 VALUES (?, ?, ?, ?, ?, ?, 0, 0, 0, ?, ?)`,
				instID, connID, serverID, effectiveBootID, int64(effectiveConnEpoch),
				int64(nextControlRev), ReconcileStatusIdle, nowMS,
			); execErr != nil {
				return execErr
			}
		} else {
			res, execErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_control_epochs
				 SET policy_rev = ?,
				     server_id = CASE WHEN server_id = '' THEN ? ELSE server_id END,
				     boot_id = CASE WHEN boot_id = '' THEN ? ELSE boot_id END,
				     updated_at_ms = ?
				 WHERE installation_id = ? AND connection_id = ? AND policy_rev = ?`,
				int64(nextControlRev), serverID, effectiveBootID, nowMS,
				instID, connID, int64(cur.PolicyRev),
			)
			if execErr != nil {
				return execErr
			}
			if affected, aErr := res.RowsAffected(); aErr != nil {
				return aErr
			} else if affected != 1 {
				return ErrControlRevConflict
			}
		}
		cur.PolicyRev = nextControlRev
		cur.ServerID = defaultString(cur.ServerID, serverID)
		cur.BootID = defaultString(cur.BootID, effectiveBootID)
		cur.UpdatedAtMS = nowMS

		// 3. Re-read existing config row if ExpectedConfigRev is requested.
		var upsertScope string
		var upsertSource string
		if req.UpsertConfig != nil {
			upsertSource = strings.ToLower(strings.TrimSpace(req.UpsertConfig.Source))
			upsertScope = defaultString(req.UpsertConfig.ScopeKey, DefaultScopeKey)
			if req.ExpectedConfigRev != nil {
				var existingCfgRev int64
				cfgErr := conn.QueryRowContext(txCtx,
					`SELECT policy_rev FROM ext_cpa_provider_quota_configs
					 WHERE server_id = ? AND target_kind = ? AND target_id = ? AND source = ? AND scope_key = ?`,
					serverID, req.UpsertConfig.TargetKind, req.UpsertConfig.TargetID, upsertSource, upsertScope,
				).Scan(&existingCfgRev)
				if errors.Is(cfgErr, sql.ErrNoRows) {
					if *req.ExpectedConfigRev != 0 {
						return fmt.Errorf("%w: row absent want=%d", ErrConfigRevConflict, *req.ExpectedConfigRev)
					}
				} else if cfgErr != nil {
					return cfgErr
				} else if uint64(max(0, existingCfgRev)) != *req.ExpectedConfigRev {
					return fmt.Errorf("%w: have=%d want=%d", ErrConfigRevConflict, uint64(max(0, existingCfgRev)), *req.ExpectedConfigRev)
				}
			}
		}

		// 4. Disable specified old config rows atomically.
		seenDisable := make(map[string]bool, len(req.DisableKeys))
		for _, dk := range req.DisableKeys {
			dkKind := strings.TrimSpace(dk.TargetKind)
			dkID := strings.TrimSpace(dk.TargetID)
			dkSource := strings.ToLower(strings.TrimSpace(dk.Source))
			dkScope := defaultString(dk.ScopeKey, DefaultScopeKey)
			if dkKind == "" || dkID == "" || dkSource == "" {
				continue
			}
			if req.UpsertConfig != nil &&
				dkKind == req.UpsertConfig.TargetKind &&
				dkID == req.UpsertConfig.TargetID &&
				dkSource == upsertSource &&
				dkScope == upsertScope {
				continue
			}
			keyStr := dkKind + "|" + dkID + "|" + dkSource + "|" + dkScope
			if seenDisable[keyStr] {
				continue
			}
			seenDisable[keyStr] = true

			var existing QuotaConfigRecord
			var enabledInt int
			var oldPolicyRev int64
			dErr := conn.QueryRowContext(txCtx,
				`SELECT server_id, target_kind, target_id, source, scope_key, enabled, poll_interval_sec,
				        auto_action, threshold_json, secret_ref_id, custom_endpoint, extra_config_json, policy_rev, updated_at_ms
				 FROM ext_cpa_provider_quota_configs
				 WHERE server_id = ? AND target_kind = ? AND target_id = ? AND source = ? AND scope_key = ?`,
				serverID, dkKind, dkID, dkSource, dkScope,
			).Scan(
				&existing.ServerID, &existing.TargetKind, &existing.TargetID, &existing.Source, &existing.ScopeKey,
				&enabledInt, &existing.PollIntervalSec, &existing.AutoAction, &existing.ThresholdJSON,
				&existing.SecretRefID, &existing.CustomEndpoint, &existing.ExtraConfigJSON, &oldPolicyRev, &existing.UpdatedAtMS,
			)
			if errors.Is(dErr, sql.ErrNoRows) {
				continue
			}
			if dErr != nil {
				return dErr
			}
			if _, execErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_provider_quota_configs
				 SET enabled = 0, auto_action = 'none', policy_rev = ?, updated_at_ms = ?
				 WHERE server_id = ? AND target_kind = ? AND target_id = ? AND source = ? AND scope_key = ?`,
				int64(nextControlRev), nowMS, serverID, dkKind, dkID, dkSource, dkScope,
			); execErr != nil {
				return execErr
			}
			existing.Enabled = false
			existing.AutoAction = "none"
			existing.PolicyRev = nextControlRev
			existing.UpdatedAtMS = nowMS
			out.DisabledConfigs = append(out.DisabledConfigs, existing)
		}

		// 5. Upsert new config row if requested, stamped with nextControlRev.
		if req.UpsertConfig != nil {
			rec := *req.UpsertConfig
			rec.ServerID = serverID
			rec.Source = upsertSource
			rec.ScopeKey = upsertScope
			rec.AutoAction = defaultString(rec.AutoAction, "none")
			rec.ThresholdJSON = defaultString(rec.ThresholdJSON, "{}")
			rec.ExtraConfigJSON = defaultString(rec.ExtraConfigJSON, "{}")
			if rec.PollIntervalSec <= 0 {
				rec.PollIntervalSec = 300
			}
			rec.PolicyRev = nextControlRev
			rec.UpdatedAtMS = nowMS
			if _, execErr := conn.ExecContext(txCtx,
				`INSERT INTO ext_cpa_provider_quota_configs
				 (server_id, target_kind, target_id, source, scope_key, enabled, poll_interval_sec,
				  auto_action, threshold_json, secret_ref_id, custom_endpoint, extra_config_json, policy_rev, updated_at_ms)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT(server_id, target_kind, target_id, source, scope_key) DO UPDATE SET
				   enabled = excluded.enabled,
				   poll_interval_sec = excluded.poll_interval_sec,
				   auto_action = excluded.auto_action,
				   threshold_json = excluded.threshold_json,
				   secret_ref_id = excluded.secret_ref_id,
				   custom_endpoint = excluded.custom_endpoint,
				   extra_config_json = excluded.extra_config_json,
				   policy_rev = excluded.policy_rev,
				   updated_at_ms = excluded.updated_at_ms`,
				rec.ServerID, rec.TargetKind, rec.TargetID, rec.Source, rec.ScopeKey,
				boolToInt(rec.Enabled), rec.PollIntervalSec, rec.AutoAction,
				rec.ThresholdJSON, rec.SecretRefID, rec.CustomEndpoint, rec.ExtraConfigJSON,
				int64(rec.PolicyRev), rec.UpdatedAtMS,
			); execErr != nil {
				return execErr
			}
			// Release prior confirmed scoped fence ops when the same source/target is explicitly re-enabled.
			if rec.Enabled && rec.AutoAction != "none" && upsertSource != "disabled" {
				if _, relErr := conn.ExecContext(txCtx,
					`UPDATE ext_cpa_fence_ops
					 SET state = ?, last_code = 're_enabled', updated_at_ms = ?
					 WHERE server_id = ? AND source = ? AND target_kind = ? AND target_id = ?
					   AND revoke_all = 0 AND state = ?`,
					FenceOpStateReleased, nowMS,
					rec.ServerID, rec.Source, rec.TargetKind, rec.TargetID,
					FenceOpStateConfirmed,
				); relErr != nil {
					return relErr
				}
			}
		}

		// 6. Verify multi-scope_key shared slot ownership against live DB state inside the tx.
		remainingAutoBySource := make(map[string]int)
		if targetKind != "" && targetID != "" {
			rows, qErr := conn.QueryContext(txCtx,
				`SELECT source, COUNT(*) FROM ext_cpa_provider_quota_configs
				 WHERE server_id = ? AND target_kind = ? AND target_id = ?
				   AND enabled = 1 AND auto_action <> 'none' AND source <> 'disabled'
				 GROUP BY source`,
				serverID, targetKind, targetID,
			)
			if qErr != nil {
				return qErr
			}
			for rows.Next() {
				var src string
				var cnt int
				if sErr := rows.Scan(&src, &cnt); sErr != nil {
					_ = rows.Close()
					return sErr
				}
				remainingAutoBySource[strings.ToLower(strings.TrimSpace(src))] = cnt
			}
			if rErr := rows.Err(); rErr != nil {
				_ = rows.Close()
				return rErr
			}
			_ = rows.Close()
		}

		seenSrc := make(map[string]bool, len(req.CandidateFenceSources))
		for _, rawSrc := range req.CandidateFenceSources {
			normSrc := strings.ToLower(strings.TrimSpace(rawSrc))
			if normSrc == "" || normSrc == "disabled" || seenSrc[normSrc] {
				continue
			}
			seenSrc[normSrc] = true
			if remainingAutoBySource[normSrc] > 0 {
				// Another active scope_key still owns this source on the target; do not revoke.
				out.SkippedSharedScopes = append(out.SkippedSharedScopes, normSrc)
				continue
			}
			out.FencedSources = append(out.FencedSources, normSrc)
		}

		fenceThrough := cur.WriterEpoch
		if req.FenceThroughOverride != nil {
			fenceThrough = *req.FenceThroughOverride
		}

		// 7. Cancel matching pending PUTs and invalidate held claim tokens atomically.
		cancelAndInvalidate := func(source string, revokeAll bool) error {
			if revokeAll {
				res, err := conn.ExecContext(txCtx,
					`UPDATE ext_cpa_lease_outbox
					 SET status = ?, last_error = 'policy_changed_revoke_all', next_retry_at_ms = 0, updated_at_ms = ?
					 WHERE server_id = ? AND status = ? AND op = ?`,
					OutboxStatusCancelled, nowMS, serverID, OutboxStatusPending, OutboxOpPut,
				)
				if err != nil {
					return err
				}
				if n, aErr := res.RowsAffected(); aErr == nil {
					out.CancelledOutbox += n
				}
				gRes, err := conn.ExecContext(txCtx,
					`UPDATE ext_cpa_delivery_guards
					 SET guard_state = ?, claim_token = NULL, claim_until_ms = NULL, last_code = 'policy_changed_revoke_all'
					 WHERE server_id = ? AND guard_state IN (?, ?) AND policy_kind <> ?
					   AND EXISTS (
					     SELECT 1 FROM ext_cpa_lease_outbox o
					     WHERE o.server_id = ext_cpa_delivery_guards.server_id
					       AND o.boot_id = ext_cpa_delivery_guards.boot_id
					       AND o.slot_id = ext_cpa_delivery_guards.slot_id
					       AND o.writer_epoch = ext_cpa_delivery_guards.writer_epoch
					       AND o.revision = ext_cpa_delivery_guards.revision
					       AND o.op = ?
					   )`,
					GuardStateDone, serverID, GuardStateReady, GuardStateHeld, GuardPolicyKindCleanup, OutboxOpPut,
				)
				if err != nil {
					return err
				}
				if n, aErr := gRes.RowsAffected(); aErr == nil {
					out.InvalidatedClaims += n
				}
				return nil
			}

			var sub strings.Builder
			args := []any{OutboxStatusCancelled, nowMS, serverID, OutboxStatusPending, OutboxOpPut, serverID}
			sub.WriteString(`SELECT slot_id FROM ext_cpa_lease_slots WHERE server_id = ?`)
			if source != "" {
				sub.WriteString(` AND source = ?`)
				args = append(args, source)
			}
			if targetKind != "" {
				sub.WriteString(` AND target_kind = ?`)
				args = append(args, targetKind)
			}
			if targetID != "" {
				sub.WriteString(` AND target_id = ?`)
				args = append(args, targetID)
			}
			res, err := conn.ExecContext(txCtx,
				fmt.Sprintf(
					`UPDATE ext_cpa_lease_outbox
					 SET status = ?, last_error = 'source_disabled_or_replaced', next_retry_at_ms = 0, updated_at_ms = ?
					 WHERE server_id = ? AND status = ? AND op = ? AND slot_id IN (%s)`,
					sub.String(),
				),
				args...,
			)
			if err != nil {
				return err
			}
			if n, aErr := res.RowsAffected(); aErr == nil {
				out.CancelledOutbox += n
			}

			gArgs := []any{GuardStateDone, serverID, GuardStateReady, GuardStateHeld, OutboxOpPut, serverID}
			var gSub strings.Builder
			gSub.WriteString(`SELECT slot_id FROM ext_cpa_lease_slots WHERE server_id = ?`)
			if source != "" {
				gSub.WriteString(` AND source = ?`)
				gArgs = append(gArgs, source)
			}
			if targetKind != "" {
				gSub.WriteString(` AND target_kind = ?`)
				gArgs = append(gArgs, targetKind)
			}
			if targetID != "" {
				gSub.WriteString(` AND target_id = ?`)
				gArgs = append(gArgs, targetID)
			}
			gRes, err := conn.ExecContext(txCtx,
				fmt.Sprintf(
					`UPDATE ext_cpa_delivery_guards
					 SET guard_state = ?, claim_token = NULL, claim_until_ms = NULL, last_code = 'source_disabled_or_replaced'
					 WHERE server_id = ? AND guard_state IN (?, ?)
					   AND EXISTS (
					     SELECT 1 FROM ext_cpa_lease_outbox o
					     WHERE o.server_id = ext_cpa_delivery_guards.server_id
					       AND o.boot_id = ext_cpa_delivery_guards.boot_id
					       AND o.slot_id = ext_cpa_delivery_guards.slot_id
					       AND o.writer_epoch = ext_cpa_delivery_guards.writer_epoch
					       AND o.revision = ext_cpa_delivery_guards.revision
					       AND o.op = ?
					   )
					   AND slot_id IN (%s)`,
					gSub.String(),
				),
				gArgs...,
			)
			if err != nil {
				return err
			}
			if n, aErr := gRes.RowsAffected(); aErr == nil {
				out.InvalidatedClaims += n
			}
			return nil
		}

		// 8. Insert ext_cpa_fence_ops rows.
		opPrefix := defaultString(req.OpIDPrefix, "fence")
		insertOp := func(idx int, source string, revokeAll bool) error {
			opID := ""
			if idx < len(req.FenceOpIDs) && strings.TrimSpace(req.FenceOpIDs[idx]) != "" {
				opID = strings.TrimSpace(req.FenceOpIDs[idx])
			} else {
				tag := source
				if revokeAll {
					tag = "all"
				}
				opID = fmt.Sprintf("%s_%d_%s_%d", opPrefix, nextControlRev, tag, idx)
			}
			opTK := targetKind
			opTID := targetID
			if revokeAll {
				opTK = ""
				opTID = ""
			}
			rec := FenceOpRecord{
				OpID:            opID,
				InstallationID:  instID,
				ConnectionID:    connID,
				ConnectionEpoch: effectiveConnEpoch,
				ServerID:        serverID,
				BootID:          effectiveBootID,
				WriterID:        writerID,
				FenceThrough:    fenceThrough,
				ControlRev:      nextControlRev,
				Source:          source,
				TargetKind:      opTK,
				TargetID:        opTID,
				RevokeAll:       revokeAll,
				State:           FenceOpStatePending,
				UpdatedAtMS:     nowMS,
			}
			if _, execErr := conn.ExecContext(txCtx,
				`INSERT INTO ext_cpa_fence_ops
				 (op_id, installation_id, connection_id, connection_epoch, server_id, boot_id,
				  writer_id, fence_through, control_rev, source, target_kind, target_id,
				  revoke_all, state, updated_at_ms, last_code)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')`,
				rec.OpID, rec.InstallationID, rec.ConnectionID, int64(rec.ConnectionEpoch),
				rec.ServerID, rec.BootID, rec.WriterID, int64(rec.FenceThrough), int64(rec.ControlRev),
				rec.Source, rec.TargetKind, rec.TargetID, boolToInt(rec.RevokeAll),
				rec.State, rec.UpdatedAtMS,
			); execErr != nil {
				return execErr
			}
			out.FenceOps = append(out.FenceOps, rec)
			return nil
		}

		if req.RevokeAll {
			if err := cancelAndInvalidate("", true); err != nil {
				return err
			}
			if err := insertOp(0, "", true); err != nil {
				return err
			}
		} else {
			for i, src := range out.FencedSources {
				if err := cancelAndInvalidate(src, false); err != nil {
					return err
				}
				if err := insertOp(i, src, false); err != nil {
					return err
				}
			}
		}

		// Mark control row pending_reconcile only when at least one fence op was created.
		if len(out.FenceOps) > 0 {
			if _, execErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_control_epochs SET reconcile_status = ?, updated_at_ms = ?
				 WHERE installation_id = ? AND connection_id = ? AND policy_rev = ?`,
				ReconcileStatusPendingReconcile, nowMS, instID, connID, int64(nextControlRev),
			); execErr != nil {
				return execErr
			}
			cur.ReconcileStatus = ReconcileStatusPendingReconcile
		}

		// 9. Record audit event atomically in the same transaction.
		auditID := fmt.Sprintf("evt_policy_%d_%d", nextControlRev, nowMS)
		auditCat := defaultString(req.AuditCategory, "quota_policy")
		auditAct := defaultString(req.AuditAction, "begin_policy_change")
		auditDetail := defaultString(req.AuditDetailJSON, fmt.Sprintf(
			`{"control_rev":%d,"fenced_count":%d,"skipped_shared_count":%d,"cancelled_outbox":%d}`,
			nextControlRev, len(out.FencedSources), len(out.SkippedSharedScopes), out.CancelledOutbox,
		))
		if _, execErr := conn.ExecContext(txCtx,
			`INSERT INTO ext_cpa_audit_events
			 (event_id, server_id, category, action, actor_session, target_id, detail_json, created_at_ms)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			auditID, serverID, auditCat, auditAct, req.ActorSession, targetID, auditDetail, nowMS,
		); execErr != nil {
			return execErr
		}
		out.ControlRev = nextControlRev
		out.Control = cur
		out.AuditEventID = auditID
		return nil
	})
	return out, err
}

// CompleteFence conditionally records the remote outcome of an ext_cpa_fence_ops
// entry matching (op_id, installation_id, connection_id, server_id, boot_id, control_rev).
// It NEVER overwrites the whole control_epochs row and NEVER regresses policy_rev;
// fenced_epoch only moves monotonically upward via max(fenced_epoch, req.FencedEpoch).
// If control_rev has already advanced past req.ControlRev, the remote fact is recorded
// on the fence op without declaring the current newer policy disabled.
func (r *Repository) CompleteFence(ctx context.Context, req CompleteFenceRequest) (CompleteFenceResult, error) {
	if err := r.guardWave3Write(ctx); err != nil {
		return CompleteFenceResult{}, err
	}
	if strings.TrimSpace(req.OpID) == "" {
		return CompleteFenceResult{}, ErrFenceOpNotFound
	}
	switch req.State {
	case FenceOpStatePending, FenceOpStateUnknown, FenceOpStateConfirmed, FenceOpStateReleased:
	default:
		return CompleteFenceResult{}, fmt.Errorf("extquota: invalid fence op state %q", req.State)
	}
	nowMS := req.NowMS
	if nowMS == 0 {
		nowMS = nowMillis()
	}

	var out CompleteFenceResult
	err := r.withImmediateTx(ctx, func(txCtx context.Context, conn *sql.Conn) error {
		var op FenceOpRecord
		var connEpoch, fenceThrough, controlRev int64
		var revokeAllInt int
		scanErr := conn.QueryRowContext(txCtx,
			`SELECT op_id, installation_id, connection_id, connection_epoch, server_id, boot_id,
			        writer_id, fence_through, control_rev, source, target_kind, target_id,
			        revoke_all, state, updated_at_ms, last_code
			 FROM ext_cpa_fence_ops WHERE op_id = ?`,
			req.OpID,
		).Scan(
			&op.OpID, &op.InstallationID, &op.ConnectionID, &connEpoch,
			&op.ServerID, &op.BootID, &op.WriterID, &fenceThrough, &controlRev,
			&op.Source, &op.TargetKind, &op.TargetID, &revokeAllInt,
			&op.State, &op.UpdatedAtMS, &op.LastCode,
		)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ErrFenceOpNotFound
		}
		if scanErr != nil {
			return scanErr
		}
		op.ConnectionEpoch = uint64(max(0, connEpoch))
		op.FenceThrough = uint64(max(0, fenceThrough))
		op.ControlRev = uint64(max(0, controlRev))
		op.RevokeAll = revokeAllInt != 0

		// Verify exact identity + boot_id + control_rev binding.
		if op.InstallationID != req.InstallationID ||
			op.ConnectionID != req.ConnectionID ||
			op.ServerID != req.ServerID ||
			op.BootID != req.BootID ||
			op.ControlRev != req.ControlRev ||
			(req.ConnectionEpoch != 0 && op.ConnectionEpoch != req.ConnectionEpoch) {
			return ErrFenceOpConflict
		}

		// Read current control epoch row (do NOT overwrite the whole row).
		var curPolicyRev, curFencedEpoch int64
		ctrlErr := conn.QueryRowContext(txCtx,
			`SELECT policy_rev, fenced_epoch FROM ext_cpa_control_epochs
			 WHERE installation_id = ? AND connection_id = ?`,
			req.InstallationID, req.ConnectionID,
		).Scan(&curPolicyRev, &curFencedEpoch)
		if errors.Is(ctrlErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if ctrlErr != nil {
			return ctrlErr
		}
		currentRev := uint64(max(0, curPolicyRev))
		currentFenced := uint64(max(0, curFencedEpoch))
		advanced := currentRev > req.ControlRev

		// Update fence op row conditionally by op_id + boot_id + control_rev + server_id.
		resOp, execErr := conn.ExecContext(txCtx,
			`UPDATE ext_cpa_fence_ops
			 SET state = ?, last_code = ?, updated_at_ms = ?
			 WHERE op_id = ? AND server_id = ? AND boot_id = ? AND control_rev = ?`,
			req.State, req.LastCode, nowMS,
			op.OpID, req.ServerID, req.BootID, int64(req.ControlRev),
		)
		if execErr != nil {
			return execErr
		}
		if affected, aErr := resOp.RowsAffected(); aErr != nil {
			return aErr
		} else if affected == 0 {
			return ErrFenceOpConflict
		}
		op.State = req.State
		op.LastCode = req.LastCode
		op.UpdatedAtMS = nowMS

		newFenced := max(currentFenced, req.FencedEpoch)
		// Only transition reconcile_status when policy_rev has NOT moved forward.
		// Even when policy_rev has moved forward, fenced_epoch still advances monotonically.
		targetReconcileStatus := ""
		switch req.State {
		case FenceOpStateConfirmed:
			targetReconcileStatus = ReconcileStatusFenced
		case FenceOpStatePending, FenceOpStateUnknown:
			targetReconcileStatus = ReconcileStatusPendingReconcile
		}

		if targetReconcileStatus != "" {
			if _, execErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_control_epochs
				 SET fenced_epoch = CASE WHEN fenced_epoch < ? THEN ? ELSE fenced_epoch END,
				     reconcile_status = CASE WHEN policy_rev = ? THEN ? ELSE reconcile_status END,
				     updated_at_ms = CASE WHEN updated_at_ms < ? THEN ? ELSE updated_at_ms END
				 WHERE installation_id = ? AND connection_id = ?`,
				int64(newFenced), int64(newFenced),
				int64(req.ControlRev), targetReconcileStatus,
				nowMS, nowMS,
				req.InstallationID, req.ConnectionID,
			); execErr != nil {
				return execErr
			}
		} else if newFenced > currentFenced {
			if _, execErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_control_epochs
				 SET fenced_epoch = CASE WHEN fenced_epoch < ? THEN ? ELSE fenced_epoch END,
				     updated_at_ms = CASE WHEN updated_at_ms < ? THEN ? ELSE updated_at_ms END
				 WHERE installation_id = ? AND connection_id = ?`,
				int64(newFenced), int64(newFenced),
				nowMS, nowMS,
				req.InstallationID, req.ConnectionID,
			); execErr != nil {
				return execErr
			}
		}

		// Mark matching active slots revoked only when confirmed and NOT superseded by newer control_rev
		// and only for slots whose writer_epoch <= fence upper bound and policy_rev <= req.ControlRev.
		var revoked int64
		if req.MarkSlotsRevoked && req.State == FenceOpStateConfirmed && !advanced {
			maxBound := max(op.FenceThrough, req.FencedEpoch)
			var q strings.Builder
			args := []any{LeaseStateRevoked, nowMS, op.ServerID, LeaseStateActive, int64(req.ControlRev), int64(maxBound)}
			q.WriteString(`UPDATE ext_cpa_lease_slots
				SET desired_state = ?, lease_expires_at_ms = 0, suppressed = 0, suppressed_reason = '', updated_at_ms = ?
				WHERE server_id = ? AND desired_state = ? AND policy_rev <= ? AND writer_epoch <= ?`)
			if !op.RevokeAll {
				if op.Source != "" {
					q.WriteString(` AND source = ?`)
					args = append(args, op.Source)
				}
				if op.TargetKind != "" {
					q.WriteString(` AND target_kind = ?`)
					args = append(args, op.TargetKind)
				}
				if op.TargetID != "" {
					q.WriteString(` AND target_id = ?`)
					args = append(args, op.TargetID)
				}
			}
			resSlot, sErr := conn.ExecContext(txCtx, q.String(), args...)
			if sErr != nil {
				return sErr
			}
			revoked, _ = resSlot.RowsAffected()
		}

		out = CompleteFenceResult{
			Op:                 op,
			ControlRevCurrent:  currentRev,
			ControlRevAdvanced: advanced,
			FencedEpoch:        newFenced,
			RevokedSlots:       revoked,
			Updated:            true,
		}
		return nil
	})
	return out, err
}

// GetFenceOp fetches a single ext_cpa_fence_ops record by op_id.
func (r *Repository) GetFenceOp(ctx context.Context, opID string) (FenceOpRecord, error) {
	if err := r.guardWave3Read(ctx); err != nil {
		return FenceOpRecord{}, err
	}
	var op FenceOpRecord
	var connEpoch, fenceThrough, controlRev int64
	var revokeAllInt int
	err := r.db.QueryRowContext(ctx,
		`SELECT op_id, installation_id, connection_id, connection_epoch, server_id, boot_id,
		        writer_id, fence_through, control_rev, source, target_kind, target_id,
		        revoke_all, state, updated_at_ms, last_code
		 FROM ext_cpa_fence_ops WHERE op_id = ?`,
		opID,
	).Scan(
		&op.OpID, &op.InstallationID, &op.ConnectionID, &connEpoch,
		&op.ServerID, &op.BootID, &op.WriterID, &fenceThrough, &controlRev,
		&op.Source, &op.TargetKind, &op.TargetID, &revokeAllInt,
		&op.State, &op.UpdatedAtMS, &op.LastCode,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return FenceOpRecord{}, ErrFenceOpNotFound
	}
	if err != nil {
		return FenceOpRecord{}, err
	}
	op.ConnectionEpoch = uint64(max(0, connEpoch))
	op.FenceThrough = uint64(max(0, fenceThrough))
	op.ControlRev = uint64(max(0, controlRev))
	op.RevokeAll = revokeAllInt != 0
	return op, nil
}

// ListFenceOps lists ext_cpa_fence_ops filtered by optional server_id, boot_id, and states.
func (r *Repository) ListFenceOps(ctx context.Context, serverID, bootID string, states []string) ([]FenceOpRecord, error) {
	if err := r.guardWave3Read(ctx); err != nil {
		return nil, err
	}
	var (
		q    strings.Builder
		args []any
	)
	q.WriteString(`SELECT op_id, installation_id, connection_id, connection_epoch, server_id, boot_id,
		writer_id, fence_through, control_rev, source, target_kind, target_id,
		revoke_all, state, updated_at_ms, last_code
		FROM ext_cpa_fence_ops WHERE 1=1`)
	if trimmed := strings.TrimSpace(serverID); trimmed != "" {
		q.WriteString(` AND server_id = ?`)
		args = append(args, trimmed)
	}
	if trimmed := strings.TrimSpace(bootID); trimmed != "" {
		q.WriteString(` AND boot_id = ?`)
		args = append(args, trimmed)
	}
	if len(states) > 0 {
		marks := make([]string, len(states))
		for i, st := range states {
			marks[i] = "?"
			args = append(args, st)
		}
		q.WriteString(` AND state IN (` + strings.Join(marks, ",") + `)`)
	}
	q.WriteString(` ORDER BY control_rev ASC, updated_at_ms ASC, op_id ASC`)

	rows, err := r.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []FenceOpRecord
	for rows.Next() {
		var op FenceOpRecord
		var connEpoch, fenceThrough, controlRev int64
		var revokeAllInt int
		if sErr := rows.Scan(
			&op.OpID, &op.InstallationID, &op.ConnectionID, &connEpoch,
			&op.ServerID, &op.BootID, &op.WriterID, &fenceThrough, &controlRev,
			&op.Source, &op.TargetKind, &op.TargetID, &revokeAllInt,
			&op.State, &op.UpdatedAtMS, &op.LastCode,
		); sErr != nil {
			return nil, sErr
		}
		op.ConnectionEpoch = uint64(max(0, connEpoch))
		op.FenceThrough = uint64(max(0, fenceThrough))
		op.ControlRev = uint64(max(0, controlRev))
		op.RevokeAll = revokeAllInt != 0
		out = append(out, op)
	}
	return out, rows.Err()
}

// CountPendingFenceOps returns the number of pending or unknown fence operations.
func (r *Repository) CountPendingFenceOps(ctx context.Context, serverID string) (int, error) {
	if err := r.guardWave3Read(ctx); err != nil {
		return 0, err
	}
	var count int
	if trimmed := strings.TrimSpace(serverID); trimmed != "" {
		if err := r.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM ext_cpa_fence_ops WHERE server_id = ? AND state IN (?, ?)`,
			trimmed, FenceOpStatePending, FenceOpStateUnknown,
		).Scan(&count); err != nil {
			return 0, err
		}
		return count, nil
	}
	if err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ext_cpa_fence_ops WHERE state IN (?, ?)`,
		FenceOpStatePending, FenceOpStateUnknown,
	).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// GetEvidenceHead reads one ext_cpa_evidence_heads record by its full primary key.
func (r *Repository) GetEvidenceHead(ctx context.Context, key EvidenceHeadKey) (EvidenceHeadRecord, error) {
	if err := r.guardWave3Read(ctx); err != nil {
		return EvidenceHeadRecord{}, err
	}
	key.ScopeKey = defaultString(key.ScopeKey, DefaultScopeKey)
	key.ConstraintID = defaultString(key.ConstraintID, DefaultConstraint)
	key.ModelScope = normalizeWindowModelScope(key.ModelScope)

	var rec EvidenceHeadRecord
	var connEpoch, cfgRev int64
	err := r.db.QueryRowContext(ctx,
		`SELECT installation_id, connection_id, connection_epoch, server_id, boot_id, source,
		        target_kind, target_id, binding_rev, scope_key, constraint_id, model_scope,
		        slot_id, config_rev, observed_ms, consumed_ms, last_sample_id, consumed_sample_id,
		        streak, reset_at_ms
		 FROM ext_cpa_evidence_heads
		 WHERE installation_id = ? AND connection_id = ? AND connection_epoch = ?
		   AND server_id = ? AND boot_id = ? AND source = ?
		   AND target_kind = ? AND target_id = ? AND binding_rev = ?
		   AND scope_key = ? AND constraint_id = ? AND model_scope = ? AND slot_id = ?`,
		key.InstallationID, key.ConnectionID, int64(key.ConnectionEpoch),
		key.ServerID, key.BootID, key.Source,
		key.TargetKind, key.TargetID, key.BindingRev,
		key.ScopeKey, key.ConstraintID, key.ModelScope, key.SlotID,
	).Scan(
		&rec.InstallationID, &rec.ConnectionID, &connEpoch,
		&rec.ServerID, &rec.BootID, &rec.Source,
		&rec.TargetKind, &rec.TargetID, &rec.BindingRev,
		&rec.ScopeKey, &rec.ConstraintID, &rec.ModelScope,
		&rec.SlotID, &cfgRev, &rec.ObservedMS, &rec.ConsumedMS,
		&rec.LastSampleID, &rec.ConsumedSampleID,
		&rec.Streak, &rec.ResetAtMS,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return EvidenceHeadRecord{}, ErrNotFound
	}
	if err != nil {
		return EvidenceHeadRecord{}, err
	}
	rec.ConnectionEpoch = uint64(max(0, connEpoch))
	rec.ConfigRev = uint64(max(0, cfgRev))
	return rec, nil
}

// ListEvidenceHeads lists ext_cpa_evidence_heads matching (server_id, optional boot_id, optional slot_id).
func (r *Repository) ListEvidenceHeads(ctx context.Context, serverID, bootID, slotID string) ([]EvidenceHeadRecord, error) {
	if err := r.guardWave3Read(ctx); err != nil {
		return nil, err
	}
	var (
		q    strings.Builder
		args []any
	)
	q.WriteString(`SELECT installation_id, connection_id, connection_epoch, server_id, boot_id, source,
		target_kind, target_id, binding_rev, scope_key, constraint_id, model_scope,
		slot_id, config_rev, observed_ms, consumed_ms, last_sample_id, consumed_sample_id,
		streak, reset_at_ms
		FROM ext_cpa_evidence_heads WHERE server_id = ?`)
	args = append(args, serverID)
	if trimmed := strings.TrimSpace(bootID); trimmed != "" {
		q.WriteString(` AND boot_id = ?`)
		args = append(args, trimmed)
	}
	if trimmed := strings.TrimSpace(slotID); trimmed != "" {
		q.WriteString(` AND slot_id = ?`)
		args = append(args, trimmed)
	}
	q.WriteString(` ORDER BY observed_ms DESC, slot_id ASC`)

	rows, err := r.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []EvidenceHeadRecord
	for rows.Next() {
		var rec EvidenceHeadRecord
		var connEpoch, cfgRev int64
		if sErr := rows.Scan(
			&rec.InstallationID, &rec.ConnectionID, &connEpoch,
			&rec.ServerID, &rec.BootID, &rec.Source,
			&rec.TargetKind, &rec.TargetID, &rec.BindingRev,
			&rec.ScopeKey, &rec.ConstraintID, &rec.ModelScope,
			&rec.SlotID, &cfgRev, &rec.ObservedMS, &rec.ConsumedMS,
			&rec.LastSampleID, &rec.ConsumedSampleID,
			&rec.Streak, &rec.ResetAtMS,
		); sErr != nil {
			return nil, sErr
		}
		rec.ConnectionEpoch = uint64(max(0, connEpoch))
		rec.ConfigRev = uint64(max(0, cfgRev))
		out = append(out, rec)
	}
	return out, rows.Err()
}

// CommitEvidenceAndEnqueue atomically updates ext_cpa_evidence_heads (including
// observed_ms/consumed_ms and last_sample_id/consumed_sample_id for timestamp-less
// direct subscription sources), optionally writes policy evidence, and optionally
// advances slot revision + inserts ext_cpa_lease_outbox + ext_cpa_delivery_guards
// inside one IMMEDIATE transaction.
func (r *Repository) CommitEvidenceAndEnqueue(ctx context.Context, req CommitEvidenceAndEnqueueRequest) (CommitEvidenceAndEnqueueResult, error) {
	if err := r.guardWave3Write(ctx); err != nil {
		return CommitEvidenceAndEnqueueResult{}, err
	}
	if req.EnqueueOp != "" && (req.Slot == nil || req.Guard == nil) {
		return CommitEvidenceAndEnqueueResult{}, errors.New("extquota: CommitEvidenceAndEnqueue requires Slot and Guard when EnqueueOp is set")
	}
	nowMS := req.NowMS
	if nowMS == 0 {
		nowMS = nowMillis()
	}

	head := req.Head
	head.ScopeKey = defaultString(head.ScopeKey, DefaultScopeKey)
	head.ConstraintID = defaultString(head.ConstraintID, DefaultConstraint)
	head.ModelScope = normalizeWindowModelScope(head.ModelScope)
	if head.Streak < 0 {
		head.Streak = 0
	}

	var out CommitEvidenceAndEnqueueResult
	err := r.withImmediateTx(ctx, func(txCtx context.Context, conn *sql.Conn) error {
		// Optional optimistic control_rev check.
		if req.ExpectedControlRev != nil {
			var curPolicyRev int64
			cErr := conn.QueryRowContext(txCtx,
				`SELECT policy_rev FROM ext_cpa_control_epochs WHERE installation_id = ? AND connection_id = ?`,
				head.InstallationID, head.ConnectionID,
			).Scan(&curPolicyRev)
			if errors.Is(cErr, sql.ErrNoRows) {
				if *req.ExpectedControlRev != 0 {
					return fmt.Errorf("%w: row absent want=%d", ErrControlRevConflict, *req.ExpectedControlRev)
				}
			} else if cErr != nil {
				return cErr
			} else if uint64(max(0, curPolicyRev)) != *req.ExpectedControlRev {
				return fmt.Errorf("%w: have=%d want=%d", ErrControlRevConflict, uint64(max(0, curPolicyRev)), *req.ExpectedControlRev)
			}
		}

		// Optional optimistic config policy_rev check.
		if req.ExpectedConfigRev != nil {
			var curCfgRev int64
			cfgErr := conn.QueryRowContext(txCtx,
				`SELECT policy_rev FROM ext_cpa_provider_quota_configs
				 WHERE server_id = ? AND target_kind = ? AND target_id = ? AND source = ? AND scope_key = ?`,
				head.ServerID, head.TargetKind, head.TargetID, head.Source, head.ScopeKey,
			).Scan(&curCfgRev)
			if errors.Is(cfgErr, sql.ErrNoRows) {
				if *req.ExpectedConfigRev != 0 {
					return fmt.Errorf("%w: row absent want=%d", ErrConfigRevConflict, *req.ExpectedConfigRev)
				}
			} else if cfgErr != nil {
				return cfgErr
			} else if uint64(max(0, curCfgRev)) != *req.ExpectedConfigRev {
				return fmt.Errorf("%w: have=%d want=%d", ErrConfigRevConflict, uint64(max(0, curCfgRev)), *req.ExpectedConfigRev)
			}
		}

		// Read existing evidence head to guard monotonicity and preserve consumed watermarks.
		var existing EvidenceHeadRecord
		var exCfgRev int64
		hasExisting := true
		exErr := conn.QueryRowContext(txCtx,
			`SELECT config_rev, observed_ms, consumed_ms, last_sample_id, consumed_sample_id, streak, reset_at_ms
			 FROM ext_cpa_evidence_heads
			 WHERE installation_id = ? AND connection_id = ? AND connection_epoch = ?
			   AND server_id = ? AND boot_id = ? AND source = ?
			   AND target_kind = ? AND target_id = ? AND binding_rev = ?
			   AND scope_key = ? AND constraint_id = ? AND model_scope = ? AND slot_id = ?`,
			head.InstallationID, head.ConnectionID, int64(head.ConnectionEpoch),
			head.ServerID, head.BootID, head.Source,
			head.TargetKind, head.TargetID, head.BindingRev,
			head.ScopeKey, head.ConstraintID, head.ModelScope, head.SlotID,
		).Scan(&exCfgRev, &existing.ObservedMS, &existing.ConsumedMS, &existing.LastSampleID, &existing.ConsumedSampleID, &existing.Streak, &existing.ResetAtMS)
		if errors.Is(exErr, sql.ErrNoRows) {
			hasExisting = false
		} else if exErr != nil {
			return exErr
		} else {
			existing.ConfigRev = uint64(max(0, exCfgRev))
		}

		if hasExisting {
			if head.ObservedMS < existing.ObservedMS {
				return fmt.Errorf("%w: observed_ms %d < existing %d", ErrEvidenceRegression, head.ObservedMS, existing.ObservedMS)
			}
			if head.ConsumedMS < existing.ConsumedMS {
				head.ConsumedMS = existing.ConsumedMS
			}
			if head.ConsumedSampleID == "" {
				head.ConsumedSampleID = existing.ConsumedSampleID
			}
			if head.LastSampleID == "" {
				head.LastSampleID = existing.LastSampleID
			}
		}

		if req.AdvanceConsumed {
			if head.ObservedMS > 0 && head.ObservedMS > head.ConsumedMS {
				head.ConsumedMS = head.ObservedMS
			}
			if head.LastSampleID != "" {
				head.ConsumedSampleID = head.LastSampleID
			}
		}
		if head.ConsumedMS < 0 || head.ConsumedMS > head.ObservedMS {
			return fmt.Errorf("%w: invalid consumed_ms=%d observed_ms=%d", ErrEvidenceRegression, head.ConsumedMS, head.ObservedMS)
		}

		if _, execErr := conn.ExecContext(txCtx,
			`INSERT INTO ext_cpa_evidence_heads
			 (installation_id, connection_id, connection_epoch, server_id, boot_id, source,
			  target_kind, target_id, binding_rev, scope_key, constraint_id, model_scope,
			  slot_id, config_rev, observed_ms, consumed_ms, last_sample_id, consumed_sample_id,
			  streak, reset_at_ms)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(installation_id, connection_id, connection_epoch, server_id, boot_id,
			   source, target_kind, target_id, binding_rev, scope_key, constraint_id, model_scope, slot_id)
			 DO UPDATE SET
			   config_rev = excluded.config_rev,
			   observed_ms = excluded.observed_ms,
			   consumed_ms = excluded.consumed_ms,
			   last_sample_id = excluded.last_sample_id,
			   consumed_sample_id = excluded.consumed_sample_id,
			   streak = excluded.streak,
			   reset_at_ms = excluded.reset_at_ms`,
			head.InstallationID, head.ConnectionID, int64(head.ConnectionEpoch),
			head.ServerID, head.BootID, head.Source,
			head.TargetKind, head.TargetID, head.BindingRev,
			head.ScopeKey, head.ConstraintID, head.ModelScope,
			head.SlotID, int64(head.ConfigRev), head.ObservedMS, head.ConsumedMS,
			head.LastSampleID, head.ConsumedSampleID,
			head.Streak, head.ResetAtMS,
		); execErr != nil {
			return execErr
		}
		out.Head = head

		if req.EvidenceLog != nil {
			ev := *req.EvidenceLog
			ev.ModelScope = normalizeWindowModelScope(ev.ModelScope)
			ev.ConstraintID = defaultString(ev.ConstraintID, DefaultConstraint)
			ev.DetailJSON = defaultString(ev.DetailJSON, "{}")
			if ev.ObservedAtMS == 0 {
				ev.ObservedAtMS = nowMS
			}
			if _, execErr := conn.ExecContext(txCtx,
				`INSERT INTO ext_cpa_policy_evidence
				 (evidence_id, server_id, target_kind, target_id, binding_rev, source, model_scope,
				  constraint_id, verdict, sample_count, detail_json, observed_at_ms)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT(evidence_id) DO NOTHING`,
				ev.EvidenceID, ev.ServerID, ev.TargetKind, ev.TargetID, ev.BindingRev,
				ev.Source, ev.ModelScope, ev.ConstraintID, ev.Verdict, ev.SampleCount,
				ev.DetailJSON, ev.ObservedAtMS,
			); execErr != nil {
				return execErr
			}
		}

		if req.EnqueueOp != "" {
			slotIn := *req.Slot
			slotIn.ModelScope = normalizeWindowModelScope(slotIn.ModelScope)
			slotIn.ConstraintID = defaultString(slotIn.ConstraintID, DefaultConstraint)
			slotIn.UpdatedAtMS = nowMS

			slotOut, boxOut, enqErr := r.advanceLeaseSlotAndEnqueueOutboxInTx(txCtx, conn, slotIn, req.EnqueueOp, req.PayloadFn, nowMS)
			if enqErr != nil {
				return enqErr
			}

			// Mark superseded older pending delivery guards on the same slot as done and clear any claim.
			if _, execErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_delivery_guards
				 SET guard_state = ?, claim_token = NULL, claim_until_ms = NULL, last_code = 'superseded_by_newer_revision'
				 WHERE server_id = ? AND slot_id = ? AND guard_state IN (?, ?) AND revision < ?`,
				GuardStateDone, slotOut.ServerID, slotOut.SlotID, GuardStateReady, GuardStateHeld, int64(boxOut.Revision),
			); execErr != nil {
				return execErr
			}

			g := *req.Guard
			g.ServerID = boxOut.ServerID
			g.BootID = boxOut.BootID
			g.SlotID = boxOut.SlotID
			g.WriterEpoch = boxOut.WriterEpoch
			g.Revision = boxOut.Revision
			g.ScopeKey = defaultString(g.ScopeKey, head.ScopeKey)
			g.PolicyKind = defaultString(g.PolicyKind, GuardPolicyKindQuota)
			g.GuardState = GuardStateReady
			g.ClaimToken = ""
			g.ClaimUntilMS = 0

			var expectedSlotRev any
			if g.ExpectedSlotRev != nil {
				expectedSlotRev = int64(*g.ExpectedSlotRev)
			}
			if _, execErr := conn.ExecContext(txCtx,
				`INSERT INTO ext_cpa_delivery_guards
				 (server_id, boot_id, slot_id, writer_epoch, revision,
				  installation_id, connection_id, connection_epoch, control_rev,
				  policy_kind, policy_rev, scope_key, expected_slot_rev,
				  input_kind, input_id, input_binding_rev,
				  guard_state, claim_token, claim_until_ms, last_code)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, ?)`,
				g.ServerID, g.BootID, g.SlotID, int64(g.WriterEpoch), int64(g.Revision),
				g.InstallationID, g.ConnectionID, int64(g.ConnectionEpoch), int64(g.ControlRev),
				g.PolicyKind, int64(g.PolicyRev), g.ScopeKey, expectedSlotRev,
				g.InputKind, g.InputID, g.InputBindingRev,
				g.GuardState, g.LastCode,
			); execErr != nil {
				return execErr
			}
			out.Slot = &slotOut
			out.Outbox = &boxOut
			out.Guard = &g
		}
		return nil
	})
	return out, err
}

// InsertDeliveryGuard inserts a ready ext_cpa_delivery_guards row matching an existing outbox key.
func (r *Repository) InsertDeliveryGuard(ctx context.Context, g DeliveryGuardRecord) error {
	if err := r.guardWave3Write(ctx); err != nil {
		return err
	}
	g.ScopeKey = defaultString(g.ScopeKey, DefaultScopeKey)
	g.PolicyKind = defaultString(g.PolicyKind, GuardPolicyKindQuota)
	g.GuardState = defaultString(g.GuardState, GuardStateReady)
	var expectedSlotRev any
	if g.ExpectedSlotRev != nil {
		expectedSlotRev = int64(*g.ExpectedSlotRev)
	}
	var claimToken any
	var claimUntil any
	if g.GuardState == GuardStateHeld {
		if strings.TrimSpace(g.ClaimToken) == "" || g.ClaimUntilMS <= 0 {
			return errors.New("extquota: held delivery guard requires claim_token and claim_until_ms")
		}
		claimToken = g.ClaimToken
		claimUntil = g.ClaimUntilMS
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO ext_cpa_delivery_guards
		 (server_id, boot_id, slot_id, writer_epoch, revision,
		  installation_id, connection_id, connection_epoch, control_rev,
		  policy_kind, policy_rev, scope_key, expected_slot_rev,
		  input_kind, input_id, input_binding_rev,
		  guard_state, claim_token, claim_until_ms, last_code)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.ServerID, g.BootID, g.SlotID, int64(g.WriterEpoch), int64(g.Revision),
		g.InstallationID, g.ConnectionID, int64(g.ConnectionEpoch), int64(g.ControlRev),
		g.PolicyKind, int64(g.PolicyRev), g.ScopeKey, expectedSlotRev,
		g.InputKind, g.InputID, g.InputBindingRev,
		g.GuardState, claimToken, claimUntil, g.LastCode,
	)
	return err
}

// GetDeliveryGuard fetches a single ext_cpa_delivery_guards record by its 5-column primary key.
func (r *Repository) GetDeliveryGuard(
	ctx context.Context,
	serverID, bootID, slotID string,
	writerEpoch, revision uint64,
) (DeliveryGuardRecord, error) {
	if err := r.guardWave3Read(ctx); err != nil {
		return DeliveryGuardRecord{}, err
	}
	var (
		g               DeliveryGuardRecord
		ep, rev         int64
		connEpoch       int64
		controlRev      int64
		policyRev       int64
		expectedSlotRev sql.NullInt64
		claimToken      sql.NullString
		claimUntilMS    sql.NullInt64
	)
	err := r.db.QueryRowContext(ctx,
		`SELECT server_id, boot_id, slot_id, writer_epoch, revision,
		        installation_id, connection_id, connection_epoch, control_rev,
		        policy_kind, policy_rev, scope_key, expected_slot_rev,
		        input_kind, input_id, input_binding_rev,
		        guard_state, claim_token, claim_until_ms, last_code
		 FROM ext_cpa_delivery_guards
		 WHERE server_id = ? AND boot_id = ? AND slot_id = ? AND writer_epoch = ? AND revision = ?`,
		serverID, bootID, slotID, int64(writerEpoch), int64(revision),
	).Scan(
		&g.ServerID, &g.BootID, &g.SlotID, &ep, &rev,
		&g.InstallationID, &g.ConnectionID, &connEpoch, &controlRev,
		&g.PolicyKind, &policyRev, &g.ScopeKey, &expectedSlotRev,
		&g.InputKind, &g.InputID, &g.InputBindingRev,
		&g.GuardState, &claimToken, &claimUntilMS, &g.LastCode,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return DeliveryGuardRecord{}, ErrNotFound
	}
	if err != nil {
		return DeliveryGuardRecord{}, err
	}
	g.WriterEpoch = uint64(max(0, ep))
	g.Revision = uint64(max(0, rev))
	g.ConnectionEpoch = uint64(max(0, connEpoch))
	g.ControlRev = uint64(max(0, controlRev))
	g.PolicyRev = uint64(max(0, policyRev))
	if expectedSlotRev.Valid {
		v := uint64(max(0, expectedSlotRev.Int64))
		g.ExpectedSlotRev = &v
	}
	if claimToken.Valid {
		g.ClaimToken = claimToken.String
	}
	if claimUntilMS.Valid {
		g.ClaimUntilMS = claimUntilMS.Int64
	}
	return g, nil
}

// ClaimDeliveries atomically selects eligible pending outbox rows joined with
// ext_cpa_delivery_guards BEFORE applying LIMIT (capped at 64), enforces per-slot
// serial ordering by (writer_epoch, revision), skips blocked/done guards so
// head-of-line blocked entries never starve valid entries, and marks claimed
// guards as held with claim_token + claim_until_ms.
func (r *Repository) ClaimDeliveries(ctx context.Context, req ClaimDeliveryRequest) ([]ClaimedDelivery, error) {
	if err := r.guardWave3Write(ctx); err != nil {
		return nil, err
	}
	token := strings.TrimSpace(req.ClaimToken)
	if token == "" {
		return nil, errors.New("extquota: ClaimDeliveries requires non-empty claim_token")
	}
	nowMS := req.NowMS
	if nowMS == 0 {
		nowMS = nowMillis()
	}
	if req.ClaimUntilMS <= nowMS {
		return nil, errors.New("extquota: ClaimDeliveries requires claim_until_ms > now_ms")
	}
	limit := req.Limit
	if limit <= 0 || limit > 64 {
		limit = 64
	}
	bootFilter := strings.TrimSpace(req.BootID)
	slotFilter := strings.TrimSpace(req.SlotIDFilter)

	var claimed []ClaimedDelivery
	err := r.withImmediateTx(ctx, func(txCtx context.Context, conn *sql.Conn) error {
		// Select eligible rows BEFORE LIMIT 64:
		// - Excludes blocked and done guards completely so 64+ blocked rows never starve ready rows.
		// - Reclaims expired held guards (claim_until_ms <= nowMS).
		// - Enforces per-slot serial ordering: a slot may only claim its lowest active revision
		//   and cannot be claimed while any earlier revision on the same slot is currently held.
		rows, qErr := conn.QueryContext(txCtx,
			`SELECT
			   o.server_id, o.boot_id, o.slot_id, o.writer_epoch, o.revision,
			   o.op, o.payload_json, o.status, o.attempts, o.last_error,
			   o.next_retry_at_ms, o.acked_at_ms, o.updated_at_ms,
			   g.installation_id, g.connection_id, g.connection_epoch, g.control_rev,
			   g.policy_kind, g.policy_rev, g.scope_key, g.expected_slot_rev,
			   g.input_kind, g.input_id, g.input_binding_rev,
			   g.guard_state, g.last_code
			 FROM ext_cpa_delivery_guards g
			 JOIN ext_cpa_lease_outbox o
			   ON o.server_id = g.server_id
			  AND o.boot_id = g.boot_id
			  AND o.slot_id = g.slot_id
			  AND o.writer_epoch = g.writer_epoch
			  AND o.revision = g.revision
			 WHERE g.server_id = ?
			   AND (? = '' OR g.boot_id = ?)
			   AND (? = '' OR g.slot_id = ?)
			   AND o.status = ?
			   AND o.next_retry_at_ms <= ?
			   AND (g.guard_state = ? OR (g.guard_state = ? AND g.claim_until_ms <= ?))
			   AND NOT EXISTS (
			     SELECT 1 FROM ext_cpa_delivery_guards earlier_g
			     JOIN ext_cpa_lease_outbox earlier_o
			       ON earlier_o.server_id = earlier_g.server_id
			      AND earlier_o.boot_id = earlier_g.boot_id
			      AND earlier_o.slot_id = earlier_g.slot_id
			      AND earlier_o.writer_epoch = earlier_g.writer_epoch
			      AND earlier_o.revision = earlier_g.revision
			     WHERE earlier_g.server_id = g.server_id
			       AND earlier_g.boot_id = g.boot_id
			       AND earlier_g.slot_id = g.slot_id
			       AND earlier_o.status = ?
			       AND earlier_g.guard_state IN (?, ?)
			       AND (earlier_g.writer_epoch < g.writer_epoch
			         OR (earlier_g.writer_epoch = g.writer_epoch AND earlier_g.revision < g.revision))
			   )
			 ORDER BY o.writer_epoch ASC, o.revision ASC, o.slot_id ASC
			 LIMIT ?`,
			req.ServerID,
			bootFilter, bootFilter,
			slotFilter, slotFilter,
			OutboxStatusPending,
			nowMS,
			GuardStateReady, GuardStateHeld, nowMS,
			OutboxStatusPending,
			GuardStateReady, GuardStateHeld,
			limit,
		)
		if qErr != nil {
			return qErr
		}

		type candidate struct {
			box   LeaseOutboxRecord
			guard DeliveryGuardRecord
		}
		var cands []candidate
		for rows.Next() {
			var (
				o               LeaseOutboxRecord
				g               DeliveryGuardRecord
				ep, rev         int64
				connEpoch       int64
				controlRev      int64
				policyRev       int64
				expectedSlotRev sql.NullInt64
			)
			if sErr := rows.Scan(
				&o.ServerID, &o.BootID, &o.SlotID, &ep, &rev,
				&o.Op, &o.PayloadJSON, &o.Status, &o.Attempts, &o.LastError,
				&o.NextRetryAtMS, &o.AckedAtMS, &o.UpdatedAtMS,
				&g.InstallationID, &g.ConnectionID, &connEpoch, &controlRev,
				&g.PolicyKind, &policyRev, &g.ScopeKey, &expectedSlotRev,
				&g.InputKind, &g.InputID, &g.InputBindingRev,
				&g.GuardState, &g.LastCode,
			); sErr != nil {
				_ = rows.Close()
				return sErr
			}
			o.WriterEpoch = uint64(max(0, ep))
			o.Revision = uint64(max(0, rev))
			g.ServerID = o.ServerID
			g.BootID = o.BootID
			g.SlotID = o.SlotID
			g.WriterEpoch = o.WriterEpoch
			g.Revision = o.Revision
			g.ConnectionEpoch = uint64(max(0, connEpoch))
			g.ControlRev = uint64(max(0, controlRev))
			g.PolicyRev = uint64(max(0, policyRev))
			if expectedSlotRev.Valid {
				v := uint64(max(0, expectedSlotRev.Int64))
				g.ExpectedSlotRev = &v
			}
			cands = append(cands, candidate{box: o, guard: g})
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		_ = rows.Close()

		for _, c := range cands {
			res, uErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_delivery_guards
				 SET guard_state = ?, claim_token = ?, claim_until_ms = ?
				 WHERE server_id = ? AND boot_id = ? AND slot_id = ? AND writer_epoch = ? AND revision = ?
				   AND (guard_state = ? OR (guard_state = ? AND claim_until_ms <= ?))`,
				GuardStateHeld, token, req.ClaimUntilMS,
				c.guard.ServerID, c.guard.BootID, c.guard.SlotID, int64(c.guard.WriterEpoch), int64(c.guard.Revision),
				GuardStateReady, GuardStateHeld, nowMS,
			)
			if uErr != nil {
				return uErr
			}
			affected, aErr := res.RowsAffected()
			if aErr != nil {
				return aErr
			}
			if affected != 1 {
				continue
			}
			c.guard.GuardState = GuardStateHeld
			c.guard.ClaimToken = token
			c.guard.ClaimUntilMS = req.ClaimUntilMS

			var slotPtr *LeaseSlotRecord
			var sl LeaseSlotRecord
			var maxRev, slWriterEpoch, slPolicyRev int64
			var suppressedInt int
			sErr := conn.QueryRowContext(txCtx,
				`SELECT server_id, slot_id, boot_id, target_kind, target_id, binding_rev, model_scope,
				        source, reason, constraint_id, action, desired_state, max_revision, writer_epoch,
				        policy_rev, policy_deadline_ms, lease_expires_at_ms, suppressed, suppressed_reason, updated_at_ms
				 FROM ext_cpa_lease_slots
				 WHERE server_id = ? AND slot_id = ?`,
				c.box.ServerID, c.box.SlotID,
			).Scan(
				&sl.ServerID, &sl.SlotID, &sl.BootID, &sl.TargetKind, &sl.TargetID, &sl.BindingRev,
				&sl.ModelScope, &sl.Source, &sl.Reason, &sl.ConstraintID, &sl.Action, &sl.DesiredState,
				&maxRev, &slWriterEpoch, &slPolicyRev, &sl.PolicyDeadlineMS, &sl.LeaseExpiresAtMS,
				&suppressedInt, &sl.SuppressedReason, &sl.UpdatedAtMS,
			)
			if sErr == nil {
				sl.MaxRevision = uint64(max(0, maxRev))
				sl.WriterEpoch = uint64(max(0, slWriterEpoch))
				sl.PolicyRev = uint64(max(0, slPolicyRev))
				sl.Suppressed = suppressedInt != 0
				slotPtr = &sl
			} else if !errors.Is(sErr, sql.ErrNoRows) {
				return sErr
			}
			claimed = append(claimed, ClaimedDelivery{
				Outbox: c.box,
				Guard:  c.guard,
				Slot:   slotPtr,
			})
		}
		return nil
	})
	return claimed, err
}

// AckDelivery atomically verifies that the caller still holds ClaimToken on the
// ext_cpa_delivery_guards row, releases the claim (transitioning to done, ready,
// or blocked), updates ext_cpa_lease_outbox, and conditionally syncs ext_cpa_lease_slots.
// Stale, expired, or replaced claim tokens are rejected with ErrStaleClaimToken.
func (r *Repository) AckDelivery(ctx context.Context, req AckDeliveryRequest) (AckDeliveryResult, error) {
	if err := r.guardWave3Write(ctx); err != nil {
		return AckDeliveryResult{}, err
	}
	token := strings.TrimSpace(req.ClaimToken)
	if token == "" {
		return AckDeliveryResult{}, ErrStaleClaimToken
	}
	nowMS := req.NowMS
	if nowMS == 0 {
		nowMS = nowMillis()
	}

	targetGuardState := strings.TrimSpace(req.GuardState)
	if targetGuardState == "" {
		switch req.OutboxStatus {
		case OutboxStatusPending:
			targetGuardState = GuardStateReady
		case OutboxStatusAcked, OutboxStatusCancelled:
			targetGuardState = GuardStateDone
		case OutboxStatusDead:
			targetGuardState = GuardStateBlocked
		default:
			return AckDeliveryResult{}, fmt.Errorf("extquota: unsupported outbox status %q", req.OutboxStatus)
		}
	}
	switch targetGuardState {
	case GuardStateReady, GuardStateBlocked, GuardStateDone:
	default:
		return AckDeliveryResult{}, fmt.Errorf("extquota: invalid ack target guard state %q", targetGuardState)
	}

	item := req.Outbox
	var out AckDeliveryResult
	err := r.withImmediateTx(ctx, func(txCtx context.Context, conn *sql.Conn) error {
		// 1. Verify claim ownership atomically and release claim_token/claim_until_ms.
		resGuard, gErr := conn.ExecContext(txCtx,
			`UPDATE ext_cpa_delivery_guards
			 SET guard_state = ?, claim_token = NULL, claim_until_ms = NULL, last_code = ?
			 WHERE server_id = ? AND boot_id = ? AND slot_id = ? AND writer_epoch = ? AND revision = ?
			   AND guard_state = ? AND claim_token = ?`,
			targetGuardState, req.LastCode,
			item.ServerID, item.BootID, item.SlotID, int64(item.WriterEpoch), int64(item.Revision),
			GuardStateHeld, token,
		)
		if gErr != nil {
			return gErr
		}
		if affected, aErr := resGuard.RowsAffected(); aErr != nil {
			return aErr
		} else if affected != 1 {
			return ErrStaleClaimToken
		}
		out.GuardUpdated = true

		// 2. Update outbox record without resurrecting terminal rows back to pending.
		if req.OutboxStatus == OutboxStatusPending {
			if _, oErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_lease_outbox
				 SET status = ?, attempts = ?, last_error = ?, next_retry_at_ms = ?, acked_at_ms = ?, updated_at_ms = ?
				 WHERE server_id = ? AND boot_id = ? AND slot_id = ? AND writer_epoch = ? AND revision = ? AND status = ?`,
				req.OutboxStatus, req.Attempts, req.LastError, req.NextRetryAtMS, req.AckedAtMS, nowMS,
				item.ServerID, item.BootID, item.SlotID, int64(item.WriterEpoch), int64(item.Revision), OutboxStatusPending,
			); oErr != nil {
				return oErr
			}
		} else {
			resBox, oErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_lease_outbox
				 SET status = ?, attempts = ?, last_error = ?, next_retry_at_ms = 0, acked_at_ms = ?, updated_at_ms = ?
				 WHERE server_id = ? AND boot_id = ? AND slot_id = ? AND writer_epoch = ? AND revision = ?`,
				req.OutboxStatus, req.Attempts, req.LastError, req.AckedAtMS, nowMS,
				item.ServerID, item.BootID, item.SlotID, int64(item.WriterEpoch), int64(item.Revision),
			)
			if oErr != nil {
				return oErr
			}
			if affected, aErr := resBox.RowsAffected(); aErr != nil {
				return aErr
			} else if affected == 0 {
				return ErrNotFound
			}
		}

		// 3. Conditionally sync slot row when requested.
		if req.SyncUpdate != nil {
			resSlot, sErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_lease_slots
				 SET desired_state = ?, lease_expires_at_ms = ?, suppressed = ?, suppressed_reason = ?, updated_at_ms = ?
				 WHERE server_id = ? AND slot_id = ? AND boot_id = ? AND writer_epoch = ? AND max_revision = ? AND desired_state = ?`,
				req.SyncUpdate.NewDesiredState, req.SyncUpdate.LeaseExpiresAtMS,
				boolToInt(req.SyncUpdate.Suppressed), req.SyncUpdate.SuppressedReason, nowMS,
				item.ServerID, item.SlotID, item.BootID,
				int64(item.WriterEpoch), int64(item.Revision), req.SyncUpdate.ExpectedDesiredState,
			)
			if sErr != nil {
				return sErr
			}
			if affected, aErr := resSlot.RowsAffected(); aErr != nil {
				return aErr
			} else {
				out.SlotUpdated = affected > 0
			}
		}
		return nil
	})
	return out, err
}

// QuarantineLegacyUnguardedOutboxPuts marks pre-Wave-3 pending PUT outbox rows
// that have no corresponding ext_cpa_delivery_guards row as cancelled and
// expires their active local slot rows inside one IMMEDIATE transaction so
// unguarded legacy PUTs are NEVER auto-replayed after Wave 3 migration (V29).
// Pending legacy DELETE rows without delivery guards are left untouched for
// standalone reconciliation (ListLegacyUnguardedPendingDeletes).
func (r *Repository) QuarantineLegacyUnguardedOutboxPuts(ctx context.Context, serverID string, nowMS int64) (int64, error) {
	if err := r.guardWave3Write(ctx); err != nil {
		return 0, err
	}
	if nowMS == 0 {
		nowMS = nowMillis()
	}
	trimmed := strings.TrimSpace(serverID)

	var quarantined int64
	err := r.withImmediateTx(ctx, func(txCtx context.Context, conn *sql.Conn) error {
		var (
			q    strings.Builder
			args []any
		)
		q.WriteString(`SELECT o.server_id, o.boot_id, o.slot_id, o.writer_epoch, o.revision
			FROM ext_cpa_lease_outbox o
			WHERE o.status = ? AND o.op = ?
			  AND NOT EXISTS (
			    SELECT 1 FROM ext_cpa_delivery_guards g
			    WHERE g.server_id = o.server_id
			      AND g.boot_id = o.boot_id
			      AND g.slot_id = o.slot_id
			      AND g.writer_epoch = o.writer_epoch
			      AND g.revision = o.revision
			  )`)
		args = append(args, OutboxStatusPending, OutboxOpPut)
		if trimmed != "" {
			q.WriteString(` AND o.server_id = ?`)
			args = append(args, trimmed)
		}

		rows, qErr := conn.QueryContext(txCtx, q.String(), args...)
		if qErr != nil {
			return qErr
		}
		type legacyKey struct {
			serverID, bootID, slotID string
			writerEpoch, revision    int64
		}
		var keys []legacyKey
		for rows.Next() {
			var k legacyKey
			if sErr := rows.Scan(&k.serverID, &k.bootID, &k.slotID, &k.writerEpoch, &k.revision); sErr != nil {
				_ = rows.Close()
				return sErr
			}
			keys = append(keys, k)
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		_ = rows.Close()

		for _, k := range keys {
			res, uErr := conn.ExecContext(txCtx,
				`UPDATE ext_cpa_lease_outbox
				 SET status = ?, last_error = 'legacy_unguarded_put_quarantined', next_retry_at_ms = 0, updated_at_ms = ?
				 WHERE server_id = ? AND boot_id = ? AND slot_id = ? AND writer_epoch = ? AND revision = ?
				   AND status = ? AND op = ?`,
				OutboxStatusCancelled, nowMS,
				k.serverID, k.bootID, k.slotID, k.writerEpoch, k.revision,
				OutboxStatusPending, OutboxOpPut,
			)
			if uErr != nil {
				return uErr
			}
			if affected, aErr := res.RowsAffected(); aErr == nil && affected > 0 {
				quarantined += affected
				if _, sErr := conn.ExecContext(txCtx,
					`UPDATE ext_cpa_lease_slots
					 SET desired_state = ?, lease_expires_at_ms = 0, suppressed = 0, suppressed_reason = '', updated_at_ms = ?
					 WHERE server_id = ? AND slot_id = ? AND boot_id = ? AND writer_epoch = ? AND max_revision = ? AND desired_state = ?`,
					LeaseStateExpired, nowMS,
					k.serverID, k.slotID, k.bootID, k.writerEpoch, k.revision, LeaseStateActive,
				); sErr != nil {
					return sErr
				}
			}
		}
		return nil
	})
	return quarantined, err
}

// ListLegacyUnguardedPendingDeletes returns pending pre-Wave-3 DELETE outbox
// rows that have no ext_cpa_delivery_guards row so callers can reconcile them
// explicitly without auto-replaying stale unprotected PUTs (V29).
func (r *Repository) ListLegacyUnguardedPendingDeletes(ctx context.Context, serverID string) ([]LeaseOutboxRecord, error) {
	if err := r.guardWave3Read(ctx); err != nil {
		return nil, err
	}
	var (
		q    strings.Builder
		args []any
	)
	q.WriteString(`SELECT o.server_id, o.boot_id, o.slot_id, o.writer_epoch, o.revision,
		o.op, o.payload_json, o.status, o.attempts, o.last_error,
		o.next_retry_at_ms, o.acked_at_ms, o.updated_at_ms
		FROM ext_cpa_lease_outbox o
		WHERE o.status = ? AND o.op = ?
		  AND NOT EXISTS (
		    SELECT 1 FROM ext_cpa_delivery_guards g
		    WHERE g.server_id = o.server_id
		      AND g.boot_id = o.boot_id
		      AND g.slot_id = o.slot_id
		      AND g.writer_epoch = o.writer_epoch
		      AND g.revision = o.revision
		  )`)
	args = append(args, OutboxStatusPending, OutboxOpDelete)
	if trimmed := strings.TrimSpace(serverID); trimmed != "" {
		q.WriteString(` AND o.server_id = ?`)
		args = append(args, trimmed)
	}
	q.WriteString(` ORDER BY o.server_id ASC, o.writer_epoch ASC, o.revision ASC`)

	rows, err := r.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []LeaseOutboxRecord
	for rows.Next() {
		var rec LeaseOutboxRecord
		var ep, rev int64
		if sErr := rows.Scan(
			&rec.ServerID, &rec.BootID, &rec.SlotID, &ep, &rev,
			&rec.Op, &rec.PayloadJSON, &rec.Status, &rec.Attempts, &rec.LastError,
			&rec.NextRetryAtMS, &rec.AckedAtMS, &rec.UpdatedAtMS,
		); sErr != nil {
			return nil, sErr
		}
		rec.WriterEpoch = uint64(max(0, ep))
		rec.Revision = uint64(max(0, rev))
		out = append(out, rec)
	}
	return out, rows.Err()
}
