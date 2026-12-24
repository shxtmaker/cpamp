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
