package adapters

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
	_ "modernc.org/sqlite"
)

type stubSubQuotaAuthority struct {
	handler func(req cpaext.ManagementRequest) (cpaext.ManagementResponse, error)
}

func (s *stubSubQuotaAuthority) Snapshot(context.Context) (cpaext.AuthoritySnapshot, error) {
	return cpaext.AuthoritySnapshot{Supported: true, Writable: true}, nil
}
func (s *stubSubQuotaAuthority) Capabilities(context.Context) (cpaext.CapabilitiesDTO, bool, error) {
	return cpaext.CapabilitiesDTO{Capabilities: []string{cpaext.CapQuotaReadV1}}, true, nil
}
func (s *stubSubQuotaAuthority) Do(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
	return s.handler(req)
}
func (s *stubSubQuotaAuthority) WriteAllowed(context.Context) (bool, string) {
	return true, ""
}

func strPtr(v string) *string { return &v }
func i64Ptr(v int64) *int64   { return &v }

func TestRegisterAll_MountsAll8SubscriptionChannels(t *testing.T) {
	auth := &stubSubQuotaAuthority{
		handler: func(cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			return cpaext.ManagementResponse{StatusCode: http.StatusOK, Body: []byte(`{"status":"completed","complete":true}`)}, nil
		},
	}
	RegisterAll(auth)
	defer func() {
		for _, id := range cpaext.SubscriptionChannelIDs {
			providerquota.UnregisterSubscriptionProvider(id)
		}
	}()

	for _, id := range cpaext.SubscriptionChannelIDs {
		if !providerquota.IsKnownSource(id) {
			t.Fatalf("expected subscription source %q to be known", id)
		}
		if _, ok := providerquota.LookupSubscriptionProvider(id); !ok {
			t.Fatalf("expected subscription provider %q to be registered", id)
		}
	}
}

func TestSubscriptionAdapter_PrimaryZeroWithActiveAddonRemainsAvailable(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	futureExp := now.Add(15 * 24 * time.Hour).UnixMilli()
	pastExp := now.Add(-1 * time.Hour).UnixMilli()

	var calls atomic.Int32
	auth := &stubSubQuotaAuthority{
		handler: func(req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			n := calls.Add(1)
			if req.Method == http.MethodPost && n == 1 {
				// Return 202 async job to exercise bounded polling.
				body, _ := json.Marshal(cpaext.QuotaReadResponseDTO{
					JobID:  "job-qoder-1",
					Status: "pending",
					Source: cpaext.ChannelQoderCN,
				})
				return cpaext.ManagementResponse{StatusCode: http.StatusAccepted, Body: body}, nil
			}
			body, _ := json.Marshal(cpaext.QuotaReadResponseDTO{
				JobID:           "job-qoder-1",
				Status:          "completed",
				Source:          cpaext.ChannelQoderCN,
				InnerHTTPStatus: http.StatusOK,
				Complete:        true,
				Metrics: []cpaext.QuotaMetricDTO{
					{
						Key:       "monthly_credits",
						Kind:      providerquota.KindCredits,
						Pool:      providerquota.PoolPrimary,
						Total:     strPtr("2000"),
						Used:      strPtr("2000"),
						Remaining: strPtr("0"),
						Status:    providerquota.MetricStatusExhausted,
					},
					{
						Key:         "addon_pack_1",
						Kind:        providerquota.KindCredits,
						Pool:        providerquota.PoolAddon,
						Total:       strPtr("1000"),
						Remaining:   strPtr("450"),
						ExpiresAtMS: i64Ptr(futureExp),
						Status:      providerquota.MetricStatusNormal,
					},
				},
			})
			return cpaext.ManagementResponse{StatusCode: http.StatusOK, Body: body}, nil
		},
	}

	adapter := newCPASubscriptionAdapter(cpaext.ChannelQoderCN, "cn", auth)
	adapter.nowFunc = func() time.Time { return now }
	adapter.pollWait = 0

	res, err := adapter.FetchSubscriptionQuota(context.Background(), providerquota.SubscriptionQuotaRequest{
		ServerID:   "srv-1",
		TargetKind: "auth",
		TargetID:   "qoder-cn-user.json",
		ChannelID:  cpaext.ChannelQoderCN,
	})
	if err != nil {
		t.Fatalf("FetchSubscriptionQuota failed: %v", err)
	}
	if !res.Complete || len(res.Metrics) != 2 {
		t.Fatalf("unexpected fetch result: %+v", res)
	}

	// Primary=0 + unexpired Addon=450 => MUST evaluate as VerdictAvailable.
	verdicts := providerquota.EvaluateTruthTable(cpaext.ChannelQoderCN, "auth", "qoder-cn-user.json", res.Metrics, false, nil, now.UnixMilli())
	if len(verdicts) == 0 || verdicts[0].Verdict != providerquota.VerdictAvailable {
		t.Fatalf("expected VerdictAvailable when active add-on pack > 0, got %+v", verdicts)
	}

	// If add-on pack is expired, primary=0 => MUST evaluate as VerdictExhausted.
	res.Metrics[1].ExpiresAtMS = i64Ptr(pastExp)
	verdictsExpired := providerquota.EvaluateTruthTable(cpaext.ChannelQoderCN, "auth", "qoder-cn-user.json", res.Metrics, false, nil, now.UnixMilli())
	if len(verdictsExpired) == 0 || verdictsExpired[0].Verdict != providerquota.VerdictExhausted {
		t.Fatalf("expected VerdictExhausted when add-on pack expired, got %+v", verdictsExpired)
	}
}

func TestSubscriptionAdapter_InnerUpstream401DoesNotTripManagementGate(t *testing.T) {
	auth := &stubSubQuotaAuthority{
		handler: func(cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			body, _ := json.Marshal(cpaext.QuotaReadResponseDTO{
				JobID:           "job-err-401",
				Status:          "error",
				Source:          cpaext.ChannelTraeCN,
				InnerHTTPStatus: http.StatusUnauthorized,
				ErrorCode:       "upstream_unauthorized",
				ErrorMessage:    "upstream subscription token expired",
			})
			return cpaext.ManagementResponse{StatusCode: http.StatusOK, Body: body}, nil
		},
	}

	adapter := newCPASubscriptionAdapter(cpaext.ChannelTraeCN, "cn", auth)
	res, err := adapter.FetchSubscriptionQuota(context.Background(), providerquota.SubscriptionQuotaRequest{
		TargetKind: "auth",
		TargetID:   "trae-cn-1.json",
	})
	if err == nil {
		t.Fatal("expected error for upstream_unauthorized")
	}
	if res.InnerHTTPStatus != http.StatusUnauthorized || res.ErrorCode != "upstream_unauthorized" {
		t.Fatalf("expected inner 401 classification, got status=%d code=%q", res.InnerHTTPStatus, res.ErrorCode)
	}
}

func TestSubscriptionAdapter_GLMCodingPoolNormalizationAndTruthTableRouting(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	resetMS := now.Add(24 * time.Hour).UnixMilli()
	auth := &stubSubQuotaAuthority{
		handler: func(cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			body, _ := json.Marshal(cpaext.QuotaReadResponseDTO{
				JobID:           "job-glm-1",
				Status:          "completed",
				Source:          cpaext.ChannelGLMCoding,
				InnerHTTPStatus: http.StatusOK,
				Complete:        true,
				Metrics: []cpaext.QuotaMetricDTO{
					{
						Key:       "coding.credits.0",
						Kind:      providerquota.KindCredits,
						Pool:      "coding_plan",
						Unit:      "credits",
						Total:     strPtr("1000"),
						Remaining: strPtr("0"),
						Status:    providerquota.MetricStatusExhausted,
					},
					{
						Key:        "coding.tools.monthly",
						Kind:       providerquota.KindCredits,
						Pool:       "coding_plan",
						Unit:       "calls",
						Total:      strPtr("1000"),
						Remaining:  strPtr("0"),
						ModelScope: "search-prime",
						ResetAtMS:  &resetMS,
						Status:     providerquota.MetricStatusExhausted,
					},
				},
			})
			return cpaext.ManagementResponse{StatusCode: http.StatusOK, Body: body}, nil
		},
	}

	RegisterAll(auth)
	defer func() {
		for _, id := range cpaext.SubscriptionChannelIDs {
			providerquota.UnregisterSubscriptionProvider(id)
		}
	}()

	adapter := newCPASubscriptionAdapter(cpaext.ChannelGLMCoding, "cn", auth)
	adapter.nowFunc = func() time.Time { return now }
	res, err := adapter.FetchSubscriptionQuota(context.Background(), providerquota.SubscriptionQuotaRequest{
		TargetKind: "auth",
		TargetID:   "glm-coding-1.json",
		ChannelID:  cpaext.ChannelGLMCoding,
	})
	if err != nil {
		t.Fatalf("FetchSubscriptionQuota failed: %v", err)
	}
	if len(res.Metrics) != 2 {
		t.Fatalf("expected 2 metrics, got %+v", res.Metrics)
	}
	if res.Metrics[0].Pool != providerquota.PoolPrimary {
		t.Fatalf("expected coding.credits.0 normalized to PoolPrimary, got %+v", res.Metrics[0])
	}
	if res.Metrics[1].Pool != providerquota.PoolTool || res.Metrics[1].ModelScope != "search-prime" || res.Metrics[1].ResetAtMS == nil || *res.Metrics[1].ResetAtMS != resetMS {
		t.Fatalf("expected coding.tools.monthly isolated in PoolTool preserving scope & reset, got %+v", res.Metrics[1])
	}

	verdicts := providerquota.EvaluateTruthTable(cpaext.ChannelGLMCoding, "auth", "glm-coding-1.json", res.Metrics, false, nil, now.UnixMilli())
	if len(verdicts) != 2 {
		t.Fatalf("expected 2 verdicts (primary credits + tool quota), got %+v", verdicts)
	}
	if verdicts[0].ConstraintID != "subscription.credits" || verdicts[0].Verdict != providerquota.VerdictExhausted || verdicts[0].ModelScope != "*" {
		t.Fatalf("expected primary subscription.credits VerdictExhausted, got %+v", verdicts[0])
	}
	if verdicts[1].ConstraintID != "subscription.tool.coding.tools.monthly" ||
		verdicts[1].Verdict != providerquota.VerdictDisplayOnly ||
		verdicts[1].ModelScope != "search-prime" ||
		verdicts[1].ResetAtMS == nil || *verdicts[1].ResetAtMS != resetMS {
		t.Fatalf("expected isolated tool VerdictDisplayOnly preserving scope/reset, got %+v", verdicts[1])
	}
}

// TestF14_GLMToolQuotaIsolationAndEndToEndLeaseDecisions migrates evidence/glm_test.go
// and verifies all F14 acceptance criteria:
// 1. Tool exhausted while inference windows healthy -> 0 global leases (and 0 PUTs end-to-end).
// 2. Tool available while 5h window exhausted -> lease targets only coding.window.5h with reset deadline & RequireAlternative=true.
// 3. Multiple tool scopes & empty-scope unit=calls -> independent tool verdicts, never merged or escalated to "*".
// 4. Shareable add-on pack covers primary credits without merging tool calls.
func TestF14_GLMToolQuotaIsolationAndEndToEndLeaseDecisions(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	t.Run("tool_exhausted_inference_windows_healthy_no_global_lease", func(t *testing.T) {
		p, q := 35.5, 12.0
		reset := now.Add(24 * time.Hour).UnixMilli()
		auth := &stubSubQuotaAuthority{handler: func(cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			body, err := json.Marshal(cpaext.QuotaReadResponseDTO{
				JobID: "job-tool", Status: "completed", Source: cpaext.ChannelGLMCoding, InnerHTTPStatus: 200, Complete: true,
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "coding.window.5h", Kind: providerquota.KindWindow, Pool: "coding_plan", Unit: "%", UsedPercent: &p, Status: providerquota.MetricStatusNormal},
					{Key: "coding.window.7d", Kind: providerquota.KindWindow, Pool: "coding_plan", Unit: "%", UsedPercent: &q, Status: providerquota.MetricStatusNormal},
					{Key: "coding.tools.monthly", Kind: providerquota.KindCredits, Pool: "coding_plan", Unit: "calls", Total: strPtr("1000"), Remaining: strPtr("0"), ModelScope: "search-prime", ResetAtMS: &reset, Status: providerquota.MetricStatusExhausted},
				},
			})
			return cpaext.ManagementResponse{StatusCode: http.StatusOK, Body: body}, err
		}}
		RegisterAll(auth)
		defer func() {
			for _, id := range cpaext.SubscriptionChannelIDs {
				providerquota.UnregisterSubscriptionProvider(id)
			}
		}()

		adapter := newCPASubscriptionAdapter(cpaext.ChannelGLMCoding, "cn", auth)
		adapter.nowFunc = func() time.Time { return now }
		res, err := adapter.FetchSubscriptionQuota(context.Background(), providerquota.SubscriptionQuotaRequest{
			TargetKind: "auth", TargetID: "glm-coding-1.json", ChannelID: cpaext.ChannelGLMCoding,
		})
		if err != nil || len(res.Metrics) != 3 {
			t.Fatalf("fetch metrics=%d err=%v", len(res.Metrics), err)
		}
		if res.Metrics[2].Pool != providerquota.PoolTool {
			t.Fatalf("expected tool metric pool=tool, got %q", res.Metrics[2].Pool)
		}

		threshold := &providerquota.ThresholdConfig{ConsecutiveSamples: 2}
		verdicts := providerquota.EvaluateTruthTable(cpaext.ChannelGLMCoding, "auth", "glm-coding-1.json", res.Metrics, false, threshold, now.UnixMilli())
		if len(verdicts) != 3 {
			t.Fatalf("expected 3 independent verdicts (5h, 7d, tool), got %+v", verdicts)
		}
		var sawTool bool
		for _, v := range verdicts {
			a := providerquota.EvaluateSampleTransition(v, 0, false, true, threshold)
			b := providerquota.EvaluateSampleTransition(v, a.NextConsecutiveExhausted, false, true, threshold)
			if b.Decision == providerquota.DecisionLease {
				t.Fatalf("unexpected lease decision when only tool calls exhausted: verdict=%+v decision=%+v", v, b)
			}
			if v.ConstraintID == "subscription.tool.coding.tools.monthly" {
				sawTool = true
				if v.ModelScope != "search-prime" || v.ResetAtMS == nil || *v.ResetAtMS != reset || v.Verdict != providerquota.VerdictDisplayOnly {
					t.Fatalf("tool verdict lost metadata or wrong verdict: %+v", v)
				}
			}
		}
		if !sawTool {
			t.Fatalf("expected independent subscription.tool.coding.tools.monthly verdict, got %+v", verdicts)
		}
	})

	t.Run("end_to_end_tool_exhausted_0_puts_and_window_exhausted_targets_window_only", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		db.SetMaxOpenConns(1)
		defer db.Close()
		if err := sqlite.MigrateExtCPAWave1(db); err != nil {
			t.Fatalf("MigrateExtCPAWave1: %v", err)
		}
		if err := sqlite.MigrateExtCPAWave3(db); err != nil {
			t.Fatalf("MigrateExtCPAWave3: %v", err)
		}
		repo := extquota.New(db)
		vault, _ := providerquota.NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

		curNow := now
		var (
			mu         sync.Mutex
			win5hPct   = 35.5
			win7dPct   = 12.0
			toolRem    = "0"
			win5hReset = now.Add(30 * time.Minute).UnixMilli()
			toolReset  = now.Add(24 * time.Hour).UnixMilli()
			putCalls   []cpaext.RuntimeOverridePutRequestDTO
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			switch r.URL.Path {
			case cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
				})
			case "/v8/management/extensions/writer/claim":
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 5,
					TTLSeconds: 300, ExpiresAtMS: curNow.UnixMilli() + 300_000,
				})
			case cpaQuotaReadEndpoint:
				mu.Lock()
				p5, p7, tr, wr, trs := win5hPct, win7dPct, toolRem, win5hReset, toolReset
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					JobID: "j", Status: "completed", ServerID: "srv-1", BootID: "boot-1",
					Source: cpaext.ChannelGLMCoding, TargetKind: "auth", TargetID: "glm-coding-1.json", BindingRev: "rev-1",
					InnerHTTPStatus: 200, ObservedAtUnixMS: curNow.UnixMilli(), Complete: true,
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "coding.window.5h", Kind: providerquota.KindWindow, Pool: "coding_plan", Unit: "%", UsedPercent: &p5, ResetAtMS: &wr, Status: providerquota.MetricStatusNormal},
						{Key: "coding.window.7d", Kind: providerquota.KindWindow, Pool: "coding_plan", Unit: "%", UsedPercent: &p7, Status: providerquota.MetricStatusNormal},
						{Key: "coding.tools.monthly", Kind: providerquota.KindCredits, Pool: "coding_plan", Unit: "calls", Total: strPtr("1000"), Remaining: &tr, ModelScope: "search-prime", ResetAtMS: &trs, Status: providerquota.MetricStatusNormal},
					},
				})
			default:
				if r.Method == http.MethodPut {
					var req cpaext.RuntimeOverridePutRequestDTO
					_ = json.NewDecoder(r.Body).Decode(&req)
					mu.Lock()
					putCalls = append(putCalls, req)
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
						Active: true, TTLSeconds: req.TTLSeconds, ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
					})
					return
				}
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		RegisterAll(auth)
		defer func() {
			for _, id := range cpaext.SubscriptionChannelIDs {
				providerquota.UnregisterSubscriptionProvider(id)
			}
		}()

		svc := providerquota.NewService(auth, repo, vault, providerquota.ServiceOptions{
			HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: func() time.Time { return curNow },
		})
		ctx := context.Background()
		_, _, err = svc.SaveConfig(ctx, providerquota.ProviderQuotaConfig{
			TargetKind: "auth", TargetID: "glm-coding-1.json", Source: cpaext.ChannelGLMCoding,
			Enabled: true, PollIntervalSec: 60, AutoAction: providerquota.AutoActionCooldown,
			Threshold: &providerquota.ThresholdConfig{ConsecutiveSamples: 2},
		}, "tab")
		if err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}

		// Phase A: Tool exhausted (remaining=0), windows healthy -> 2 consecutive polls produce 0 PUTs!
		for i := 0; i < 2; i++ {
			curNow = curNow.Add(time.Minute)
			snap, err := svc.RefreshTarget(ctx, providerquota.RefreshRequest{
				TargetKind: "auth", TargetID: "glm-coding-1.json", BindingRev: "rev-1", Source: cpaext.ChannelGLMCoding, BypassThrottle: true,
			})
			if err != nil || snap.Status != providerquota.SnapshotStatusOK {
				t.Fatalf("Phase A refresh %d: snap=%+v err=%v", i+1, snap, err)
			}
		}
		mu.Lock()
		if len(putCalls) != 0 {
			mu.Unlock()
			t.Fatalf("tool exhaustion alone must produce 0 PUTs, got %+v", putCalls)
		}
		mu.Unlock()

		// Phase B: Tool available (500 calls), 5h window exhausted (100%) -> 2 consecutive polls produce 1 PUT for coding.window.5h!
		mu.Lock()
		toolRem = "500"
		win5hPct = 100.0
		mu.Unlock()
		for i := 0; i < 2; i++ {
			curNow = curNow.Add(time.Minute)
			if _, err := svc.RefreshTarget(ctx, providerquota.RefreshRequest{
				TargetKind: "auth", TargetID: "glm-coding-1.json", BindingRev: "rev-1", Source: cpaext.ChannelGLMCoding, BypassThrottle: true,
			}); err != nil {
				t.Fatalf("Phase B refresh %d: %v", i+1, err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if len(putCalls) != 1 {
			t.Fatalf("expected 1 PUT when 5h window exhausted, got %+v", putCalls)
		}
		if putCalls[0].ConstraintID != "coding.window.5h" || !putCalls[0].RequireAlternative || putCalls[0].PolicyDeadlineUnixMS == 0 || putCalls[0].PolicyDeadlineUnixMS > win5hReset {
			t.Fatalf("unexpected window lease PUT payload: %+v (win5hReset=%d)", putCalls[0], win5hReset)
		}
	})

	t.Run("multiple_tool_scopes_and_shareable_addon_pack", func(t *testing.T) {
		reset1 := now.Add(12 * time.Hour).UnixMilli()
		reset2 := now.Add(24 * time.Hour).UnixMilli()
		reset3 := now.Add(48 * time.Hour).UnixMilli()
		futureExp := now.Add(10 * 24 * time.Hour).UnixMilli()
		pastExp := now.Add(-time.Hour).UnixMilli()

		raw := []cpaext.QuotaMetricDTO{
			{Key: "monthly_credits", Kind: providerquota.KindCredits, Pool: providerquota.PoolPrimary, Unit: "credits", Total: strPtr("2000"), Remaining: strPtr("0"), Status: providerquota.MetricStatusExhausted},
			{Key: "addon_pack_1", Kind: providerquota.KindCredits, Pool: providerquota.PoolAddon, Unit: "credits", Total: strPtr("500"), Remaining: strPtr("250"), ExpiresAtMS: &futureExp, Status: providerquota.MetricStatusNormal},
			{Key: "coding.tools.monthly", Kind: providerquota.KindCredits, Pool: "coding_plan", Unit: "calls", Total: strPtr("1000"), Remaining: strPtr("0"), ModelScope: "search-prime", ResetAtMS: &reset1, Status: providerquota.MetricStatusExhausted},
			{Key: "coding.tools.monthly.1", Kind: providerquota.KindCredits, Pool: "coding_plan", Unit: "calls", Total: strPtr("500"), Remaining: strPtr("0"), ModelScope: "web-reader", ResetAtMS: &reset2, Status: providerquota.MetricStatusExhausted},
			{Key: "coding.tools.2", Kind: providerquota.KindCredits, Pool: "coding_plan", Unit: "calls", Total: strPtr("100"), Remaining: strPtr("0"), ModelScope: "", ResetAtMS: &reset3, Status: providerquota.MetricStatusExhausted},
		}
		metrics := normalizeSubscriptionMetrics(cpaext.ChannelGLMCoding, raw)
		providerquota.NormalizeMetrics(metrics)

		verdicts := providerquota.EvaluateTruthTable(cpaext.ChannelGLMCoding, "auth", "glm-1", metrics, false, nil, now.UnixMilli())
		if len(verdicts) != 4 {
			t.Fatalf("expected 4 verdicts (1 credits pool + 3 independent tools), got %+v", verdicts)
		}
		if verdicts[0].ConstraintID != "subscription.credits" || verdicts[0].Verdict != providerquota.VerdictAvailable {
			t.Fatalf("primary=0 + active addon=250 must keep subscription.credits available, got %+v", verdicts[0])
		}
		wantTools := []struct {
			cid   string
			scope string
			reset int64
		}{
			{"subscription.tool.coding.tools.monthly", "search-prime", reset1},
			{"subscription.tool.coding.tools.monthly.1", "web-reader", reset2},
			{"subscription.tool.coding.tools.2", "coding.tools.2", reset3},
		}
		for i, wt := range wantTools {
			v := verdicts[i+1]
			if v.ConstraintID != wt.cid || v.ModelScope != wt.scope || v.ModelScope == "*" || v.Verdict != providerquota.VerdictDisplayOnly || v.ResetAtMS == nil || *v.ResetAtMS != wt.reset {
				t.Fatalf("tool verdict #%d mismatch: got %+v want %+v", i, v, wt)
			}
		}

		// When add-on pack expires, subscription.credits becomes exhausted while tools remain independent display-only.
		metrics[1].ExpiresAtMS = &pastExp
		verdictsExpired := providerquota.EvaluateTruthTable(cpaext.ChannelGLMCoding, "auth", "glm-1", metrics, false, nil, now.UnixMilli())
		if verdictsExpired[0].ConstraintID != "subscription.credits" || verdictsExpired[0].Verdict != providerquota.VerdictExhausted {
			t.Fatalf("expired addon with primary=0 must exhaust subscription.credits, got %+v", verdictsExpired[0])
		}
		for i := 1; i < len(verdictsExpired); i++ {
			if verdictsExpired[i].Verdict != providerquota.VerdictDisplayOnly || verdictsExpired[i].ModelScope == "*" {
				t.Fatalf("tool verdict #%d must stay isolated display-only, got %+v", i, verdictsExpired[i])
			}
		}
	})
}
