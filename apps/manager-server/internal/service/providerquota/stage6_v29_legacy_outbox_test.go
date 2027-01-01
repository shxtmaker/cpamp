package providerquota

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	_ "modernc.org/sqlite"
)

func TestStage6_V29_PreWave3LegacyPendingPutQuarantinedAndDeleteIsolatedForReconcile(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()

	// 1. Create a pre-Wave-3 SQLite DB (migrated ONLY through Wave 1 + Wave 2; no ext_cpa_delivery_guards table yet).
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

	repo := extquota.New(db)
	if w3, err := repo.Wave3SchemaReady(ctx); err != nil || w3 {
		t.Fatalf("pre-Wave-3 Wave3SchemaReady = (%v, %v), want (false, nil)", w3, err)
	}

	nowMS := clk.Now().UnixMilli()
	futureMS := clk.Now().Add(10 * time.Minute).UnixMilli()

	// Seed a valid-looking pre-Wave-3 pending PUT (same boot_id, non-expired deadline, real binding_rev)
	// AND a pre-Wave-3 pending DELETE, neither of which has a delivery guard row.
	legacyPutSlot, legacyPutBox, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
		ServerID:         "srv-v29",
		SlotID:           "slot-legacy-put",
		BootID:           "boot-v29",
		TargetKind:       "provider",
		TargetID:         "p-legacy-put",
		BindingRev:       "rev-legacy-put",
		ModelScope:       "*",
		Source:           SourceDeepSeek,
		Reason:           "exhausted",
		ConstraintID:     "balance.CNY",
		Action:           AutoActionCooldown,
		DesiredState:     extquota.LeaseStateActive,
		WriterEpoch:      2,
		PolicyRev:        1,
		PolicyDeadlineMS: futureMS,
		LeaseExpiresAtMS: futureMS,
		UpdatedAtMS:      nowMS,
	}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
		b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{
			TargetKind:           "provider",
			TargetID:             "p-legacy-put",
			BindingRev:           "rev-legacy-put",
			Source:               SourceDeepSeek,
			Reason:               "exhausted",
			ConstraintID:         "balance.CNY",
			Action:               AutoActionCooldown,
			WriterEpoch:          2,
			Revision:             rev,
			TTLSeconds:           300,
			PolicyDeadlineUnixMS: futureMS,
			RequireAlternative:   true,
		})
		return string(b), nil
	}, nowMS)
	if err != nil {
		t.Fatalf("seed legacy PUT: %v", err)
	}

	_, legacyDelBox, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
		ServerID:     "srv-v29",
		SlotID:       "slot-legacy-del",
		BootID:       "boot-v29",
		TargetKind:   "provider",
		TargetID:     "p-legacy-del",
		BindingRev:   "rev-legacy-del",
		ModelScope:   "*",
		Source:       SourceDeepSeek,
		Reason:       "recovered",
		ConstraintID: "balance.CNY",
		Action:       AutoActionCooldown,
		DesiredState: extquota.LeaseStateRevoked,
		WriterEpoch:  2,
		PolicyRev:    1,
		UpdatedAtMS:  nowMS,
	}, extquota.OutboxOpDelete, func(rev uint64) (string, error) {
		return `{}`, nil
	}, nowMS)
	if err != nil {
		t.Fatalf("seed legacy DELETE: %v", err)
	}

	// 2. Migrate to Wave 3 and reset repository readiness cache.
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}
	repo.ResetSchemaReadyCache()
	if w3, err := repo.Wave3SchemaReady(ctx); err != nil || !w3 {
		t.Fatalf("post-Wave-3 Wave3SchemaReady = (%v, %v), want (true, nil)", w3, err)
	}

	// 3. Wire guarded CPA server and run both CleanupStalePendingPuts & DispatchNow.
	var (
		putCalls atomic.Int32
		delCalls atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-v29")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-v29",
				IdentityPersisted: true,
				BootID:            "boot-v29",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/") && r.Method == http.MethodPut:
			putCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"active":true,"ttl_seconds":300}`))
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/") && r.Method == http.MethodDelete:
			delCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-v29", "conn-v29", srv.URL, "secret", 1, srv.Client()).
		WithWritePolicy(cpaext.AllGuardedWritePolicy())
	worker := NewLeaseOutboxWorker(auth, repo, "writer-v29")
	worker.nowFunc = clk.Now
	if _, err := auth.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	// Running DispatchNow directly (even before startup cleanup) must quarantine the unguarded legacy PUT
	// with 0 outbound PUTs and leave the unguarded legacy DELETE untouched for standalone reconciliation.
	acked, err := worker.DispatchNow(ctx, "srv-v29", "boot-v29")
	if err != nil {
		t.Fatalf("DispatchNow: %v", err)
	}
	if acked != 0 || putCalls.Load() != 0 || delCalls.Load() != 0 {
		t.Fatalf("legacy unguarded rows must not auto-replay: acked=%d puts=%d dels=%d", acked, putCalls.Load(), delCalls.Load())
	}

	// Verify legacy PUT was quarantined (cancelled + local slot expired, requiring fresh re-sampling).
	gotPutBox, err := repo.GetOutboxRecord(ctx, legacyPutBox.ServerID, legacyPutBox.BootID, legacyPutBox.SlotID, legacyPutBox.WriterEpoch, legacyPutBox.Revision)
	if err != nil {
		t.Fatalf("GetOutboxRecord legacy PUT: %v", err)
	}
	if gotPutBox.Status != extquota.OutboxStatusCancelled || gotPutBox.LastError != "legacy_unguarded_put_quarantined" {
		t.Fatalf("legacy PUT not quarantined: %+v", gotPutBox)
	}
	gotPutSlot, err := repo.GetLeaseSlot(ctx, legacyPutSlot.ServerID, legacyPutSlot.SlotID)
	if err != nil {
		t.Fatalf("GetLeaseSlot legacy PUT: %v", err)
	}
	if gotPutSlot.DesiredState != extquota.LeaseStateExpired {
		t.Fatalf("quarantined legacy PUT slot must be expired, got %+v", gotPutSlot)
	}

	// Verify legacy DELETE remains pending (never dropped or cancelled) and is surfaced by ListLegacyUnguardedPendingDeletes + CountPendingReconcile.
	gotDelBox, err := repo.GetOutboxRecord(ctx, legacyDelBox.ServerID, legacyDelBox.BootID, legacyDelBox.SlotID, legacyDelBox.WriterEpoch, legacyDelBox.Revision)
	if err != nil {
		t.Fatalf("GetOutboxRecord legacy DELETE: %v", err)
	}
	if gotDelBox.Status != extquota.OutboxStatusPending {
		t.Fatalf("legacy DELETE must remain pending for standalone reconcile, got %+v", gotDelBox)
	}
	legacyDeletes, err := repo.ListLegacyUnguardedPendingDeletes(ctx, "srv-v29")
	if err != nil || len(legacyDeletes) != 1 || legacyDeletes[0].SlotID != "slot-legacy-del" {
		t.Fatalf("ListLegacyUnguardedPendingDeletes = (%+v, %v), want [slot-legacy-del]", legacyDeletes, err)
	}
	pendingReconcile, err := repo.CountPendingReconcile(ctx, "srv-v29")
	if err != nil || pendingReconcile != 1 {
		t.Fatalf("CountPendingReconcile = (%d, %v), want 1 (the isolated legacy DELETE)", pendingReconcile, err)
	}

	// 4. Subsequent new guarded PUT with a valid ext_cpa_delivery_guards row still dispatches cleanly!
	_, newBox, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
		ServerID:         "srv-v29",
		SlotID:           "slot-wave3-guarded",
		BootID:           "boot-v29",
		TargetKind:       "provider",
		TargetID:         "p-wave3",
		BindingRev:       "rev-wave3",
		ModelScope:       "*",
		Source:           SourceDeepSeek,
		Reason:           "exhausted",
		ConstraintID:     "balance.CNY",
		Action:           AutoActionCooldown,
		DesiredState:     extquota.LeaseStateActive,
		WriterEpoch:      3,
		PolicyRev:        2,
		PolicyDeadlineMS: futureMS,
		LeaseExpiresAtMS: futureMS,
		UpdatedAtMS:      nowMS,
	}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
		b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{
			OperationID:          "op-wave3-ok",
			TargetKind:           "provider",
			TargetID:             "p-wave3",
			BindingRev:           "rev-wave3",
			Source:               SourceDeepSeek,
			Action:               AutoActionCooldown,
			WriterEpoch:          3,
			Revision:             rev,
			TTLSeconds:           300,
			PolicyDeadlineUnixMS: futureMS,
			RequireAlternative:   true,
		})
		return string(b), nil
	}, nowMS)
	if err != nil {
		t.Fatalf("seed new guarded PUT: %v", err)
	}
	if err := repo.InsertDeliveryGuard(ctx, extquota.DeliveryGuardRecord{
		ServerID:        newBox.ServerID,
		BootID:          newBox.BootID,
		SlotID:          newBox.SlotID,
		WriterEpoch:     newBox.WriterEpoch,
		Revision:        newBox.Revision,
		InstallationID:  "inst-v29",
		ConnectionID:    "conn-v29",
		ConnectionEpoch: 1,
		ControlRev:      2,
		PolicyKind:      extquota.GuardPolicyKindQuota,
		PolicyRev:       2,
		ScopeKey:        extquota.DefaultScopeKey,
		GuardState:      extquota.GuardStateReady,
	}); err != nil {
		t.Fatalf("insert guard for new PUT: %v", err)
	}

	acked2, err := worker.DispatchNow(ctx, "srv-v29", "boot-v29")
	if err != nil || acked2 != 1 || putCalls.Load() != 1 || delCalls.Load() != 0 {
		t.Fatalf("new guarded PUT after legacy quarantine = (acked=%d, err=%v, puts=%d, dels=%d)", acked2, err, putCalls.Load(), delCalls.Load())
	}
}
