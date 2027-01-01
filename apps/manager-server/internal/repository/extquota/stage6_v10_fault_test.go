package extquota

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"testing"
)

type v10DBSnapshot struct {
	Controls []ControlEpoch
	Configs  []QuotaConfigRecord
	Outbox   []LeaseOutboxRecord
	FenceOps []FenceOpRecord
	Guards   []DeliveryGuardRecord
}

func captureV10Snapshot(t *testing.T, db *sql.DB) v10DBSnapshot {
	t.Helper()
	var snap v10DBSnapshot

	// 1. ext_cpa_control_epochs
	rows, err := db.Query(`SELECT installation_id, connection_id, server_id, boot_id, connection_epoch, policy_rev,
		writer_epoch, writer_expires_at_ms, fenced_epoch, reconcile_status, updated_at_ms
		FROM ext_cpa_control_epochs ORDER BY installation_id, connection_id`)
	if err != nil {
		t.Fatalf("snapshot control_epochs: %v", err)
	}
	for rows.Next() {
		var r ControlEpoch
		var ce, pr, we, fe int64
		if err := rows.Scan(&r.InstallationID, &r.ConnectionID, &r.ServerID, &r.BootID, &ce, &pr, &we, &r.WriterExpiresAtMS, &fe, &r.ReconcileStatus, &r.UpdatedAtMS); err != nil {
			t.Fatalf("scan control_epochs: %v", err)
		}
		r.ConnectionEpoch = uint64(max(0, ce))
		r.PolicyRev = uint64(max(0, pr))
		r.WriterEpoch = uint64(max(0, we))
		r.FencedEpoch = uint64(max(0, fe))
		snap.Controls = append(snap.Controls, r)
	}
	_ = rows.Close()

	// 2. ext_cpa_provider_quota_configs
	rows, err = db.Query(`SELECT server_id, target_kind, target_id, source, scope_key, enabled, poll_interval_sec,
		auto_action, threshold_json, secret_ref_id, custom_endpoint, extra_config_json, policy_rev, updated_at_ms
		FROM ext_cpa_provider_quota_configs ORDER BY server_id, target_kind, target_id, source, scope_key`)
	if err != nil {
		t.Fatalf("snapshot configs: %v", err)
	}
	for rows.Next() {
		var r QuotaConfigRecord
		var en int
		var pr int64
		if err := rows.Scan(&r.ServerID, &r.TargetKind, &r.TargetID, &r.Source, &r.ScopeKey, &en, &r.PollIntervalSec, &r.AutoAction, &r.ThresholdJSON, &r.SecretRefID, &r.CustomEndpoint, &r.ExtraConfigJSON, &pr, &r.UpdatedAtMS); err != nil {
			t.Fatalf("scan configs: %v", err)
		}
		r.Enabled = en != 0
		r.PolicyRev = uint64(max(0, pr))
		snap.Configs = append(snap.Configs, r)
	}
	_ = rows.Close()

	// 3. ext_cpa_lease_outbox
	rows, err = db.Query(`SELECT server_id, boot_id, slot_id, writer_epoch, revision, op, payload_json,
		status, attempts, last_error, next_retry_at_ms, acked_at_ms, updated_at_ms
		FROM ext_cpa_lease_outbox ORDER BY server_id, boot_id, slot_id, writer_epoch, revision`)
	if err != nil {
		t.Fatalf("snapshot outbox: %v", err)
	}
	for rows.Next() {
		var r LeaseOutboxRecord
		var we, rev int64
		if err := rows.Scan(&r.ServerID, &r.BootID, &r.SlotID, &we, &rev, &r.Op, &r.PayloadJSON, &r.Status, &r.Attempts, &r.LastError, &r.NextRetryAtMS, &r.AckedAtMS, &r.UpdatedAtMS); err != nil {
			t.Fatalf("scan outbox: %v", err)
		}
		r.WriterEpoch = uint64(max(0, we))
		r.Revision = uint64(max(0, rev))
		snap.Outbox = append(snap.Outbox, r)
	}
	_ = rows.Close()

	// 4. ext_cpa_fence_ops
	rows, err = db.Query(`SELECT op_id, installation_id, connection_id, connection_epoch, server_id, boot_id,
		writer_id, fence_through, control_rev, source, target_kind, target_id, revoke_all, state, updated_at_ms, last_code
		FROM ext_cpa_fence_ops ORDER BY op_id`)
	if err != nil {
		t.Fatalf("snapshot fence_ops: %v", err)
	}
	for rows.Next() {
		var r FenceOpRecord
		var ce, ft, cr int64
		var ra int
		if err := rows.Scan(&r.OpID, &r.InstallationID, &r.ConnectionID, &ce, &r.ServerID, &r.BootID, &r.WriterID, &ft, &cr, &r.Source, &r.TargetKind, &r.TargetID, &ra, &r.State, &r.UpdatedAtMS, &r.LastCode); err != nil {
			t.Fatalf("scan fence_ops: %v", err)
		}
		r.ConnectionEpoch = uint64(max(0, ce))
		r.FenceThrough = uint64(max(0, ft))
		r.ControlRev = uint64(max(0, cr))
		r.RevokeAll = ra != 0
		snap.FenceOps = append(snap.FenceOps, r)
	}
	_ = rows.Close()

	// 5. ext_cpa_delivery_guards
	rows, err = db.Query(`SELECT server_id, boot_id, slot_id, writer_epoch, revision,
		installation_id, connection_id, connection_epoch, control_rev,
		policy_kind, policy_rev, scope_key, guard_state, COALESCE(claim_token, ''), COALESCE(claim_until_ms, 0), last_code
		FROM ext_cpa_delivery_guards ORDER BY server_id, boot_id, slot_id, writer_epoch, revision`)
	if err != nil {
		t.Fatalf("snapshot delivery_guards: %v", err)
	}
	for rows.Next() {
		var r DeliveryGuardRecord
		var we, rev, ce, cr, pr int64
		if err := rows.Scan(&r.ServerID, &r.BootID, &r.SlotID, &we, &rev, &r.InstallationID, &r.ConnectionID, &ce, &cr, &r.PolicyKind, &pr, &r.ScopeKey, &r.GuardState, &r.ClaimToken, &r.ClaimUntilMS, &r.LastCode); err != nil {
			t.Fatalf("scan delivery_guards: %v", err)
		}
		r.WriterEpoch = uint64(max(0, we))
		r.Revision = uint64(max(0, rev))
		r.ConnectionEpoch = uint64(max(0, ce))
		r.ControlRev = uint64(max(0, cr))
		r.PolicyRev = uint64(max(0, pr))
		snap.Guards = append(snap.Guards, r)
	}
	_ = rows.Close()

	return snap
}

func seedV10Baseline(t *testing.T, ctx context.Context, repo *Repository) {
	t.Helper()
	if err := repo.UpsertControlEpoch(ctx, ControlEpoch{
		InstallationID:  "inst-v10",
		ConnectionID:    "conn-v10",
		ServerID:        "srv-v10",
		BootID:          "boot-v10",
		ConnectionEpoch: 1,
		PolicyRev:       1,
		WriterEpoch:     4,
		ReconcileStatus: ReconcileStatusActive,
		UpdatedAtMS:     1000,
	}); err != nil {
		t.Fatalf("seed control epoch: %v", err)
	}
	if err := repo.UpsertQuotaConfig(ctx, QuotaConfigRecord{
		ServerID:        "srv-v10",
		TargetKind:      "provider",
		TargetID:        "p-v10",
		Source:          "deepseek",
		ScopeKey:        DefaultScopeKey,
		Enabled:         true,
		PollIntervalSec: 60,
		AutoAction:      "cooldown",
		PolicyRev:       1,
		UpdatedAtMS:     1000,
	}); err != nil {
		t.Fatalf("seed quota config: %v", err)
	}
	_, box, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, LeaseSlotRecord{
		ServerID:     "srv-v10",
		SlotID:       "slot-v10",
		BootID:       "boot-v10",
		TargetKind:   "provider",
		TargetID:     "p-v10",
		BindingRev:   "rev-1",
		ModelScope:   "*",
		Source:       "deepseek",
		Reason:       "exhausted",
		ConstraintID: "balance.CNY",
		Action:       "cooldown",
		DesiredState: LeaseStateActive,
		WriterEpoch:  4,
		PolicyRev:    1,
	}, OutboxOpPut, func(rev uint64) (string, error) {
		return fmt.Sprintf(`{"revision":%d}`, rev), nil
	}, 1000)
	if err != nil {
		t.Fatalf("seed outbox: %v", err)
	}
	if err := repo.InsertDeliveryGuard(ctx, DeliveryGuardRecord{
		ServerID:        box.ServerID,
		BootID:          box.BootID,
		SlotID:          box.SlotID,
		WriterEpoch:     box.WriterEpoch,
		Revision:        box.Revision,
		InstallationID:  "inst-v10",
		ConnectionID:    "conn-v10",
		ConnectionEpoch: 1,
		ControlRev:      1,
		PolicyKind:      GuardPolicyKindQuota,
		PolicyRev:       1,
		ScopeKey:        DefaultScopeKey,
		GuardState:      GuardStateHeld,
		ClaimToken:      "tok-inflight-v10",
		ClaimUntilMS:    999999,
	}); err != nil {
		t.Fatalf("seed delivery guard: %v", err)
	}
}

func TestStage6_V10_BeginPolicyChangeFaultInjectionFullRollbackMatrix(t *testing.T) {
	ctx := context.Background()

	faults := []struct {
		name       string
		triggerSQL string
	}{
		{
			name: "fail_on_control_rev_increment",
			triggerSQL: `CREATE TRIGGER v10_fail_ctrl BEFORE UPDATE ON ext_cpa_control_epochs
				BEGIN SELECT RAISE(ABORT, 'injected_control_rev_failure'); END;`,
		},
		{
			name: "fail_on_config_save",
			triggerSQL: `CREATE TRIGGER v10_fail_cfg BEFORE UPDATE ON ext_cpa_provider_quota_configs
				BEGIN SELECT RAISE(ABORT, 'injected_config_save_failure'); END;`,
		},
		{
			name: "fail_on_cancel_pending_outbox_put",
			triggerSQL: `CREATE TRIGGER v10_fail_outbox BEFORE UPDATE ON ext_cpa_lease_outbox
				BEGIN SELECT RAISE(ABORT, 'injected_cancel_outbox_failure'); END;`,
		},
		{
			name: "fail_on_invalidate_delivery_guard_claim",
			triggerSQL: `CREATE TRIGGER v10_fail_guard BEFORE UPDATE ON ext_cpa_delivery_guards
				BEGIN SELECT RAISE(ABORT, 'injected_invalidate_guard_failure'); END;`,
		},
		{
			name: "fail_on_insert_fence_op",
			triggerSQL: `CREATE TRIGGER v10_fail_fence_op BEFORE INSERT ON ext_cpa_fence_ops
				BEGIN SELECT RAISE(ABORT, 'injected_fence_op_insert_failure'); END;`,
		},
		{
			name: "fail_on_final_audit_before_commit",
			triggerSQL: `CREATE TRIGGER v10_fail_audit BEFORE INSERT ON ext_cpa_audit_events
				BEGIN SELECT RAISE(ABORT, 'injected_pre_commit_audit_failure'); END;`,
		},
	}

	for _, tc := range faults {
		t.Run(tc.name, func(t *testing.T) {
			repo, db := openWave3Repo(t)
			seedV10Baseline(t, ctx, repo)
			before := captureV10Snapshot(t, db)

			if _, err := db.ExecContext(ctx, tc.triggerSQL); err != nil {
				t.Fatalf("install fault trigger: %v", err)
			}

			_, err := repo.BeginPolicyChange(ctx, BeginPolicyChangeRequest{
				InstallationID:     "inst-v10",
				ConnectionID:       "conn-v10",
				ConnectionEpoch:    1,
				ServerID:           "srv-v10",
				BootID:             "boot-v10",
				WriterID:           "w-v10",
				ExpectedControlRev: u64ptr(1),
				ExpectedConfigRev:  u64ptr(1),
				UpsertConfig: &QuotaConfigRecord{
					ServerID:        "srv-v10",
					TargetKind:      "provider",
					TargetID:        "p-v10",
					Source:          "deepseek",
					ScopeKey:        DefaultScopeKey,
					Enabled:         false,
					PollIntervalSec: 60,
					AutoAction:      "none",
				},
				CandidateFenceSources: []string{"deepseek"},
				FenceTargetKind:       "provider",
				FenceTargetID:         "p-v10",
				FenceOpIDs:            []string{"op-v10-fault"},
				NowMS:                 2000,
			})
			if err == nil {
				t.Fatalf("%s: expected BeginPolicyChange to fail under injected trigger, got nil", tc.name)
			}

			after := captureV10Snapshot(t, db)
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("%s: transaction did NOT roll back atomically!\nBEFORE: %+v\nAFTER:  %+v", tc.name, before, after)
			}
		})
	}
}

func TestStage6_V10_CompleteFenceAckFailureRetainsPendingReconcileAndNeverReportsDisabled(t *testing.T) {
	ctx := context.Background()

	faults := []struct {
		name       string
		triggerSQL string
	}{
		{
			name: "fail_on_fence_op_ack_update",
			triggerSQL: `CREATE TRIGGER v10_ack_fail_op BEFORE UPDATE ON ext_cpa_fence_ops
				BEGIN SELECT RAISE(ABORT, 'injected_ack_op_failure'); END;`,
		},
		{
			name: "fail_on_control_epoch_reconcile_update",
			triggerSQL: `CREATE TRIGGER v10_ack_fail_ctrl BEFORE UPDATE ON ext_cpa_control_epochs
				BEGIN SELECT RAISE(ABORT, 'injected_ack_ctrl_failure'); END;`,
		},
		{
			name: "fail_on_slot_revocation_update",
			triggerSQL: `CREATE TRIGGER v10_ack_fail_slot BEFORE UPDATE ON ext_cpa_lease_slots
				BEGIN SELECT RAISE(ABORT, 'injected_ack_slot_failure'); END;`,
		},
	}

	for _, tc := range faults {
		t.Run(tc.name, func(t *testing.T) {
			repo, db := openWave3Repo(t)
			seedV10Baseline(t, ctx, repo)

			beginRes, err := repo.BeginPolicyChange(ctx, BeginPolicyChangeRequest{
				InstallationID:     "inst-v10",
				ConnectionID:       "conn-v10",
				ConnectionEpoch:    1,
				ServerID:           "srv-v10",
				BootID:             "boot-v10",
				WriterID:           "w-v10",
				ExpectedControlRev: u64ptr(1),
				ExpectedConfigRev:  u64ptr(1),
				UpsertConfig: &QuotaConfigRecord{
					ServerID:        "srv-v10",
					TargetKind:      "provider",
					TargetID:        "p-v10",
					Source:          "deepseek",
					ScopeKey:        DefaultScopeKey,
					Enabled:         false,
					PollIntervalSec: 60,
					AutoAction:      "none",
				},
				CandidateFenceSources: []string{"deepseek"},
				FenceTargetKind:       "provider",
				FenceTargetID:         "p-v10",
				FenceOpIDs:            []string{"op-v10-ack"},
				NowMS:                 2000,
			})
			if err != nil {
				t.Fatalf("BeginPolicyChange: %v", err)
			}
			if beginRes.Control.ReconcileStatus != ReconcileStatusPendingReconcile || len(beginRes.FenceOps) != 1 {
				t.Fatalf("unexpected beginRes: %+v", beginRes)
			}

			beforeAck := captureV10Snapshot(t, db)
			if _, err := db.ExecContext(ctx, tc.triggerSQL); err != nil {
				t.Fatalf("install ack trigger: %v", err)
			}

			ackRes, ackErr := repo.CompleteFence(ctx, CompleteFenceRequest{
				OpID:             "op-v10-ack",
				InstallationID:   "inst-v10",
				ConnectionID:     "conn-v10",
				ConnectionEpoch:  1,
				ServerID:         "srv-v10",
				BootID:           "boot-v10",
				ControlRev:       beginRes.ControlRev,
				FencedEpoch:      4,
				State:            FenceOpStateConfirmed,
				LastCode:         "ok",
				MarkSlotsRevoked: true,
				NowMS:            3000,
			})
			if ackErr == nil || ackRes.Updated {
				t.Fatalf("%s: expected CompleteFence failure with Updated=false, got (%+v, %v)", tc.name, ackRes, ackErr)
			}

			afterAck := captureV10Snapshot(t, db)
			if !reflect.DeepEqual(beforeAck, afterAck) {
				t.Fatalf("%s: failed CompleteFence mutated state!\nBEFORE: %+v\nAFTER:  %+v", tc.name, beforeAck, afterAck)
			}

			// Verify pending_reconcile is strictly retained and NEVER falsely reported confirmed/disabled.
			op, err := repo.GetFenceOp(ctx, "op-v10-ack")
			if err != nil || op.State != FenceOpStatePending {
				t.Fatalf("%s: fence op must remain pending, got (%+v, %v)", tc.name, op, err)
			}
			ctrl, err := repo.GetControlEpoch(ctx, "inst-v10", "conn-v10")
			if err != nil || ctrl.ReconcileStatus != ReconcileStatusPendingReconcile {
				t.Fatalf("%s: control reconcile_status must stay pending_reconcile, got (%+v, %v)", tc.name, ctrl, err)
			}
			pendingCnt, err := repo.CountPendingFenceOps(ctx, "srv-v10")
			if err != nil || pendingCnt != 1 {
				t.Fatalf("%s: CountPendingFenceOps = (%d, %v), want 1", tc.name, pendingCnt, err)
			}
		})
	}
}
