package extquota

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	_ "modernc.org/sqlite"
)

func openWave3Repo(t *testing.T) (*Repository, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave2(db); err != nil {
		t.Fatalf("MigrateExtCPAWave2: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}
	return New(db), db
}

func u64ptr(v uint64) *uint64 { return &v }

func TestBeginPolicyChangeAtomicAndSharedScopeOwnership(t *testing.T) {
	ctx := context.Background()
	repo, _ := openWave3Repo(t)

	// Seed control epoch at policy_rev=1, writer_epoch=5.
	if err := repo.UpsertControlEpoch(ctx, ControlEpoch{
		InstallationID:  "inst-1",
		ConnectionID:    "conn-1",
		ServerID:        "srv-1",
		BootID:          "boot-1",
		ConnectionEpoch: 2,
		PolicyRev:       1,
		WriterEpoch:     5,
		ReconcileStatus: ReconcileStatusActive,
		UpdatedAtMS:     1000,
	}); err != nil {
		t.Fatal(err)
	}

	// Seed two active scopes (scope-a and scope-b) sharing source="deepseek" on provider p-1.
	for _, sc := range []string{"scope-a", "scope-b"} {
		if err := repo.UpsertQuotaConfig(ctx, QuotaConfigRecord{
			ServerID:        "srv-1",
			TargetKind:      "provider",
			TargetID:        "p-1",
			Source:          "deepseek",
			ScopeKey:        sc,
			Enabled:         true,
			PollIntervalSec: 60,
			AutoAction:      "cooldown",
			PolicyRev:       1,
			UpdatedAtMS:     1000,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Seed a pending PUT outbox item and a held delivery guard for deepseek/provider/p-1.
	slot, box, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, LeaseSlotRecord{
		ServerID:     "srv-1",
		SlotID:       "slot-ds-1",
		BootID:       "boot-1",
		TargetKind:   "provider",
		TargetID:     "p-1",
		BindingRev:   "rev-1",
		ModelScope:   "*",
		Source:       "deepseek",
		Reason:       "quota_exhausted",
		ConstraintID: "balance",
		Action:       "cooldown",
		DesiredState: LeaseStateActive,
		WriterEpoch:  5,
		PolicyRev:    1,
	}, OutboxOpPut, func(rev uint64) (string, error) {
		return fmt.Sprintf(`{"revision":%d}`, rev), nil
	}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.InsertDeliveryGuard(ctx, DeliveryGuardRecord{
		ServerID:        box.ServerID,
		BootID:          box.BootID,
		SlotID:          box.SlotID,
		WriterEpoch:     box.WriterEpoch,
		Revision:        box.Revision,
		InstallationID:  "inst-1",
		ConnectionID:    "conn-1",
		ConnectionEpoch: 2,
		ControlRev:      1,
		PolicyKind:      GuardPolicyKindQuota,
		PolicyRev:       1,
		ScopeKey:        "scope-a",
		InputKind:       "provider",
		InputID:         "p-1",
		InputBindingRev: "rev-1",
		GuardState:      GuardStateHeld,
		ClaimToken:      "tok-old",
		ClaimUntilMS:    9999,
	}); err != nil {
		t.Fatal(err)
	}

	// Wrong expected control_rev must reject without mutating anything.
	if _, err := repo.BeginPolicyChange(ctx, BeginPolicyChangeRequest{
		InstallationID:        "inst-1",
		ConnectionID:          "conn-1",
		ConnectionEpoch:       2,
		ServerID:              "srv-1",
		BootID:                "boot-1",
		ExpectedControlRev:    u64ptr(99),
		DisableKeys:           []QuotaConfigDisableKey{{TargetKind: "provider", TargetID: "p-1", Source: "deepseek", ScopeKey: "scope-a"}},
		CandidateFenceSources: []string{"deepseek"},
		FenceTargetKind:       "provider",
		FenceTargetID:         "p-1",
		NowMS:                 1100,
	}); !errors.Is(err, ErrControlRevConflict) {
		t.Fatalf("expected ErrControlRevConflict, got %v", err)
	}

	// Disable scope-a while scope-b stays active: control_rev increments ONCE (1 -> 2),
	// and deepseek MUST NOT be fenced or have its shared slot cancelled!
	res1, err := repo.BeginPolicyChange(ctx, BeginPolicyChangeRequest{
		InstallationID:        "inst-1",
		ConnectionID:          "conn-1",
		ConnectionEpoch:       2,
		ServerID:              "srv-1",
		BootID:                "boot-1",
		WriterID:              "w-1",
		ExpectedControlRev:    u64ptr(1),
		DisableKeys:           []QuotaConfigDisableKey{{TargetKind: "provider", TargetID: "p-1", Source: "deepseek", ScopeKey: "scope-a"}},
		CandidateFenceSources: []string{"deepseek"},
		FenceTargetKind:       "provider",
		FenceTargetID:         "p-1",
		NowMS:                 1200,
	})
	if err != nil {
		t.Fatalf("BeginPolicyChange(disable scope-a): %v", err)
	}
	if res1.ControlRev != 2 {
		t.Fatalf("control_rev = %d, want 2 (incremented once)", res1.ControlRev)
	}
	if len(res1.FencedSources) != 0 || len(res1.SkippedSharedScopes) != 1 || res1.SkippedSharedScopes[0] != "deepseek" {
		t.Fatalf("shared active scope must prevent fencing; got fenced=%v skipped=%v", res1.FencedSources, res1.SkippedSharedScopes)
	}
	if res1.CancelledOutbox != 0 || len(res1.FenceOps) != 0 {
		t.Fatalf("expected 0 cancelled outbox and 0 fence ops, got cancelled=%d ops=%d", res1.CancelledOutbox, len(res1.FenceOps))
	}

	// Now disable scope-b as well: no active owner remains, so deepseek IS fenced,
	// pending PUT is cancelled, held claim token is invalidated, fence op + audit are created atomically.
	res2, err := repo.BeginPolicyChange(ctx, BeginPolicyChangeRequest{
		InstallationID:        "inst-1",
		ConnectionID:          "conn-1",
		ConnectionEpoch:       2,
		ServerID:              "srv-1",
		BootID:                "boot-1",
		WriterID:              "w-1",
		ExpectedControlRev:    u64ptr(2),
		DisableKeys:           []QuotaConfigDisableKey{{TargetKind: "provider", TargetID: "p-1", Source: "deepseek", ScopeKey: "scope-b"}},
		CandidateFenceSources: []string{"deepseek"},
		FenceTargetKind:       "provider",
		FenceTargetID:         "p-1",
		NowMS:                 1300,
	})
	if err != nil {
		t.Fatalf("BeginPolicyChange(disable scope-b): %v", err)
	}
	if res2.ControlRev != 3 || len(res2.FencedSources) != 1 || res2.FencedSources[0] != "deepseek" {
		t.Fatalf("unexpected res2: %+v", res2)
	}
	if res2.CancelledOutbox != 1 || res2.InvalidatedClaims != 1 || len(res2.FenceOps) != 1 {
		t.Fatalf("expected cancelled=1 invalidated=1 fenceOps=1, got %+v", res2)
	}
	guard, err := repo.GetDeliveryGuard(ctx, slot.ServerID, slot.BootID, slot.SlotID, box.WriterEpoch, box.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if guard.GuardState != GuardStateDone || guard.ClaimToken != "" || guard.ClaimUntilMS != 0 {
		t.Fatalf("expected held claim invalidated to done, got %+v", guard)
	}
	// Old claim token ack must be rejected with ErrStaleClaimToken.
	if _, err := repo.AckDelivery(ctx, AckDeliveryRequest{
		Outbox:       box,
		ClaimToken:   "tok-old",
		OutboxStatus: OutboxStatusAcked,
		NowMS:        1400,
	}); !errors.Is(err, ErrStaleClaimToken) {
		t.Fatalf("ack with invalidated claim token = %v, want ErrStaleClaimToken", err)
	}
}

func TestCompleteFenceNeverRegressesPolicyRevOrOverwritesNewerState(t *testing.T) {
	ctx := context.Background()
	repo, _ := openWave3Repo(t)

	if err := repo.UpsertControlEpoch(ctx, ControlEpoch{
		InstallationID:  "i1",
		ConnectionID:    "c1",
		ServerID:        "srv-1",
		BootID:          "boot-1",
		ConnectionEpoch: 1,
		PolicyRev:       1,
		WriterEpoch:     5,
		FencedEpoch:     2,
		ReconcileStatus: ReconcileStatusActive,
		UpdatedAtMS:     1000,
	}); err != nil {
		t.Fatal(err)
	}

	// Step 1: BeginPolicyChange advances control_rev 1 -> 2 and creates fence op-1.
	b1, err := repo.BeginPolicyChange(ctx, BeginPolicyChangeRequest{
		InstallationID:        "i1",
		ConnectionID:          "c1",
		ConnectionEpoch:       1,
		ServerID:              "srv-1",
		BootID:                "boot-1",
		WriterID:              "w1",
		ExpectedControlRev:    u64ptr(1),
		CandidateFenceSources: []string{"deepseek"},
		FenceTargetKind:       "provider",
		FenceTargetID:         "p1",
		FenceOpIDs:            []string{"op-1"},
		NowMS:                 1100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if b1.ControlRev != 2 {
		t.Fatalf("expected control_rev=2, got %d", b1.ControlRev)
	}

	// Concurrent policy change advances control_rev 2 -> 3 (e.g. operator re-enabled!).
	b2, err := repo.BeginPolicyChange(ctx, BeginPolicyChangeRequest{
		InstallationID:     "i1",
		ConnectionID:       "c1",
		ConnectionEpoch:    1,
		ServerID:           "srv-1",
		BootID:             "boot-1",
		WriterID:           "w1",
		ExpectedControlRev: u64ptr(2),
		UpsertConfig: &QuotaConfigRecord{
			ServerID:        "srv-1",
			TargetKind:      "provider",
			TargetID:        "p1",
			Source:          "deepseek",
			ScopeKey:        DefaultScopeKey,
			Enabled:         true,
			PollIntervalSec: 60,
			AutoAction:      "cooldown",
		},
		NowMS: 1200,
	})
	if err != nil {
		t.Fatal(err)
	}
	if b2.ControlRev != 3 {
		t.Fatalf("expected control_rev=3, got %d", b2.ControlRev)
	}

	// Wrong boot_id must be rejected.
	if _, err := repo.CompleteFence(ctx, CompleteFenceRequest{
		OpID:            "op-1",
		InstallationID:  "i1",
		ConnectionID:    "c1",
		ConnectionEpoch: 1,
		ServerID:        "srv-1",
		BootID:          "boot-OTHER",
		ControlRev:      2,
		FencedEpoch:     5,
		State:           FenceOpStateConfirmed,
		NowMS:           1300,
	}); !errors.Is(err, ErrFenceOpConflict) {
		t.Fatalf("wrong boot_id = %v, want ErrFenceOpConflict", err)
	}

	// Delayed ack for op-1 (control_rev=2) arrives when control_rev is already 3:
	// - policy_rev MUST remain 3 (V09 invariant!)
	// - fenced_epoch MUST advance monotonically to max(2, 5) = 5
	// - reconcile_status MUST NOT flip to fenced for the newer policy (ControlRevAdvanced=true)
	// - op-1 itself records confirmed remote fact.
	res, err := repo.CompleteFence(ctx, CompleteFenceRequest{
		OpID:             "op-1",
		InstallationID:   "i1",
		ConnectionID:     "c1",
		ConnectionEpoch:  1,
		ServerID:         "srv-1",
		BootID:           "boot-1",
		ControlRev:       2,
		FencedEpoch:      5,
		State:            FenceOpStateConfirmed,
		LastCode:         "ok",
		MarkSlotsRevoked: true,
		NowMS:            1300,
	})
	if err != nil {
		t.Fatalf("CompleteFence(delayed): %v", err)
	}
	if !res.ControlRevAdvanced || res.ControlRevCurrent != 3 || res.FencedEpoch != 5 {
		t.Fatalf("unexpected CompleteFence result: %+v", res)
	}
	ctrl, err := repo.GetControlEpoch(ctx, "i1", "c1")
	if err != nil {
		t.Fatal(err)
	}
	if ctrl.PolicyRev != 3 {
		t.Fatalf("policy_rev regressed! got %d, want 3", ctrl.PolicyRev)
	}
	if ctrl.FencedEpoch != 5 {
		t.Fatalf("fenced_epoch = %d, want 5", ctrl.FencedEpoch)
	}
	if ctrl.ReconcileStatus == ReconcileStatusFenced {
		t.Fatalf("delayed fence ack must not mark newer control_rev=3 as fenced, got %q", ctrl.ReconcileStatus)
	}
	// Smaller fenced_epoch must never regress fenced_epoch below 5.
	if _, err := repo.CompleteFence(ctx, CompleteFenceRequest{
		OpID:            "op-1",
		InstallationID:  "i1",
		ConnectionID:    "c1",
		ConnectionEpoch: 1,
		ServerID:        "srv-1",
		BootID:          "boot-1",
		ControlRev:      2,
		FencedEpoch:     3,
		State:           FenceOpStateConfirmed,
		NowMS:           1400,
	}); err != nil {
		t.Fatal(err)
	}
	ctrl2, _ := repo.GetControlEpoch(ctx, "i1", "c1")
	if ctrl2.FencedEpoch != 5 {
		t.Fatalf("fenced_epoch regressed from 5 to %d", ctrl2.FencedEpoch)
	}

	// Re-enabling deepseek on provider/p1 must release the prior confirmed scoped fence op.
	if _, err := repo.BeginPolicyChange(ctx, BeginPolicyChangeRequest{
		InstallationID:     "i1",
		ConnectionID:       "c1",
		ConnectionEpoch:    1,
		ServerID:           "srv-1",
		BootID:             "boot-1",
		WriterID:           "w1",
		ExpectedControlRev: u64ptr(3),
		UpsertConfig: &QuotaConfigRecord{
			ServerID:        "srv-1",
			TargetKind:      "provider",
			TargetID:        "p1",
			Source:          "deepseek",
			ScopeKey:        DefaultScopeKey,
			Enabled:         true,
			PollIntervalSec: 60,
			AutoAction:      "cooldown",
		},
		NowMS: 1500,
	}); err != nil {
		t.Fatalf("BeginPolicyChange(re-enable): %v", err)
	}
	releasedOp, err := repo.GetFenceOp(ctx, "op-1")
	if err != nil {
		t.Fatal(err)
	}
	if releasedOp.State != FenceOpStateReleased {
		t.Fatalf("expected prior confirmed scoped op-1 to be released on re-enable, got %q", releasedOp.State)
	}
}

func TestCommitEvidenceAndEnqueueSupportsSampleIDAndAtomicity(t *testing.T) {
	ctx := context.Background()
	repo, _ := openWave3Repo(t)

	if err := repo.UpsertControlEpoch(ctx, ControlEpoch{
		InstallationID:  "i1",
		ConnectionID:    "c1",
		ServerID:        "srv-1",
		BootID:          "boot-1",
		ConnectionEpoch: 1,
		PolicyRev:       2,
		WriterEpoch:     4,
		ReconcileStatus: ReconcileStatusActive,
		UpdatedAtMS:     1000,
	}); err != nil {
		t.Fatal(err)
	}

	headKey := EvidenceHeadKey{
		InstallationID:  "i1",
		ConnectionID:    "c1",
		ConnectionEpoch: 1,
		ServerID:        "srv-1",
		BootID:          "boot-1",
		Source:          "direct_sub",
		TargetKind:      "provider",
		TargetID:        "p-direct",
		BindingRev:      "rev-1",
		ScopeKey:        DefaultScopeKey,
		ConstraintID:    "quota_5h",
		ModelScope:      "*",
		SlotID:          "slot-direct-1",
	}

	// Timestamp-less direct subscription source using LastSampleID / ConsumedSampleID.
	res, err := repo.CommitEvidenceAndEnqueue(ctx, CommitEvidenceAndEnqueueRequest{
		ExpectedControlRev: u64ptr(2),
		Head: EvidenceHeadRecord{
			EvidenceHeadKey: headKey,
			ConfigRev:       2,
			ObservedMS:      0,
			ConsumedMS:      0,
			LastSampleID:    "sample-001",
			Streak:          2,
		},
		AdvanceConsumed: true,
		Slot: &LeaseSlotRecord{
			ServerID:     "srv-1",
			SlotID:       "slot-direct-1",
			BootID:       "boot-1",
			TargetKind:   "provider",
			TargetID:     "p-direct",
			BindingRev:   "rev-1",
			ModelScope:   "*",
			Source:       "direct_sub",
			Reason:       "exhausted",
			ConstraintID: "quota_5h",
			Action:       "cooldown",
			DesiredState: LeaseStateActive,
			WriterEpoch:  4,
			PolicyRev:    2,
		},
		EnqueueOp: OutboxOpPut,
		PayloadFn: func(rev uint64) (string, error) { return fmt.Sprintf(`{"rev":%d}`, rev), nil },
		Guard: &DeliveryGuardRecord{
			InstallationID:  "i1",
			ConnectionID:    "c1",
			ConnectionEpoch: 1,
			ControlRev:      2,
			PolicyKind:      GuardPolicyKindQuota,
			PolicyRev:       2,
			ScopeKey:        DefaultScopeKey,
			InputKind:       "provider",
			InputID:         "p-direct",
			InputBindingRev: "rev-1",
		},
		NowMS: 2000,
	})
	if err != nil {
		t.Fatalf("CommitEvidenceAndEnqueue: %v", err)
	}
	if res.Head.ConsumedSampleID != "sample-001" || res.Outbox == nil || res.Guard == nil {
		t.Fatalf("unexpected commit result: %+v", res)
	}
	loadedHead, err := repo.GetEvidenceHead(ctx, headKey)
	if err != nil {
		t.Fatal(err)
	}
	if loadedHead.LastSampleID != "sample-001" || loadedHead.ConsumedSampleID != "sample-001" || loadedHead.Streak != 2 {
		t.Fatalf("loaded evidence head mismatch: %+v", loadedHead)
	}

	// Failed control_rev check must roll back evidence head + slot + outbox + guard atomically.
	_, err = repo.CommitEvidenceAndEnqueue(ctx, CommitEvidenceAndEnqueueRequest{
		ExpectedControlRev: u64ptr(999),
		Head: EvidenceHeadRecord{
			EvidenceHeadKey: headKey,
			ConfigRev:       2,
			ObservedMS:      5000,
			LastSampleID:    "sample-002",
			Streak:          3,
		},
		AdvanceConsumed: true,
		Slot: &LeaseSlotRecord{
			ServerID: "srv-1", SlotID: "slot-direct-1", BootID: "boot-1",
			TargetKind: "provider", TargetID: "p-direct", BindingRev: "rev-1",
			ModelScope: "*", Source: "direct_sub", Reason: "exhausted", ConstraintID: "quota_5h",
			Action: "cooldown", DesiredState: LeaseStateActive, WriterEpoch: 4, PolicyRev: 2,
		},
		EnqueueOp: OutboxOpPut,
		PayloadFn: func(rev uint64) (string, error) { return `{}`, nil },
		Guard: &DeliveryGuardRecord{
			InstallationID: "i1", ConnectionID: "c1", ConnectionEpoch: 1,
			ControlRev: 2, PolicyKind: GuardPolicyKindQuota, PolicyRev: 2,
			ScopeKey: DefaultScopeKey, InputKind: "provider", InputID: "p-direct", InputBindingRev: "rev-1",
		},
		NowMS: 3000,
	})
	if !errors.Is(err, ErrControlRevConflict) {
		t.Fatalf("expected ErrControlRevConflict, got %v", err)
	}
	afterRollback, _ := repo.GetEvidenceHead(ctx, headKey)
	if afterRollback.LastSampleID != "sample-001" || afterRollback.Streak != 2 {
		t.Fatalf("rollback failed: evidence head mutated to %+v", afterRollback)
	}
}

func TestClaimDeliveriesFiltersBeforeLimit64SerialPerSlotAndRejectsStaleAck(t *testing.T) {
	ctx := context.Background()
	repo, db := openWave3Repo(t)

	// Insert 70 head-of-line BLOCKED items (lower writer_epoch=1, revisions 1..70).
	for i := 1; i <= 70; i++ {
		slotID := fmt.Sprintf("blocked-%03d", i)
		if _, err := db.Exec(`INSERT INTO ext_cpa_lease_outbox (
			server_id, boot_id, slot_id, writer_epoch, revision, op, payload_json,
			status, attempts, last_error, next_retry_at_ms, acked_at_ms, updated_at_ms
		) VALUES ('srv-1', 'boot-1', ?, 1, ?, 'put', '{}', 'pending', 1, '400', 1000, 0, 1000)`,
			slotID, i,
		); err != nil {
			t.Fatal(err)
		}
		if err := repo.InsertDeliveryGuard(ctx, DeliveryGuardRecord{
			ServerID: "srv-1", BootID: "boot-1", SlotID: slotID, WriterEpoch: 1, Revision: uint64(i),
			InstallationID: "i1", ConnectionID: "c1", ConnectionEpoch: 1, ControlRev: 1,
			PolicyKind: GuardPolicyKindQuota, PolicyRev: 1, ScopeKey: DefaultScopeKey,
			InputKind: "provider", InputID: slotID, InputBindingRev: "r1",
			GuardState: GuardStateBlocked, LastCode: "http_400",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Insert two serial revisions (rev 1 and rev 2) on slot-A, and one revision on slot-B (writer_epoch=2).
	for _, item := range []struct {
		slotID string
		rev    uint64
	}{
		{"slot-A", 1},
		{"slot-A", 2},
		{"slot-B", 1},
	} {
		if _, err := db.Exec(`INSERT INTO ext_cpa_lease_outbox (
			server_id, boot_id, slot_id, writer_epoch, revision, op, payload_json,
			status, attempts, last_error, next_retry_at_ms, acked_at_ms, updated_at_ms
		) VALUES ('srv-1', 'boot-1', ?, 2, ?, 'put', '{}', 'pending', 0, '', 1000, 0, 1000)`,
			item.slotID, item.rev,
		); err != nil {
			t.Fatal(err)
		}
		if err := repo.InsertDeliveryGuard(ctx, DeliveryGuardRecord{
			ServerID: "srv-1", BootID: "boot-1", SlotID: item.slotID, WriterEpoch: 2, Revision: item.rev,
			InstallationID: "i1", ConnectionID: "c1", ConnectionEpoch: 1, ControlRev: 1,
			PolicyKind: GuardPolicyKindQuota, PolicyRev: 1, ScopeKey: DefaultScopeKey,
			InputKind: "provider", InputID: item.slotID, InputBindingRev: "r1",
			GuardState: GuardStateReady,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// First claim: 70 blocked head-of-line items must NOT starve slot-A rev 1 or slot-B rev 1.
	// Per-slot serial ordering must return ONLY slot-A rev 1 and slot-B rev 1 (NOT slot-A rev 2).
	claimed1, err := repo.ClaimDeliveries(ctx, ClaimDeliveryRequest{
		ServerID:     "srv-1",
		BootID:       "boot-1",
		ClaimToken:   "tok-1",
		ClaimUntilMS: 5000,
		NowMS:        2000,
		Limit:        64,
	})
	if err != nil {
		t.Fatalf("ClaimDeliveries(1): %v", err)
	}
	if len(claimed1) != 2 {
		t.Fatalf("expected 2 claimed items (slot-A rev 1, slot-B rev 1), got %d: %+v", len(claimed1), claimed1)
	}
	if claimed1[0].Outbox.SlotID != "slot-A" || claimed1[0].Outbox.Revision != 1 ||
		claimed1[1].Outbox.SlotID != "slot-B" || claimed1[1].Outbox.Revision != 1 {
		t.Fatalf("unexpected claim order/items: %+v", claimed1)
	}

	// Second claim while tok-1 is unexpired returns 0 items (slot-A rev 2 blocked by held rev 1).
	claimed2, err := repo.ClaimDeliveries(ctx, ClaimDeliveryRequest{
		ServerID:     "srv-1",
		BootID:       "boot-1",
		ClaimToken:   "tok-2",
		ClaimUntilMS: 6000,
		NowMS:        3000,
		Limit:        64,
	})
	if err != nil || len(claimed2) != 0 {
		t.Fatalf("expected 0 claims while rev 1 held, got %d err=%v", len(claimed2), err)
	}

	// Advance clock past tok-1 expiry (nowMS=5500 > 5000): reclaim with tok-3.
	claimed3, err := repo.ClaimDeliveries(ctx, ClaimDeliveryRequest{
		ServerID:     "srv-1",
		BootID:       "boot-1",
		ClaimToken:   "tok-3",
		ClaimUntilMS: 9000,
		NowMS:        5500,
		Limit:        64,
	})
	if err != nil || len(claimed3) != 2 {
		t.Fatalf("expected 2 reclaimed items after expiry, got %d err=%v", len(claimed3), err)
	}

	// Stale tok-1 ack MUST fail with ErrStaleClaimToken.
	if _, err := repo.AckDelivery(ctx, AckDeliveryRequest{
		Outbox:       claimed1[0].Outbox,
		ClaimToken:   "tok-1",
		OutboxStatus: OutboxStatusAcked,
		AckedAtMS:    5600,
		NowMS:        5600,
	}); !errors.Is(err, ErrStaleClaimToken) {
		t.Fatalf("stale tok-1 ack = %v, want ErrStaleClaimToken", err)
	}

	// Valid tok-3 ack completes slot-A rev 1 -> now slot-A rev 2 becomes eligible!
	ackRes, err := repo.AckDelivery(ctx, AckDeliveryRequest{
		Outbox:       claimed3[0].Outbox,
		ClaimToken:   "tok-3",
		OutboxStatus: OutboxStatusAcked,
		GuardState:   GuardStateDone,
		LastCode:     "ok",
		Attempts:     1,
		AckedAtMS:    5700,
		NowMS:        5700,
	})
	if err != nil || !ackRes.GuardUpdated {
		t.Fatalf("valid tok-3 ack failed: res=%+v err=%v", ackRes, err)
	}
	claimed4, err := repo.ClaimDeliveries(ctx, ClaimDeliveryRequest{
		ServerID:     "srv-1",
		BootID:       "boot-1",
		ClaimToken:   "tok-4",
		ClaimUntilMS: 12000,
		NowMS:        5800,
		Limit:        64,
	})
	if err != nil || len(claimed4) != 1 || claimed4[0].Outbox.SlotID != "slot-A" || claimed4[0].Outbox.Revision != 2 {
		t.Fatalf("expected slot-A rev 2 after rev 1 done, got %+v err=%v", claimed4, err)
	}
}
