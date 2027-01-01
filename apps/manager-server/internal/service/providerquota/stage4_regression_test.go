package providerquota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

func TestStage4_V11_CrossTargetFenceRecoveryOmitsExpectedWriterEpoch(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	ctx := context.Background()

	var (
		mu              sync.Mutex
		seqLog          []string
		claimExpected   []uint64
		claimOpIDs      []string
		fencedEpoch     uint64
		nextWriterEpoch uint64 = 7
		putSeen         []cpaext.RuntimeOverridePutRequestDTO
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-v11")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-v11", IdentityPersisted: true, BootID: "boot-v11", ContractVersion: "v1",
				Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
		case r.URL.Path == cpaRuntimeOverridesBasePath && r.Method == http.MethodGet:
			mu.Lock()
			fe := fencedEpoch
			seqLog = append(seqLog, "GET_OVERRIDES")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideListResponseDTO{
				ServerID: "srv-v11", BootID: "boot-v11", WriterEpoch: 7, FencedEpoch: fe, Slots: []cpaext.RuntimeOverrideSlotDTO{},
			})
		case r.URL.Path == cpaWriterClaimPath && r.Method == http.MethodPost:
			var req cpaext.WriterClaimRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			seqLog = append(seqLog, "CLAIM")
			claimExpected = append(claimExpected, req.ExpectedWriterEpoch)
			claimOpIDs = append(claimOpIDs, req.OperationID)
			ep := nextWriterEpoch
			if req.ExpectedWriterEpoch == 0 && fencedEpoch >= ep {
				ep = fencedEpoch + 1
				nextWriterEpoch = ep
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				OperationID: req.OperationID, ServerID: "srv-v11", BootID: "boot-v11",
				WriterID: req.WriterID, WriterEpoch: ep, TTLSeconds: 300,
				ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
			})
		case r.URL.Path == cpaWriterFencePath && r.Method == http.MethodPost:
			var req cpaext.WriterFenceRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			seqLog = append(seqLog, "FENCE")
			if req.MinWriterEpoch > fencedEpoch {
				fencedEpoch = req.MinWriterEpoch
			}
			fe := fencedEpoch
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
				OperationID: req.OperationID, ServerID: "srv-v11", BootID: "boot-v11",
				FencedEpoch: fe, RevokedSlots: 1, FencedAtUnixMS: clk.Now().UnixMilli(),
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/") && r.Method == http.MethodPut:
			var req cpaext.RuntimeOverridePutRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			if r.Header.Get(cpaext.HeaderGuard) != cpaext.HeaderGuardStrict {
				w.WriteHeader(http.StatusPreconditionRequired)
				return
			}
			mu.Lock()
			putSeen = append(putSeen, req)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
				OperationID: req.OperationID, SlotID: strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"),
				ServerID: "srv-v11", BootID: "boot-v11", Active: true,
				TTLSeconds: req.TTLSeconds, ExpiresAtUnixMS: clk.Now().UnixMilli() + int64(req.TTLSeconds)*1000,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "secret", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	worker := NewLeaseOutboxWorker(auth, repo, "writer-v11")
	worker.nowFunc = clk.Now
	snap, err := auth.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	// 1. Target A obtains writer_epoch=7.
	ep1, err := worker.EnsureWriterClaim(ctx, snap)
	if err != nil || ep1.WriterEpoch != 7 {
		t.Fatalf("initial claim = (%+v, %v), want writer_epoch=7", ep1, err)
	}

	// 2. Local fence on target A fences writer_epoch=7.
	fRes, err := worker.FenceAndDisable(ctx, snap, FenceRequest{
		Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-A", Reason: "disable_A",
	})
	if err != nil || fRes.PendingReconcile || fRes.FencedEpoch != 7 {
		t.Fatalf("FenceAndDisable(A) = (%+v, %v)", fRes, err)
	}

	// 3. Target B continues: must GET /runtime-overrides FIRST, then CLAIM omitting
	// expected_writer_epoch (0), receiving strictly higher writer_epoch=8 (> 7).
	_, boxB, err := worker.EnqueuePut(ctx, snap, LeasePutInput{
		InstallationID: "inst-1", ConnectionID: "conn-1", ServerID: "srv-v11", BootID: "boot-v11",
		ConnectionEpoch: 1, TargetKind: "provider", TargetID: "p-B", BindingRev: "rev-B",
		Source: SourceMoonshot, Reason: "exhausted", ConstraintID: "balance.CNY",
		Action: AutoActionCooldown, PollIntervalSec: 60, RequireAlternative: true,
	})
	if err != nil {
		t.Fatalf("EnqueuePut(B): %v", err)
	}
	if _, err := worker.WaitForCommand(ctx, commandKeyFromRecord(boxB)); err != nil {
		t.Fatalf("WaitForCommand(B): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(claimExpected) < 2 || claimExpected[1] != 0 {
		t.Fatalf("reclaim after fence MUST omit expected_writer_epoch (0), got %v", claimExpected)
	}
	if len(putSeen) != 1 || putSeen[0].WriterEpoch != 8 || putSeen[0].OperationID == "" {
		t.Fatalf("expected target B PUT with writer_epoch=8 and operation_id, got %+v", putSeen)
	}
	foundGetBeforeClaim := false
	for i := 0; i < len(seqLog)-1; i++ {
		if seqLog[i] == "FENCE" && i+2 < len(seqLog) && seqLog[i+1] == "GET_OVERRIDES" && seqLog[i+2] == "CLAIM" {
			foundGetBeforeClaim = true
		}
	}
	if !foundGetBeforeClaim {
		t.Fatalf("expected FENCE -> GET_OVERRIDES -> CLAIM order, got %v", seqLog)
	}
	if claimOpIDs[0] == "" || claimOpIDs[1] == "" {
		t.Fatalf("expected non-empty operation_ids on claims, got %v", claimOpIDs)
	}
}

func TestStage4_V13_RestartRecoveryReconcilesFenceOpsAndIsolatesOldBoot(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	ctx := context.Background()

	var replayedOps []cpaext.WriterFenceRequestDTO
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-v13")
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-v13", IdentityPersisted: true, BootID: "boot-2", ContractVersion: "v1",
				Capabilities: []string{cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
		case cpaWriterFencePath:
			var req cpaext.WriterFenceRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			replayedOps = append(replayedOps, req)
			_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
				OperationID: req.OperationID, ServerID: "srv-v13", BootID: "boot-2",
				FencedEpoch: req.MinWriterEpoch, FencedAtUnixMS: clk.Now().UnixMilli(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Seed 1 pending fence op on old boot-1, 1 pending fence op on current boot-2, and 1 on other server.
	epoch := uint64(3)
	if _, err := repo.BeginPolicyChange(ctx, extquota.BeginPolicyChangeRequest{
		InstallationID: "inst-1", ConnectionID: "conn-1", ConnectionEpoch: 1,
		ServerID: "srv-v13", BootID: "boot-1", WriterID: "w",
		CandidateFenceSources: []string{SourceDeepSeek}, FenceTargetKind: "provider", FenceTargetID: "p-old",
		FenceOpIDs: []string{"op-old-boot"}, FenceThroughOverride: &epoch, NowMS: clk.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed old boot fence op: %v", err)
	}
	clk.Advance(time.Millisecond)
	if _, err := repo.BeginPolicyChange(ctx, extquota.BeginPolicyChangeRequest{
		InstallationID: "inst-1", ConnectionID: "conn-1", ConnectionEpoch: 1,
		ServerID: "srv-v13", BootID: "boot-2", WriterID: "w",
		CandidateFenceSources: []string{SourceMoonshot}, FenceTargetKind: "provider", FenceTargetID: "p-cur",
		FenceOpIDs: []string{"op-cur-boot"}, FenceThroughOverride: &epoch, NowMS: clk.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed current boot fence op: %v", err)
	}
	clk.Advance(time.Millisecond)
	if _, err := repo.BeginPolicyChange(ctx, extquota.BeginPolicyChangeRequest{
		InstallationID: "inst-other", ConnectionID: "conn-other", ConnectionEpoch: 1,
		ServerID: "srv-other", BootID: "boot-x", WriterID: "w",
		CandidateFenceSources: []string{SourceDeepSeek}, FenceTargetKind: "provider", FenceTargetID: "p-other",
		FenceOpIDs: []string{"op-other-srv"}, FenceThroughOverride: &epoch, NowMS: clk.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed other server fence op: %v", err)
	}

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "secret", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	worker := NewLeaseOutboxWorker(auth, repo, "w")
	worker.nowFunc = clk.Now
	snap, _ := auth.Snapshot(ctx)

	n, err := worker.ReconcileFenceOps(ctx, snap)
	if err != nil || n != 2 {
		t.Fatalf("ReconcileFenceOps = (%d, %v), want (2, nil)", n, err)
	}
	if len(replayedOps) != 1 || replayedOps[0].OperationID != "op-cur-boot" || replayedOps[0].MinWriterEpoch != 3 {
		t.Fatalf("expected ONLY op-cur-boot replayed to boot-2, got %+v", replayedOps)
	}
	oldOp, _ := repo.GetFenceOp(ctx, "op-old-boot")
	if oldOp.State != extquota.FenceOpStateReleased || oldOp.LastCode != "boot_id_mismatch" {
		t.Fatalf("old boot op must be released with boot_id_mismatch, got %+v", oldOp)
	}
	otherOp, _ := repo.GetFenceOp(ctx, "op-other-srv")
	if otherOp.State != extquota.FenceOpStatePending {
		t.Fatalf("other server op must remain isolated pending, got %+v", otherOp)
	}
}

func TestStage4_V17_EvidenceAnchoredDeadlineAndSubSecondDrop(t *testing.T) {
	nowMS := int64(1_700_000_000_000)
	// Observation 70s ago with poll_interval=60s (evidence trust = 120s) -> 50s remaining, NOT 120s!
	observed70sAgo := nowMS - 70_000
	got := ComputeEffectiveDeadlineFromEvidenceMS(60, observed70sAgo, 0, nowMS+300_000, nil, nowMS)
	want := observed70sAgo + 120_000
	if got != want {
		t.Fatalf("deadline anchored at observed_at = %d, want %d (remaining 50s)", got, want)
	}
	// Remaining < 1s -> returns 0 (drop!).
	almostExpired := nowMS - 119_500
	if got := ComputeEffectiveDeadlineFromEvidenceMS(60, almostExpired, 0, nowMS+300_000, nil, nowMS); got != 0 {
		t.Fatalf("sub-second remaining deadline must drop (0), got %d", got)
	}
	// Hard policy deadline and reset_at strictly cap result.
	resetAt := nowMS + 20_000
	if got := ComputeEffectiveDeadlineFromEvidenceMS(60, nowMS, nowMS+40_000, nowMS+300_000, &resetAt, nowMS); got != resetAt {
		t.Fatalf("expected reset_at cap %d, got %d", resetAt, got)
	}
}

type staticDirectSubProvider struct {
	id     string
	result FetchResult
}

func (p *staticDirectSubProvider) ChannelID() string { return p.id }
func (p *staticDirectSubProvider) FetchSubscriptionQuota(context.Context, SubscriptionQuotaRequest) (FetchResult, error) {
	return p.result, nil
}

func TestStage4_V15_TimestampLessDirectSourceSampleIDDedup(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

	srcID := "test-tsless-sub"
	sub := &staticDirectSubProvider{id: srcID}
	RegisterSubscriptionProvider(sub)
	defer UnregisterSubscriptionProvider(srcID)

	var puts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-v15")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-v15", IdentityPersisted: true, BootID: "boot-v15", ContractVersion: "v1",
				Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
		case r.URL.Path == cpaWriterClaimPath:
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID: "srv-v15", BootID: "boot-v15", WriterID: "w", WriterEpoch: 1,
				TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/") && r.Method == http.MethodPut:
			puts.Add(1)
			var req cpaext.RuntimeOverridePutRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
				SlotID:   strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"),
				ServerID: "srv-v15", BootID: "boot-v15", Active: true,
				TTLSeconds: req.TTLSeconds, ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "w", NowFunc: clk.Now})
	ctx := context.Background()

	_, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind: "auth", TargetID: "a-1", Source: srcID,
		Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
		Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 2},
	}, "tab")
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	rem0 := "0"
	// Sample 1 (no upstream timestamp, sample_id="s-1") -> streak=1, 0 PUTs.
	sub.result = FetchResult{
		SampleID: "s-1", ObservedAtMS: 0, Complete: true,
		Metrics: []QuotaMetricItem{{Key: "credits.primary", Kind: KindCredits, Pool: PoolPrimary, Unit: "credits", Remaining: &rem0, Status: MetricStatusExhausted}},
	}
	if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "auth", TargetID: "a-1", BindingRev: "rev-1", Source: srcID, BypassThrottle: true}); err != nil {
		t.Fatalf("sample 1: %v", err)
	}
	// Replay exact same sample_id="s-1" -> must NOT advance streak to 2 or emit PUT!
	clk.Advance(10 * time.Second)
	if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "auth", TargetID: "a-1", BindingRev: "rev-1", Source: srcID, BypassThrottle: true}); err != nil {
		t.Fatalf("duplicate sample 1: %v", err)
	}
	if puts.Load() != 0 {
		t.Fatalf("duplicate sample_id must emit 0 PUTs, got %d", puts.Load())
	}

	// Distinct sample_id="s-2" -> streak=2, atomic commit advances consumed_sample_id="s-2" and emits 1 PUT!
	clk.Advance(10 * time.Second)
	sub.result.SampleID = "s-2"
	if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "auth", TargetID: "a-1", BindingRev: "rev-1", Source: srcID, BypassThrottle: true}); err != nil {
		t.Fatalf("sample 2: %v", err)
	}
	if puts.Load() != 1 {
		t.Fatalf("expected 1 PUT after distinct sample_id s-2, got %d", puts.Load())
	}
}

func TestStage4_V25_V26_V27_BlockedHeadOfLineHTTPMatrixAndStaleClaim(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	ctx := context.Background()

	var (
		mu         sync.Mutex
		statusPlan = map[string]struct {
			code int
			hdr  http.Header
			body string
		}{}
		hits = map[string]int{}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-v25")
		if r.URL.Path == cpaext.CapabilitiesPath {
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-v25", IdentityPersisted: true, BootID: "boot-v25", ContractVersion: "v1",
				Capabilities: []string{cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
			return
		}
		if r.URL.Path == cpaWriterClaimPath {
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID: "srv-v25", BootID: "boot-v25", WriterID: "w", WriterEpoch: 5,
				TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
			})
			return
		}
		slotID := strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/")
		mu.Lock()
		hits[slotID]++
		plan, ok := statusPlan[slotID]
		mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"active":true,"ttl_seconds":120}`))
			return
		}
		for k, vs := range plan.hdr {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(plan.code)
		_, _ = w.Write([]byte(plan.body))
	}))
	defer srv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	worker := NewLeaseOutboxWorker(auth, repo, "w")
	worker.nowFunc = clk.Now
	snap, _ := auth.Snapshot(ctx)

	seedGuardedItem := func(slotID, op string, code int, body string, hdr http.Header) extquota.LeaseOutboxRecord {
		t.Helper()
		future := clk.Now().Add(5 * time.Minute).UnixMilli()
		_, box, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-v25", SlotID: slotID, BootID: "boot-v25",
			TargetKind: "provider", TargetID: slotID, BindingRev: "rev-1",
			ModelScope: "*", Source: SourceDeepSeek, Reason: "exhausted", ConstraintID: "balance.CNY",
			Action: AutoActionCooldown, DesiredState: extquota.LeaseStateActive,
			WriterEpoch: 5, PolicyDeadlineMS: future, LeaseExpiresAtMS: future, UpdatedAtMS: clk.Now().UnixMilli(),
		}, op, func(rev uint64) (string, error) {
			if op == extquota.OutboxOpDelete {
				return `{}`, nil
			}
			b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{
				OperationID: "op_" + slotID, TargetKind: "provider", TargetID: slotID,
				BindingRev: "rev-1", Source: SourceDeepSeek, Action: AutoActionCooldown,
				WriterEpoch: 5, Revision: rev, TTLSeconds: 300, PolicyDeadlineUnixMS: future,
				RequireAlternative: true,
			})
			return string(b), nil
		}, clk.Now().UnixMilli())
		if err != nil {
			t.Fatalf("seed %s: %v", slotID, err)
		}
		if err := repo.InsertDeliveryGuard(ctx, extquota.DeliveryGuardRecord{
			ServerID: "srv-v25", BootID: "boot-v25", SlotID: slotID, WriterEpoch: 5, Revision: box.Revision,
			InstallationID: "inst-1", ConnectionID: "conn-1", ConnectionEpoch: 1,
			PolicyKind: extquota.GuardPolicyKindQuota, ScopeKey: extquota.DefaultScopeKey,
			GuardState: extquota.GuardStateReady,
		}); err != nil {
			t.Fatalf("insert guard %s: %v", slotID, err)
		}
		mu.Lock()
		statusPlan[slotID] = struct {
			code int
			hdr  http.Header
			body string
		}{code: code, hdr: hdr, body: body}
		mu.Unlock()
		return box
	}

	// 1. Seed 65 permanent-failing (400/422) rows + 1 valid item -> blocked rows NEVER starve valid item!
	for i := 0; i < 65; i++ {
		st := http.StatusBadRequest
		if i%2 == 1 {
			st = http.StatusUnprocessableEntity
		}
		seedGuardedItem(fmt.Sprintf("slot-bad-%02d", i), extquota.OutboxOpPut, st, `{"error":"invalid_params"}`, nil)
	}
	goodBox := seedGuardedItem("slot-good", extquota.OutboxOpPut, http.StatusOK, `{"active":true,"ttl_seconds":120}`, nil)

	_, _ = worker.DispatchNow(ctx, "srv-v25", "boot-v25")
	acked, _ := worker.DispatchNow(ctx, "srv-v25", "boot-v25")
	if acked < 1 {
		t.Fatalf("expected valid item to be delivered after 65 blocked rows, got acked=%d", acked)
	}
	gotGood, _ := repo.GetOutboxRecord(ctx, goodBox.ServerID, goodBox.BootID, goodBox.SlotID, goodBox.WriterEpoch, goodBox.Revision)
	if gotGood.Status != extquota.OutboxStatusAcked {
		t.Fatalf("valid item starved behind blocked rows: %+v", gotGood)
	}

	// 2. DELETE 404 slot_not_found -> idempotent acked; DELETE 404 route_not_found -> NOT falsely acked (pending+blocked).
	delAbsent := seedGuardedItem("slot-del-absent", extquota.OutboxOpDelete, http.StatusNotFound, `{"error":"slot_not_found"}`, nil)
	delRoute := seedGuardedItem("slot-del-route", extquota.OutboxOpDelete, http.StatusNotFound, `404 page not found`, nil)
	_, _ = worker.DispatchNow(ctx, "srv-v25", "boot-v25")

	gotAbsent, _ := repo.GetOutboxRecord(ctx, delAbsent.ServerID, delAbsent.BootID, delAbsent.SlotID, delAbsent.WriterEpoch, delAbsent.Revision)
	if gotAbsent.Status != extquota.OutboxStatusAcked {
		t.Fatalf("DELETE 404 slot_not_found should ack idempotently, got %+v", gotAbsent)
	}
	gotRoute, _ := repo.GetOutboxRecord(ctx, delRoute.ServerID, delRoute.BootID, delRoute.SlotID, delRoute.WriterEpoch, delRoute.Revision)
	gotRouteGuard, _ := repo.GetDeliveryGuard(ctx, delRoute.ServerID, delRoute.BootID, delRoute.SlotID, delRoute.WriterEpoch, delRoute.Revision)
	if gotRoute.Status != extquota.OutboxStatusPending || gotRouteGuard.GuardState != extquota.GuardStateBlocked || gotRouteGuard.LastCode != "route_not_found" {
		t.Fatalf("DELETE 404 route_not_found must stay pending+blocked for reconcile, got box=%+v guard=%+v", gotRoute, gotRouteGuard)
	}

	// 3. 409 branching by stable code.
	cBoot := seedGuardedItem("slot-409-boot", extquota.OutboxOpPut, http.StatusConflict, `{"error":"boot_id_mismatch"}`, nil)
	cWriter := seedGuardedItem("slot-409-writer", extquota.OutboxOpPut, http.StatusConflict, `{"error":"writer_epoch_conflict"}`, nil)
	cRev := seedGuardedItem("slot-409-rev", extquota.OutboxOpPut, http.StatusConflict, `{"error":"stale_revision"}`, nil)
	_, _ = worker.DispatchNow(ctx, "srv-v25", "boot-v25")

	gBoot, _ := repo.GetOutboxRecord(ctx, cBoot.ServerID, cBoot.BootID, cBoot.SlotID, cBoot.WriterEpoch, cBoot.Revision)
	gWriter, _ := repo.GetOutboxRecord(ctx, cWriter.ServerID, cWriter.BootID, cWriter.SlotID, cWriter.WriterEpoch, cWriter.Revision)
	gRev, _ := repo.GetDeliveryGuard(ctx, cRev.ServerID, cRev.BootID, cRev.SlotID, cRev.WriterEpoch, cRev.Revision)
	if gBoot.Status != extquota.OutboxStatusCancelled {
		t.Fatalf("409 boot_id_mismatch PUT should be cancelled, got %+v", gBoot)
	}
	if gWriter.Status != extquota.OutboxStatusPending || !worker.writerReclaimPending() {
		t.Fatalf("409 writer_epoch_conflict should stay pending and trigger reclaim, got box=%+v reclaim=%v", gWriter, worker.writerReclaimPending())
	}
	if gRev.GuardState != extquota.GuardStateBlocked {
		t.Fatalf("409 stale_revision should block for reconcile, got %+v", gRev)
	}
	worker.clearWriterNeedsReclaim()

	// 4. DELETE 5xx max 5 attempts -> NEVER dropped (stays pending + blocked with delete_max_attempts_reconcile).
	del500 := seedGuardedItem("slot-del-500", extquota.OutboxOpDelete, http.StatusServiceUnavailable, `{"error":"service_unavailable"}`, nil)
	for i := 0; i < maxOutboxAttempts; i++ {
		_, _ = worker.DispatchNow(ctx, "srv-v25", "boot-v25")
		clk.Advance(200 * time.Second)
	}
	gotDel500, _ := repo.GetOutboxRecord(ctx, del500.ServerID, del500.BootID, del500.SlotID, del500.WriterEpoch, del500.Revision)
	gotDel500Guard, _ := repo.GetDeliveryGuard(ctx, del500.ServerID, del500.BootID, del500.SlotID, del500.WriterEpoch, del500.Revision)
	if gotDel500.Status != extquota.OutboxStatusPending || gotDel500Guard.GuardState != extquota.GuardStateBlocked || gotDel500Guard.LastCode != "delete_max_attempts_reconcile" {
		t.Fatalf("DELETE hitting max attempts must be kept pending+blocked for reconcile, got box=%+v guard=%+v", gotDel500, gotDel500Guard)
	}

	// 5. 401 pauses connection without killing queued item.
	authBox := seedGuardedItem("slot-401", extquota.OutboxOpPut, http.StatusUnauthorized, `{"error":"unauthorized"}`, nil)
	_, _ = worker.DispatchNow(ctx, "srv-v25", "boot-v25")
	if paused, _ := worker.IsConnectionPaused("conn-1"); !paused {
		t.Fatalf("expected conn-1 paused after HTTP 401")
	}
	gotAuth, _ := repo.GetOutboxRecord(ctx, authBox.ServerID, authBox.BootID, authBox.SlotID, authBox.WriterEpoch, authBox.Revision)
	if gotAuth.Status != extquota.OutboxStatusPending {
		t.Fatalf("401 must keep command pending, got %+v", gotAuth)
	}
	_ = snap

	// 6. Stale claim_token ack is rejected.
	staleErr := func() error {
		_, err := repo.AckDelivery(ctx, extquota.AckDeliveryRequest{
			Outbox: authBox, ClaimToken: "expired-fake-token", OutboxStatus: extquota.OutboxStatusAcked, NowMS: clk.Now().UnixMilli(),
		})
		return err
	}()
	if !errors.Is(staleErr, extquota.ErrStaleClaimToken) {
		t.Fatalf("expected ErrStaleClaimToken, got %v", staleErr)
	}
}

func TestStage4_V28_OutboxAndFenceSanitizationWithSyntheticMarkers(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	ctx := context.Background()

	const (
		markerAuthCode = "code=SYNTH_OUTBOX_CODE_111"
		markerCookie   = "Cookie: sid=SYNTH_OUTBOX_COOKIE_222"
		markerProxy    = "http://u:SYNTH_OUTBOX_PROXY_333@proxy:3128"
		markerPAT      = "pat_SYNTH_OUTBOX_444"
	)
	rawEvil := fmt.Sprintf(`{"error":{"code":"invalid_params","message":"%s %s %s %s"}}`, markerAuthCode, markerCookie, markerProxy, markerPAT)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-v28")
		w.Header().Set("X-Request-ID", "req-v28-test")
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-v28", IdentityPersisted: true, BootID: "boot-v28", ContractVersion: "v1",
				Capabilities: []string{cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
		case cpaWriterFencePath:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(rawEvil))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(rawEvil))
		}
	}))
	defer srv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	worker := NewLeaseOutboxWorker(auth, repo, "w")
	worker.nowFunc = clk.Now
	snap, _ := auth.Snapshot(ctx)

	// Seed and trigger outbox 400 failure.
	future := clk.Now().Add(5 * time.Minute).UnixMilli()
	_, box, _ := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
		ServerID: "srv-v28", SlotID: "slot-v28", BootID: "boot-v28",
		TargetKind: "provider", TargetID: "p-1", BindingRev: "rev-1",
		ModelScope: "*", Source: SourceDeepSeek, Reason: "exhausted", ConstraintID: "balance.CNY",
		Action: AutoActionCooldown, DesiredState: extquota.LeaseStateActive,
		WriterEpoch: 1, PolicyDeadlineMS: future, LeaseExpiresAtMS: future,
	}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
		b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{
			TargetKind: "provider", TargetID: "p-1", BindingRev: "rev-1", Source: SourceDeepSeek,
			WriterEpoch: 1, Revision: rev, TTLSeconds: 300, PolicyDeadlineUnixMS: future,
		})
		return string(b), nil
	}, clk.Now().UnixMilli())
	_ = repo.InsertDeliveryGuard(ctx, extquota.DeliveryGuardRecord{
		ServerID: "srv-v28", BootID: "boot-v28", SlotID: "slot-v28", WriterEpoch: 1, Revision: box.Revision,
		InstallationID: "inst-1", ConnectionID: "conn-1", ConnectionEpoch: 1,
		PolicyKind: extquota.GuardPolicyKindQuota, ScopeKey: extquota.DefaultScopeKey, GuardState: extquota.GuardStateReady,
	})
	_, _ = worker.DispatchNow(ctx, "srv-v28", "boot-v28")
	gotBox, _ := repo.GetOutboxRecord(ctx, box.ServerID, box.BootID, box.SlotID, box.WriterEpoch, box.Revision)

	// Trigger fence 503 failure.
	fRes, _ := worker.FenceAndDisable(ctx, snap, FenceRequest{RevokeAll: true})

	for _, m := range []string{markerAuthCode, markerCookie, markerProxy, markerPAT, "SYNTH_OUTBOX_"} {
		if strings.Contains(gotBox.LastError, m) {
			t.Fatalf("outbox last_error leaked marker %q: %s", m, gotBox.LastError)
		}
		if strings.Contains(fRes.ErrorMessage, m) || strings.Contains(fRes.LastCode, m) {
			t.Fatalf("fence result leaked marker %q: %+v", m, fRes)
		}
	}
	if !strings.Contains(gotBox.LastError, "req-v28-test") {
		t.Fatalf("expected safe request_id preserved in outbox last_error, got %q", gotBox.LastError)
	}
}
