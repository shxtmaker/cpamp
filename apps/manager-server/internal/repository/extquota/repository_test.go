package extquota

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	_ "modernc.org/sqlite"
)

func openMemoryDB(t *testing.T, migrate bool) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if migrate {
		if err := sqlite.MigrateExtCPAWave1(db); err != nil {
			t.Fatalf("MigrateExtCPAWave1 failed: %v", err)
		}
	}
	return db
}

func TestRepositoryTrialHoldGracefulUninitializedReadsAndWriteFreeze(t *testing.T) {
	db := openMemoryDB(t, false)
	repo := New(db)
	ctx := context.Background()

	// 模拟 60s Trial Hold 写冻结：迁移跳过建表，读操作必须返回 ErrTrialHoldUninitialized 绝不抛 SQL 500。
	middleware.EngageProcessStartupWriteFreeze()
	defer middleware.ReleaseProcessStartupWriteFreeze()

	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1 under freeze error = %v", err)
	}

	if _, err := repo.ListQuotaSnapshots(ctx, "srv-1", nil); !errors.Is(err, ErrTrialHoldUninitialized) {
		t.Fatalf("ListQuotaSnapshots under uninitialized freeze = %v, want ErrTrialHoldUninitialized", err)
	}
	if _, err := repo.ListQuotaConfigs(ctx, "srv-1", false); !errors.Is(err, ErrTrialHoldUninitialized) {
		t.Fatalf("ListQuotaConfigs under uninitialized freeze = %v, want ErrTrialHoldUninitialized", err)
	}
	if _, err := repo.ListLeaseSlots(ctx, "srv-1", false); !errors.Is(err, ErrTrialHoldUninitialized) {
		t.Fatalf("ListLeaseSlots under uninitialized freeze = %v, want ErrTrialHoldUninitialized", err)
	}
	if err := repo.UpsertQuotaConfig(ctx, QuotaConfigRecord{ServerID: "srv-1", TargetKind: "provider", TargetID: "p1", Source: "deepseek"}); !errors.Is(err, ErrWriteFrozen) {
		t.Fatalf("UpsertQuotaConfig under freeze = %v, want ErrWriteFrozen", err)
	}

	// 解除写冻结并迁移建表后，所有读写恢复正常。
	middleware.ReleaseProcessStartupWriteFreeze()
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1 after release = %v", err)
	}
	ready, err := repo.SchemaReady(ctx)
	if err != nil || !ready {
		t.Fatalf("SchemaReady after migrate = (%v, %v), want (true, nil)", ready, err)
	}

	// 即使表已建好，再次进入 Trial Hold 时，只读仍可读，写入仍受 ErrWriteFrozen 拦截。
	middleware.EngageProcessTrialHold()
	defer middleware.ReleaseProcessTrialHold()
	if snaps, err := repo.ListQuotaSnapshots(ctx, "srv-1", nil); err != nil || len(snaps) != 0 {
		t.Fatalf("ListQuotaSnapshots after migrate under hold = (%d, %v), want (0, nil)", len(snaps), err)
	}
	if err := repo.UpsertQuotaConfig(ctx, QuotaConfigRecord{ServerID: "srv-1", TargetKind: "provider", TargetID: "p1", Source: "deepseek"}); !errors.Is(err, ErrWriteFrozen) {
		t.Fatalf("UpsertQuotaConfig under trial hold = %v, want ErrWriteFrozen", err)
	}
}

func TestRepositorySnapshotPreserveLastSuccessAndLeaseOutboxMonotonicity(t *testing.T) {
	db := openMemoryDB(t, true)
	repo := New(db)
	ctx := context.Background()

	// 1. 写入一次成功快照，再模拟失败更新（preserveSuccess=true）：必须保留上次成功内容且 stale=true、计数归零。
	if err := repo.UpsertQuotaSnapshot(ctx, QuotaSnapshotRecord{
		ServerID:             "srv-1",
		TargetKind:           "provider",
		TargetID:             "p-deepseek",
		BindingRev:           "rev-1",
		Source:               "deepseek",
		LastSuccessJSON:      `{"metrics":[{"key":"balance.CNY","remaining":"42.50"}]}`,
		LastSuccessAtMS:      1000,
		LastAttemptStatus:    "ok",
		LastAttemptAtMS:      1000,
		ConsecutiveExhausted: 1,
		ObservationSeq:       1,
		Stale:                false,
	}, false); err != nil {
		t.Fatalf("UpsertQuotaSnapshot(success) = %v", err)
	}

	if err := repo.UpsertQuotaSnapshot(ctx, QuotaSnapshotRecord{
		ServerID:             "srv-1",
		TargetKind:           "provider",
		TargetID:             "p-deepseek",
		BindingRev:           "rev-1",
		Source:               "deepseek",
		LastAttemptStatus:    "error",
		LastAttemptError:     "upstream timeout",
		LastAttemptAtMS:      2000,
		ConsecutiveExhausted: 0,
		Stale:                true,
	}, true); err != nil {
		t.Fatalf("UpsertQuotaSnapshot(failure preserve) = %v", err)
	}

	got, err := repo.GetQuotaSnapshot(ctx, "srv-1", "provider", "p-deepseek", "rev-1", "deepseek", "", "", "")
	if err != nil {
		t.Fatalf("GetQuotaSnapshot = %v", err)
	}
	if !got.Stale || got.LastSuccessAtMS != 1000 || got.LastSuccessJSON == "" || got.ConsecutiveExhausted != 0 {
		t.Fatalf("expected preserved last success with stale=true and reset consecutive count, got %+v", got)
	}

	// 2. Lease Slot + Outbox 原子单调递增并自动取消同槽未发旧条目。
	slot1, box1, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, LeaseSlotRecord{
		ServerID:     "srv-1",
		SlotID:       "slot-abc",
		BootID:       "boot-1",
		TargetKind:   "provider",
		TargetID:     "p-deepseek",
		BindingRev:   "rev-1",
		Source:       "deepseek",
		Reason:       "quota_exhausted",
		ConstraintID: "balance.CNY",
		Action:       "cooldown",
		DesiredState: LeaseStateActive,
		WriterEpoch:  5,
	}, OutboxOpPut, func(rev uint64) (string, error) { return `{"op":"put"}`, nil }, 3000)
	if err != nil {
		t.Fatalf("AdvanceLeaseSlotAndEnqueueOutbox(1) = %v", err)
	}
	if slot1.MaxRevision != 1 || box1.Revision != 1 {
		t.Fatalf("expected revision 1, got slot=%d box=%d", slot1.MaxRevision, box1.Revision)
	}

	slot2, box2, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, LeaseSlotRecord{
		ServerID:     "srv-1",
		SlotID:       "slot-abc",
		BootID:       "boot-1",
		TargetKind:   "provider",
		TargetID:     "p-deepseek",
		BindingRev:   "rev-1",
		Source:       "deepseek",
		Reason:       "quota_recovered",
		ConstraintID: "balance.CNY",
		Action:       "cooldown",
		DesiredState: LeaseStateRevoked,
		WriterEpoch:  5,
	}, OutboxOpDelete, func(rev uint64) (string, error) { return `{"op":"delete"}`, nil }, 4000)
	if err != nil {
		t.Fatalf("AdvanceLeaseSlotAndEnqueueOutbox(2) = %v", err)
	}
	if slot2.MaxRevision != 2 || box2.Revision != 2 {
		t.Fatalf("expected monotonic revision 2, got slot=%d box=%d", slot2.MaxRevision, box2.Revision)
	}

	pending, err := repo.ListPendingOutbox(ctx, "srv-1", 5000, 10)
	if err != nil {
		t.Fatalf("ListPendingOutbox = %v", err)
	}
	if len(pending) != 1 || pending[0].Revision != 2 || pending[0].Op != OutboxOpDelete {
		t.Fatalf("expected only latest revision 2 DELETE pending (older PUT cancelled), got %+v", pending)
	}

	// 3. ControlEpoch + SecretMeta + AuditEvent 基础往返。
	rev1, err := repo.BumpPolicyRev(ctx, "inst-1", "conn-1", "srv-1", "boot-1", 1, 5000)
	if err != nil || rev1 != 1 {
		t.Fatalf("BumpPolicyRev(1) = (%d, %v)", rev1, err)
	}
	rev2, err := repo.BumpPolicyRev(ctx, "inst-1", "conn-1", "srv-1", "boot-1", 1, 5001)
	if err != nil || rev2 != 2 {
		t.Fatalf("BumpPolicyRev(2) = (%d, %v)", rev2, err)
	}
	if err := repo.UpsertSecretRef(ctx, SecretRefRecord{
		SecretRefID: "sec-1",
		ServerID:    "srv-1",
		TargetID:    "p-openrouter",
		Source:      "openrouter-account",
		KeyVersion:  1,
		Ciphertext:  "extenc:v1:abc:def",
		UpdatedAtMS: 6000,
	}); err != nil {
		t.Fatalf("UpsertSecretRef = %v", err)
	}
	meta, err := repo.GetSecretMeta(ctx, "sec-1")
	if err != nil || meta.UpdatedAtMS != 6000 || meta.Source != "openrouter-account" {
		t.Fatalf("GetSecretMeta = (%+v, %v)", meta, err)
	}
	if err := repo.InsertAuditEvent(ctx, AuditEventRecord{
		EventID:      "evt-1",
		ServerID:     "srv-1",
		Category:     "quota",
		Action:       "secret_updated",
		ActorSession: "tab-1",
		TargetID:     "p-openrouter",
		CreatedAtMS:  6001,
	}); err != nil {
		t.Fatalf("InsertAuditEvent = %v", err)
	}
	evts, err := repo.ListAuditEvents(ctx, "srv-1", 10)
	if err != nil || len(evts) != 1 || evts[0].ActorSession != "tab-1" {
		t.Fatalf("ListAuditEvents = (%+v, %v)", evts, err)
	}
}

func TestRepositoryQuotaWindowStatesAndNoLegacyCopy(t *testing.T) {
	db := openMemoryDB(t, true)
	repo := New(db)
	ctx := context.Background()

	// Seed a legacy summary snapshot with consecutive_exhausted=2 before window-state table exists.
	if err := repo.UpsertQuotaSnapshot(ctx, QuotaSnapshotRecord{
		ServerID:             "srv-1",
		TargetKind:           "provider",
		TargetID:             "p-oc",
		BindingRev:           "rev-1",
		Source:               "opencode",
		LastSuccessJSON:      `{}`,
		LastSuccessAtMS:      1000,
		LastAttemptStatus:    "ok",
		LastAttemptAtMS:      1000,
		ConsecutiveExhausted: 2,
		ObservationSeq:       5,
		UpdatedAtMS:          1000,
	}, false); err != nil {
		t.Fatalf("UpsertQuotaSnapshot: %v", err)
	}

	// Read-only queries before table creation (even under Trial Hold) must return ErrNotFound/empty without SQL errors.
	middleware.EngageProcessTrialHold()
	if _, err := repo.GetQuotaWindowState(ctx, "srv-1", "provider", "p-oc", "rev-1", "opencode", "short", "*"); !errors.Is(err, ErrNotFound) {
		middleware.ReleaseProcessTrialHold()
		t.Fatalf("GetQuotaWindowState before table creation = %v, want ErrNotFound", err)
	}
	if list, err := repo.ListQuotaWindowStates(ctx, "srv-1", "provider", "p-oc", "rev-1", "opencode"); err != nil || len(list) != 0 {
		middleware.ReleaseProcessTrialHold()
		t.Fatalf("ListQuotaWindowStates before table creation = (%d, %v), want (0, nil)", len(list), err)
	}
	if err := repo.UpsertQuotaWindowState(ctx, QuotaWindowStateRecord{
		ServerID: "srv-1", TargetKind: "provider", TargetID: "p-oc", BindingRev: "rev-1",
		Source: "opencode", ConstraintID: "short", ModelScope: "*", ConsecutiveExhausted: 1, UpdatedAtMS: 2000,
	}); !errors.Is(err, ErrWriteFrozen) {
		middleware.ReleaseProcessTrialHold()
		t.Fatalf("UpsertQuotaWindowState under trial hold = %v, want ErrWriteFrozen", err)
	}
	middleware.ReleaseProcessTrialHold()

	// Without legacy table DDL, UpsertQuotaWindowState must fail without lazily creating any table.
	if err := repo.UpsertQuotaWindowState(ctx, QuotaWindowStateRecord{
		ServerID: "srv-1", TargetKind: "provider", TargetID: "p-oc", BindingRev: "rev-1",
		Source: "opencode", ConstraintID: "window.5h", ModelScope: "gpt-4",
		ConsecutiveExhausted: 1, ObservationSeq: 1, LastObservedAtMS: 2000,
		LastVerdict: "exhausted", LastResetAtMS: 9000, PolicyRev: 1, UpdatedAtMS: 2000,
	}); !errors.Is(err, ErrLegacyWindowStateTableMissing) {
		t.Fatalf("UpsertQuotaWindowState without legacy table = %v, want ErrLegacyWindowStateTableMissing", err)
	}
	// Simulate a pre-Wave-3 DB that already carries the legacy table for historical reads.
	if _, err := db.Exec(`
		CREATE TABLE ext_cpa_provider_quota_window_states (
			server_id TEXT NOT NULL,
			target_kind TEXT NOT NULL,
			target_id TEXT NOT NULL,
			binding_rev TEXT NOT NULL,
			source TEXT NOT NULL,
			constraint_id TEXT NOT NULL,
			model_scope TEXT NOT NULL,
			consecutive_exhausted INTEGER NOT NULL DEFAULT 0,
			observation_seq INTEGER NOT NULL DEFAULT 0,
			last_observed_at_ms INTEGER NOT NULL DEFAULT 0,
			last_verdict TEXT NOT NULL DEFAULT '',
			last_reset_at_ms INTEGER NOT NULL DEFAULT 0,
			policy_rev INTEGER NOT NULL DEFAULT 0,
			updated_at_ms INTEGER NOT NULL,
			PRIMARY KEY (server_id, target_kind, target_id, binding_rev, source, constraint_id, model_scope)
		);`); err != nil {
		t.Fatalf("create simulated legacy table: %v", err)
	}
	repo.ResetSchemaReadyCache()
	if err := repo.UpsertQuotaWindowState(ctx, QuotaWindowStateRecord{
		ServerID: "srv-1", TargetKind: "provider", TargetID: "p-oc", BindingRev: "rev-1",
		Source: "opencode", ConstraintID: "window.5h", ModelScope: "gpt-4",
		ConsecutiveExhausted: 1, ObservationSeq: 1, LastObservedAtMS: 2000,
		LastVerdict: "exhausted", LastResetAtMS: 9000, PolicyRev: 1, UpdatedAtMS: 2000,
	}); err != nil {
		t.Fatalf("UpsertQuotaWindowState(gpt-4): %v", err)
	}
	if err := repo.UpsertQuotaWindowState(ctx, QuotaWindowStateRecord{
		ServerID: "srv-1", TargetKind: "provider", TargetID: "p-oc", BindingRev: "rev-1",
		Source: "opencode", ConstraintID: "window.5h", ModelScope: "claude-3",
		ConsecutiveExhausted: 2, ObservationSeq: 2, LastObservedAtMS: 2500,
		LastVerdict: "exhausted", LastResetAtMS: 9500, PolicyRev: 1, UpdatedAtMS: 2500,
	}); err != nil {
		t.Fatalf("UpsertQuotaWindowState(claude-3): %v", err)
	}

	// Verify sibling scopes are independent and untouched when resetting only one scope.
	if err := repo.ResetQuotaWindowState(ctx, "srv-1", "provider", "p-oc", "rev-1", "opencode", "window.5h", "gpt-4", 3000); err != nil {
		t.Fatalf("ResetQuotaWindowState: %v", err)
	}
	gpt4, err := repo.GetQuotaWindowState(ctx, "srv-1", "provider", "p-oc", "rev-1", "opencode", "window.5h", "gpt-4")
	if err != nil || gpt4.ConsecutiveExhausted != 0 || gpt4.ObservationSeq != 1 {
		t.Fatalf("gpt-4 after single reset = (%+v, %v)", gpt4, err)
	}
	claude3, err := repo.GetQuotaWindowState(ctx, "srv-1", "provider", "p-oc", "rev-1", "opencode", "window.5h", "claude-3")
	if err != nil || claude3.ConsecutiveExhausted != 2 || claude3.ObservationSeq != 2 {
		t.Fatalf("claude-3 must remain untouched after gpt-4 reset, got (%+v, %v)", claude3, err)
	}

	// Reset for target resets all windows of that target/source without touching other targets.
	if err := repo.UpsertQuotaWindowState(ctx, QuotaWindowStateRecord{
		ServerID: "srv-1", TargetKind: "provider", TargetID: "p-other", BindingRev: "rev-1",
		Source: "opencode", ConstraintID: "window.5h", ModelScope: "",
		ConsecutiveExhausted: 1, ObservationSeq: 1, LastObservedAtMS: 2000, UpdatedAtMS: 2000,
	}); err != nil {
		t.Fatalf("UpsertQuotaWindowState(other): %v", err)
	}
	if _, err := repo.ResetQuotaWindowStatesForTarget(ctx, "srv-1", "provider", "p-oc", "rev-1", "opencode", 4000); err != nil {
		t.Fatalf("ResetQuotaWindowStatesForTarget: %v", err)
	}
	claude3After, _ := repo.GetQuotaWindowState(ctx, "srv-1", "provider", "p-oc", "rev-1", "opencode", "window.5h", "claude-3")
	if claude3After.ConsecutiveExhausted != 0 {
		t.Fatalf("expected claude-3 reset to 0, got %+v", claude3After)
	}
	otherAfter, _ := repo.GetQuotaWindowState(ctx, "srv-1", "provider", "p-other", "rev-1", "opencode", "window.5h", "*")
	if otherAfter.ConsecutiveExhausted != 1 {
		t.Fatalf("other target window must remain untouched, got %+v", otherAfter)
	}
}

func TestRepositoryAckOutboxAndSyncSlotIfCurrentAndStaleCleanup(t *testing.T) {
	db := openMemoryDB(t, true)
	repo := New(db)
	ctx := context.Background()

	// Enqueue PUT rev 1 then DELETE rev 2 on the same slot.
	_, box1, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, LeaseSlotRecord{
		ServerID: "srv-1", SlotID: "slot-1", BootID: "boot-1", TargetKind: "provider", TargetID: "p-ds",
		BindingRev: "rev-1", Source: "deepseek", Reason: "exhausted", ConstraintID: "balance.CNY",
		Action: "cooldown", DesiredState: LeaseStateActive, WriterEpoch: 7, PolicyDeadlineMS: 20_000, LeaseExpiresAtMS: 20_000,
	}, OutboxOpPut, func(uint64) (string, error) { return `{"revision":1,"policy_deadline_unix_ms":20000}`, nil }, 1000)
	if err != nil {
		t.Fatalf("enqueue rev 1: %v", err)
	}
	_, box2, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, LeaseSlotRecord{
		ServerID: "srv-1", SlotID: "slot-1", BootID: "boot-1", TargetKind: "provider", TargetID: "p-ds",
		BindingRev: "rev-1", Source: "deepseek", Reason: "exhausted", ConstraintID: "balance.CNY",
		Action: "cooldown", DesiredState: LeaseStateRevoked, WriterEpoch: 7,
	}, OutboxOpDelete, func(uint64) (string, error) { return `{"revision":2}`, nil }, 2000)
	if err != nil {
		t.Fatalf("enqueue rev 2: %v", err)
	}

	// Attempting to mark cancelled rev 1 back to pending (e.g. from late 503) must NOT resurrect it.
	if err := repo.MarkOutboxStatus(ctx, box1.ServerID, box1.BootID, box1.SlotID, box1.WriterEpoch, box1.Revision,
		OutboxStatusPending, "HTTP 503", 1, 3000, 0, 2500); err != nil {
		t.Fatalf("MarkOutboxStatus(pending on cancelled): %v", err)
	}
	gotBox1, _ := repo.GetOutboxRecord(ctx, box1.ServerID, box1.BootID, box1.SlotID, box1.WriterEpoch, box1.Revision)
	if gotBox1.Status != OutboxStatusCancelled {
		t.Fatalf("cancelled rev 1 must not be resurrected to pending, got %q", gotBox1.Status)
	}

	// Ack rev 2 DELETE -> updates slot to revoked.
	updated, err := repo.AckOutboxAndSyncSlotIfCurrent(ctx, box2, OutboxStatusAcked, "", 1, 3000, &LeaseSlotSyncUpdate{
		ExpectedDesiredState: LeaseStateRevoked,
		NewDesiredState:      LeaseStateRevoked,
		LeaseExpiresAtMS:     0,
	}, 3000)
	if err != nil || !updated {
		t.Fatalf("AckOutboxAndSyncSlotIfCurrent(rev 2) = (%v, %v), want (true, nil)", updated, err)
	}

	// Duplicate ack on rev 2 must be an idempotent no-op.
	dupUpdated, err := repo.AckOutboxAndSyncSlotIfCurrent(ctx, box2, OutboxStatusAcked, "", 2, 3100, &LeaseSlotSyncUpdate{
		ExpectedDesiredState: LeaseStateRevoked,
		NewDesiredState:      LeaseStateRevoked,
	}, 3100)
	if err != nil || dupUpdated {
		t.Fatalf("duplicate ack on rev 2 = (%v, %v), want (false, nil)", dupUpdated, err)
	}

	// Late PUT rev 1 ack records outbox history but must NOT regress rev 2 revoked slot.
	staleUpdated, err := repo.AckOutboxAndSyncSlotIfCurrent(ctx, box1, OutboxStatusAcked, "", 1, 3200, &LeaseSlotSyncUpdate{
		ExpectedDesiredState: LeaseStateActive,
		NewDesiredState:      LeaseStateActive,
		LeaseExpiresAtMS:     20_000,
	}, 3200)
	if err != nil || staleUpdated {
		t.Fatalf("stale PUT rev 1 ack = (%v, %v), want (false, nil)", staleUpdated, err)
	}
	slot, _ := repo.GetLeaseSlot(ctx, "srv-1", "slot-1")
	if slot.MaxRevision != 2 || slot.DesiredState != LeaseStateRevoked || slot.LeaseExpiresAtMS != 0 {
		t.Fatalf("slot regressed after stale PUT ack: %+v", slot)
	}
	gotBox1After, _ := repo.GetOutboxRecord(ctx, box1.ServerID, box1.BootID, box1.SlotID, box1.WriterEpoch, box1.Revision)
	if gotBox1After.Status != OutboxStatusAcked {
		t.Fatalf("stale PUT outbox history should record acked, got %q", gotBox1After.Status)
	}

	// Enqueue PUT rev 3, ack it, then verify late DELETE rev 2 (even with wrong epoch/boot or old rev) cannot regress it.
	_, box3, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, LeaseSlotRecord{
		ServerID: "srv-1", SlotID: "slot-1", BootID: "boot-1", TargetKind: "provider", TargetID: "p-ds",
		BindingRev: "rev-1", Source: "deepseek", Reason: "exhausted", ConstraintID: "balance.CNY",
		Action: "cooldown", DesiredState: LeaseStateActive, WriterEpoch: 7, PolicyDeadlineMS: 50_000, LeaseExpiresAtMS: 50_000,
	}, OutboxOpPut, func(uint64) (string, error) { return `{"revision":3,"policy_deadline_unix_ms":50000}`, nil }, 4000)
	if err != nil {
		t.Fatalf("enqueue rev 3: %v", err)
	}
	if _, err := repo.AckOutboxAndSyncSlotIfCurrent(ctx, box3, OutboxStatusAcked, "", 1, 4100, &LeaseSlotSyncUpdate{
		ExpectedDesiredState: LeaseStateActive,
		NewDesiredState:      LeaseStateActive,
		LeaseExpiresAtMS:     50_000,
	}, 4100); err != nil {
		t.Fatalf("ack rev 3: %v", err)
	}
	// CancelStalePendingOutboxPutIfCurrent on an already-acked PUT must not touch it.
	if cancelled, err := repo.CancelStalePendingOutboxPutIfCurrent(ctx, box3, "expired", 60_000); err != nil || cancelled {
		t.Fatalf("CancelStalePendingOutboxPutIfCurrent(acked) = (%v, %v), want (false, nil)", cancelled, err)
	}
}

func TestRepositorySaveQuotaConfigAndDisableOthers(t *testing.T) {
	db := openMemoryDB(t, true)
	repo := New(db)
	ctx := context.Background()

	// Seed two scopes on the same target and a pending PUT for deepseek.
	if err := repo.UpsertQuotaConfig(ctx, QuotaConfigRecord{
		ServerID: "srv-1", TargetKind: "provider", TargetID: "p-ds", Source: "deepseek", ScopeKey: DefaultScopeKey,
		Enabled: true, PollIntervalSec: 60, AutoAction: "cooldown", PolicyRev: 1, UpdatedAtMS: 1000,
	}); err != nil {
		t.Fatalf("UpsertQuotaConfig(deepseek): %v", err)
	}
	if err := repo.UpsertQuotaConfig(ctx, QuotaConfigRecord{
		ServerID: "srv-1", TargetKind: "provider", TargetID: "p-ds", Source: "openrouter", ScopeKey: "scope-b",
		Enabled: true, PollIntervalSec: 60, AutoAction: "cooldown", PolicyRev: 1, UpdatedAtMS: 1000,
	}); err != nil {
		t.Fatalf("UpsertQuotaConfig(scope-b): %v", err)
	}
	_, _, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, LeaseSlotRecord{
		ServerID: "srv-1", SlotID: "slot-ds", BootID: "boot-1", TargetKind: "provider", TargetID: "p-ds",
		BindingRev: "rev-1", Source: "deepseek", Reason: "exhausted", ConstraintID: "balance.CNY",
		Action: "cooldown", DesiredState: LeaseStateActive, WriterEpoch: 1, PolicyDeadlineMS: 50_000, LeaseExpiresAtMS: 50_000,
	}, OutboxOpPut, func(uint64) (string, error) { return `{"policy_deadline_unix_ms":50000}`, nil }, 1000)
	if err != nil {
		t.Fatalf("enqueue deepseek put: %v", err)
	}

	disabled, cancelled, err := repo.SaveQuotaConfigAndDisableOthers(
		ctx,
		QuotaConfigRecord{
			ServerID: "srv-1", TargetKind: "provider", TargetID: "p-ds", Source: "disabled", ScopeKey: DefaultScopeKey,
			Enabled: false, PollIntervalSec: 60, AutoAction: "none", PolicyRev: 2, UpdatedAtMS: 2000,
		},
		[]QuotaConfigDisableKey{{TargetKind: "provider", TargetID: "p-ds", Source: "deepseek", ScopeKey: DefaultScopeKey}},
		[]string{"deepseek"},
		2000,
	)
	if err != nil {
		t.Fatalf("SaveQuotaConfigAndDisableOthers: %v", err)
	}
	if len(disabled) != 1 || disabled[0].Source != "deepseek" || disabled[0].Enabled || disabled[0].AutoAction != "none" || cancelled != 1 {
		t.Fatalf("unexpected disable result: disabled=%+v cancelled=%d", disabled, cancelled)
	}

	// Separate scope-b must remain untouched, and ListQuotaConfigsByTarget returns all 3 rows for p-ds.
	allTargetRows, err := repo.ListQuotaConfigsByTarget(ctx, "srv-1", "provider", "p-ds")
	if err != nil || len(allTargetRows) != 3 {
		t.Fatalf("ListQuotaConfigsByTarget = (%d, %v), want 3", len(allTargetRows), err)
	}
	scopeB, err := repo.GetQuotaConfig(ctx, "srv-1", "provider", "p-ds", "openrouter", "scope-b")
	if err != nil || !scopeB.Enabled || scopeB.AutoAction != "cooldown" {
		t.Fatalf("independent scope-b must remain enabled, got (%+v, %v)", scopeB, err)
	}
	pending, _ := repo.ListPendingOutbox(ctx, "srv-1", 5000, 10)
	if len(pending) != 0 {
		t.Fatalf("pending deepseek PUT should have been cancelled atomically, got %+v", pending)
	}
}
