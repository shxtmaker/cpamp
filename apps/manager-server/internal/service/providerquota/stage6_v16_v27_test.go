package providerquota

import (
	"context"
	"encoding/json"
	"errors"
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

func TestStage6_V16_OutOfOrderMissingTimestampStaleJobIncompletePageAnd429Backoff(t *testing.T) {
	ctx := context.Background()

	t.Run("out-of-order observed_at_ms and missing observed_at+sample_id are display-only with zero PUT", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

		srcID := "test-v16-sub"
		sub := &staticDirectSubProvider{id: srcID}
		RegisterSubscriptionProvider(sub)
		defer UnregisterSubscriptionProvider(srcID)

		var puts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-v16a")
			switch {
			case r.URL.Path == cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-v16a", IdentityPersisted: true, BootID: "boot-v16a", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
				})
			case r.URL.Path == cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-v16a", BootID: "boot-v16a", WriterID: "w", WriterEpoch: 1,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/") && r.Method == http.MethodPut:
				puts.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"active":true,"ttl_seconds":120}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "w", NowFunc: clk.Now})

		if _, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
			TargetKind: "auth", TargetID: "a-v16", Source: srcID,
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
			Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 2},
		}, "tab"); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}

		rem0 := "0"
		exhaustedMetrics := []QuotaMetricItem{
			{Key: "credits.primary", Kind: KindCredits, Pool: PoolPrimary, Unit: "credits", Remaining: &rem0, Status: MetricStatusExhausted},
		}

		// (a) Missing BOTH observed_at_ms AND sample_id -> display-only, 0 streak advance, 0 PUT even across 3 samples.
		sub.result = FetchResult{
			ObservedAtMS: 0, SampleID: "", Complete: true, Metrics: exhaustedMetrics,
		}
		for i := 0; i < 3; i++ {
			snap, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "auth", TargetID: "a-v16", BindingRev: "rev-1", Source: srcID, BypassThrottle: true})
			if err != nil || snap.Status != SnapshotStatusOK {
				t.Fatalf("unidentifiable sample %d = (%+v, %v), want display-only OK", i+1, snap, err)
			}
			clk.Advance(10 * time.Second)
		}
		if puts.Load() != 0 {
			t.Fatalf("unidentifiable samples (missing observed_at and sample_id) emitted %d PUTs, want 0", puts.Load())
		}
		heads, _ := repo.ListEvidenceHeads(ctx, "srv-v16a", "boot-v16a", "")
		for _, h := range heads {
			if h.Streak != 0 {
				t.Fatalf("unidentifiable samples must not advance streak, got %+v", h)
			}
		}

		// (b) First valid timestamped exhausted sample at t=1000s -> streak=1, 0 PUT.
		t1 := clk.Now().UnixMilli()
		sub.result = FetchResult{
			ObservedAtMS: t1, SampleID: "job-t1", Complete: true, Metrics: exhaustedMetrics,
		}
		if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "auth", TargetID: "a-v16", BindingRev: "rev-1", Source: srcID, BypassThrottle: true}); err != nil {
			t.Fatalf("t1 sample: %v", err)
		}
		if puts.Load() != 0 {
			t.Fatalf("single exhausted sample emitted %d PUTs, want 0", puts.Load())
		}

		// Out-of-order older observed_at_ms (t1 - 30s) arriving AFTER t1 -> ignored, streak stays 1, observed_ms stays t1, 0 PUT.
		clk.Advance(15 * time.Second)
		sub.result = FetchResult{
			ObservedAtMS: t1 - 30_000, SampleID: "job-older", Complete: true, Metrics: exhaustedMetrics,
		}
		if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "auth", TargetID: "a-v16", BindingRev: "rev-1", Source: srcID, BypassThrottle: true}); err != nil {
			t.Fatalf("out-of-order older sample: %v", err)
		}
		if puts.Load() != 0 {
			t.Fatalf("out-of-order older sample emitted %d PUTs, want 0", puts.Load())
		}
		heads, _ = repo.ListEvidenceHeads(ctx, "srv-v16a", "boot-v16a", "")
		if len(heads) != 1 || heads[0].ObservedMS != t1 || heads[0].Streak != 1 {
			t.Fatalf("out-of-order sample regressed or advanced head: %+v (want observed=%d streak=1)", heads, t1)
		}
	})

	t.Run("stale async polling job_id, incomplete page, and single sample after 429 backoff emit zero PUT", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

		var (
			mu         sync.Mutex
			mode       = "stale_job"
			readCalls  atomic.Int32
			putCalls   atomic.Int32
			rem0       = "0"
			remHealthy = "50.00"
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-v16b")
			switch {
			case r.URL.Path == cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-v16b", IdentityPersisted: true, BootID: "boot-v16b", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
				})
			case r.URL.Path == "/v8/management/routing/targets":
				_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
					ServerID: "srv-v16b", BootID: "boot-v16b", AppliedRev: 1,
					Targets: []cpaext.RoutingTargetDTO{{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-ds", Available: true}},
				})
			case r.URL.Path == cpaQuotaReadPath && r.Method == http.MethodPost:
				readCalls.Add(1)
				mu.Lock()
				curMode := mode
				mu.Unlock()
				switch curMode {
				case "stale_job":
					w.WriteHeader(http.StatusAccepted)
					_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
						JobID: "job-current-2", Status: "pending", ServerID: "srv-v16b", BootID: "boot-v16b",
						Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-ds",
					})
				case "incomplete_page":
					_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
						JobID: "job-inc", Status: "ok", ServerID: "srv-v16b", BootID: "boot-v16b",
						Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-ds",
						ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: false,
						Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem0, Status: MetricStatusExhausted}},
					})
				case "rate_limited_429":
					_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
						JobID: "job-429", Status: "error", ServerID: "srv-v16b", BootID: "boot-v16b",
						Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-ds",
						InnerHTTPStatus: http.StatusTooManyRequests, RetryAfterSeconds: 45,
						ErrorCode: "rate_limited", ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: false,
					})
				case "exhausted_once":
					_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
						JobID: "job-exh-1", Status: "ok", ServerID: "srv-v16b", BootID: "boot-v16b",
						Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-ds",
						ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
						Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem0, Status: MetricStatusExhausted}},
					})
				default:
					_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
						JobID: "job-ok", Status: "ok", ServerID: "srv-v16b", BootID: "boot-v16b",
						Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-ds",
						ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
						Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &remHealthy, Status: MetricStatusNormal}},
					})
				}
			case strings.HasPrefix(r.URL.Path, cpaQuotaReadPath+"/") && r.Method == http.MethodGet:
				// Return a stale/mismatched job_id from an earlier async poll.
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					JobID: "job-stale-old-1", Status: "ok", ServerID: "srv-v16b", BootID: "boot-v16b",
					Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-ds",
					ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
					Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem0, Status: MetricStatusExhausted}},
				})
			case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/") && r.Method == http.MethodPut:
				putCalls.Add(1)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "w", NowFunc: clk.Now})
		svc.fetcher.pollWait = 0 // Deterministic zero-wait polling.

		if _, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-ds", Source: SourceDeepSeek,
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
			Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 2},
		}, "tab"); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}

		// 1. Seed 1 exhausted sample first so any subsequent erroneous advance would falsely trigger PUT.
		mu.Lock()
		mode = "exhausted_once"
		mu.Unlock()
		if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
			t.Fatalf("initial exhausted sample: %v", err)
		}
		if putCalls.Load() != 0 {
			t.Fatalf("1st exhausted sample emitted %d PUTs, want 0", putCalls.Load())
		}

		// 2. Stale async polling job_id mismatch -> preserves prior display snapshot as stale with error_code=stale_async_job_id, resets streak to 0, emits 0 PUT.
		clk.Advance(10 * time.Second)
		mu.Lock()
		mode = "stale_job"
		mu.Unlock()
		staleSnap, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", Source: SourceDeepSeek, BypassThrottle: true})
		if err != nil || !staleSnap.Stale || staleSnap.Status != SnapshotStatusStale || staleSnap.ErrorCode != "stale_async_job_id" {
			t.Fatalf("stale async poll = (%+v, %v), want stale=true status=stale error_code=stale_async_job_id", staleSnap, err)
		}
		if putCalls.Load() != 0 {
			t.Fatalf("stale async poll emitted %d PUTs, want 0", putCalls.Load())
		}
		if heads, _ := repo.ListEvidenceHeads(ctx, "srv-v16b", "boot-v16b", ""); len(heads) > 0 && heads[0].Streak != 0 {
			t.Fatalf("stale async poll must reset streak to 0, got %+v", heads[0])
		}

		// 3. Incomplete page (Complete=false) -> resets streak, preserves stale display, emits 0 PUT.
		clk.Advance(10 * time.Second)
		mu.Lock()
		mode = "incomplete_page"
		mu.Unlock()
		incSnap, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", Source: SourceDeepSeek, BypassThrottle: true})
		if err != nil || !incSnap.Stale || incSnap.Status != SnapshotStatusStale {
			t.Fatalf("incomplete page = (%+v, %v), want stale display snapshot", incSnap, err)
		}
		if putCalls.Load() != 0 {
			t.Fatalf("incomplete page emitted %d PUTs, want 0", putCalls.Load())
		}

		// 4. 429 Retry-After=45s sets backoff; refreshing within 45s MUST return BackoffActiveError with 0 extra CPA calls!
		clk.Advance(10 * time.Second)
		mu.Lock()
		mode = "rate_limited_429"
		mu.Unlock()
		if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
			t.Fatalf("429 sample: %v", err)
		}
		callsAfter429 := readCalls.Load()

		clk.Advance(20 * time.Second) // Still inside 45s Retry-After window.
		_, backoffErr := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", Source: SourceDeepSeek, BypassThrottle: true})
		var be *BackoffActiveError
		if !errors.As(backoffErr, &be) || be.RetryAfterSeconds <= 0 {
			t.Fatalf("expected BackoffActiveError during 429 window, got %v", backoffErr)
		}
		if readCalls.Load() != callsAfter429 {
			t.Fatalf("backoff bypassed: CPA read calls grew from %d to %d", callsAfter429, readCalls.Load())
		}

		// 5. After backoff expires, a SINGLE exhausted sample still obeys the default 2-sample rule -> 0 PUT!
		clk.Advance(30 * time.Second)
		mu.Lock()
		mode = "exhausted_once"
		mu.Unlock()
		if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
			t.Fatalf("post-429 single exhausted sample: %v", err)
		}
		if putCalls.Load() != 0 {
			t.Fatalf("single exhausted sample after 429 backoff emitted %d PUTs, want 0 (default requires 2)", putCalls.Load())
		}
	})
}

func TestStage6_V27_DispatchNowHTTP412HTTP429RetryAfterAndCorruptedJSONBody(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	ctx := context.Background()

	type responsePlan struct {
		code int
		hdr  http.Header
		body string
	}
	var (
		mu    sync.Mutex
		plans = map[string]responsePlan{}
		hits  = map[string]int{}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-v27x")
		if r.URL.Path == cpaext.CapabilitiesPath {
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-v27x", IdentityPersisted: true, BootID: "boot-v27x", ContractVersion: "v1",
				Capabilities: []string{cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
			return
		}
		slotID := strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/")
		mu.Lock()
		hits[slotID]++
		plan := plans[slotID]
		mu.Unlock()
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
	if _, err := auth.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	seed := func(slotID string, plan responsePlan) extquota.LeaseOutboxRecord {
		t.Helper()
		future := clk.Now().Add(10 * time.Minute).UnixMilli()
		_, box, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-v27x", SlotID: slotID, BootID: "boot-v27x",
			TargetKind: "provider", TargetID: slotID, BindingRev: "rev-1",
			ModelScope: "*", Source: SourceDeepSeek, Reason: "exhausted", ConstraintID: "balance.CNY",
			Action: AutoActionCooldown, DesiredState: extquota.LeaseStateActive,
			WriterEpoch: 3, PolicyDeadlineMS: future, LeaseExpiresAtMS: future, UpdatedAtMS: clk.Now().UnixMilli(),
		}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
			b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{
				OperationID: "op_" + slotID, TargetKind: "provider", TargetID: slotID,
				BindingRev: "rev-1", Source: SourceDeepSeek, Action: AutoActionCooldown,
				WriterEpoch: 3, Revision: rev, TTLSeconds: 300, PolicyDeadlineUnixMS: future,
				RequireAlternative: true,
			})
			return string(b), nil
		}, clk.Now().UnixMilli())
		if err != nil {
			t.Fatalf("seed %s: %v", slotID, err)
		}
		if err := repo.InsertDeliveryGuard(ctx, extquota.DeliveryGuardRecord{
			ServerID: "srv-v27x", BootID: "boot-v27x", SlotID: slotID, WriterEpoch: 3, Revision: box.Revision,
			InstallationID: "inst-1", ConnectionID: "conn-1", ConnectionEpoch: 1,
			PolicyKind: extquota.GuardPolicyKindQuota, ScopeKey: extquota.DefaultScopeKey,
			GuardState: extquota.GuardStateReady,
		}); err != nil {
			t.Fatalf("insert guard %s: %v", slotID, err)
		}
		mu.Lock()
		plans[slotID] = plan
		mu.Unlock()
		return box
	}

	// 1. HTTP 412 Precondition Failed -> stops retrying immediately (dead + blocked, precondition_failed).
	box412 := seed("slot-412", responsePlan{
		code: http.StatusPreconditionFailed,
		body: `{"error":"precondition_failed","message":"stale etag"}`,
	})

	// 2. HTTP 429 with Retry-After: 45 -> stays pending + ready with next_retry_at_ms >= now + 45s.
	hdr429 := http.Header{}
	hdr429.Set("Retry-After", "45")
	box429 := seed("slot-429", responsePlan{
		code: http.StatusTooManyRequests,
		hdr:  hdr429,
		body: `{"error":"rate_limited"}`,
	})

	// 3. HTTP 200 with corrupted/truncated JSON body -> NOT falsely acked; held pending + blocked (invalid_ack_body) for reconcile.
	boxCorrupt := seed("slot-corrupt-200", responsePlan{
		code: http.StatusOK,
		body: `{"active":true,"ttl_seconds":`, // truncated JSON
	})

	dispatchStartMS := clk.Now().UnixMilli()
	acked, err := worker.DispatchNow(ctx, "srv-v27x", "boot-v27x")
	if err != nil {
		t.Fatalf("DispatchNow(1): %v", err)
	}
	if acked != 0 {
		t.Fatalf("none of 412/429/corrupt-200 should count as acked, got %d", acked)
	}

	// Verify 412 classification.
	got412, _ := repo.GetOutboxRecord(ctx, box412.ServerID, box412.BootID, box412.SlotID, box412.WriterEpoch, box412.Revision)
	guard412, _ := repo.GetDeliveryGuard(ctx, box412.ServerID, box412.BootID, box412.SlotID, box412.WriterEpoch, box412.Revision)
	if got412.Status != extquota.OutboxStatusDead || guard412.GuardState != extquota.GuardStateBlocked || guard412.LastCode != "precondition_failed" {
		t.Fatalf("412 classification mismatch: box=%+v guard=%+v", got412, guard412)
	}

	// Verify 429 Retry-After scheduling with controllable clock.
	got429, _ := repo.GetOutboxRecord(ctx, box429.ServerID, box429.BootID, box429.SlotID, box429.WriterEpoch, box429.Revision)
	guard429, _ := repo.GetDeliveryGuard(ctx, box429.ServerID, box429.BootID, box429.SlotID, box429.WriterEpoch, box429.Revision)
	if got429.Status != extquota.OutboxStatusPending || guard429.GuardState != extquota.GuardStateReady || got429.NextRetryAtMS < dispatchStartMS+45_000 {
		t.Fatalf("429 Retry-After mismatch: box=%+v guard=%+v want next_retry>=%d", got429, guard429, dispatchStartMS+45_000)
	}

	// Advancing only 20s must NOT retry the 429 item yet.
	clk.Advance(20 * time.Second)
	_, _ = worker.DispatchNow(ctx, "srv-v27x", "boot-v27x")
	mu.Lock()
	hitsBeforeWindow := hits["slot-429"]
	mu.Unlock()
	if hitsBeforeWindow != 1 {
		t.Fatalf("slot-429 retried before Retry-After elapsed: hits=%d, want 1", hitsBeforeWindow)
	}

	// Advancing past Retry-After + jitter and switching CPA to 200 succeeds cleanly.
	mu.Lock()
	plans["slot-429"] = responsePlan{code: http.StatusOK, body: `{"active":true,"ttl_seconds":120}`}
	mu.Unlock()
	clk.Advance(45 * time.Second)
	acked2, err := worker.DispatchNow(ctx, "srv-v27x", "boot-v27x")
	if err != nil || acked2 != 1 {
		t.Fatalf("slot-429 retry after Retry-After = (%d, %v), want (1, nil)", acked2, err)
	}

	// Verify corrupted 200 JSON body was NOT falsely marked acked and stays pending+blocked for reconciliation.
	gotCorrupt, _ := repo.GetOutboxRecord(ctx, boxCorrupt.ServerID, boxCorrupt.BootID, boxCorrupt.SlotID, boxCorrupt.WriterEpoch, boxCorrupt.Revision)
	guardCorrupt, _ := repo.GetDeliveryGuard(ctx, boxCorrupt.ServerID, boxCorrupt.BootID, boxCorrupt.SlotID, boxCorrupt.WriterEpoch, boxCorrupt.Revision)
	if gotCorrupt.Status != extquota.OutboxStatusPending || gotCorrupt.AckedAtMS != 0 ||
		guardCorrupt.GuardState != extquota.GuardStateBlocked || guardCorrupt.LastCode != "invalid_ack_body" {
		t.Fatalf("corrupted 200 body must stay pending+blocked for reconcile (zero bogus terminal ack), got box=%+v guard=%+v", gotCorrupt, guardCorrupt)
	}
}
