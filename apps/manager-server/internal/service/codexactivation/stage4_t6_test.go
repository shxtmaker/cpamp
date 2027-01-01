package codexactivation

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

func TestStage4T6_ActivationCapabilityAndTargetValidatedBeforeBudget(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))

	// 1. Missing diagnostic_binding_v1 -> rejected, zero budget consumed, zero POST.
	repo1 := newTestExtCodexRepo(t, true)
	var diagPosts atomic.Int32
	authNoBind := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
		switch req.Path {
		case cpaRoutingTargetsPath:
			return codexTargetsResp(cpaext.RoutingTargetDTO{
				TargetID: "acc-cap", TargetKind: "auth", Provider: "codex", BindingRev: "rev-1", Available: true,
			}), nil
		case cpaDiagnosticRunsPath:
			diagPosts.Add(1)
		}
		return jsonResp(http.StatusNotFound, nil), nil
	})
	authNoBind.snapshot.Capabilities.Capabilities = []string{cpaext.CapQuotaReadV1, cpaext.CapDiagnosticRunV1}
	svc1 := New(Config{Authority: authNoBind, Store: repo1, Now: clk.Now, Sleep: clk.Sleep})
	enableActivationSettings(t, svc1)
	if _, err := svc1.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{"acc-cap"}}, "sess"); err == nil {
		t.Fatal("expected error when diagnostic_binding_v1 is missing")
	}
	if diagPosts.Load() != 0 {
		t.Fatalf("expected 0 diagnostic POSTs, got %d", diagPosts.Load())
	}
	budget, _, _ := repo1.GetTaskBudget(ctx, "srv-codex-1", "activation", "acc-cap", clk.Now().UTC().Format("2006-01-02"))
	if budget.UsedCount != 0 {
		t.Fatalf("expected 0 budget consumed when capability missing, got %d", budget.UsedCount)
	}

	// 2. Ambiguous target or empty binding_rev -> rejected, zero budget consumed.
	repo2 := newTestExtCodexRepo(t, true)
	authAmbig := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
		switch req.Path {
		case cpaRoutingTargetsPath:
			return codexTargetsResp(
				cpaext.RoutingTargetDTO{TargetID: "acc-dup", TargetKind: "auth", Provider: "codex", BindingRev: "rev-1", Available: true},
				cpaext.RoutingTargetDTO{TargetID: "acc-dup", TargetKind: "auth", Provider: "codex", BindingRev: "rev-2", Available: true},
				cpaext.RoutingTargetDTO{TargetID: "acc-norev", TargetKind: "auth", Provider: "codex", BindingRev: "", Available: true},
			), nil
		case cpaDiagnosticRunsPath:
			diagPosts.Add(1)
		}
		return jsonResp(http.StatusNotFound, nil), nil
	})
	svc2 := New(Config{Authority: authAmbig, Store: repo2, Now: clk.Now, Sleep: clk.Sleep})
	enableActivationSettings(t, svc2)
	if _, err := svc2.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{"acc-dup"}}, "sess"); err == nil {
		t.Fatal("expected error for ambiguous target")
	}
	resNoRev, err := svc2.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{"acc-norev"}}, "sess")
	if err != nil {
		t.Fatalf("unexpected error for empty binding_rev skip: %v", err)
	}
	if len(resNoRev.Results) != 1 || resNoRev.Results[0].SkipReason != "binding_rev_missing" {
		t.Fatalf("expected binding_rev_missing skip, got %+v", resNoRev.Results)
	}
	if diagPosts.Load() != 0 {
		t.Fatalf("expected 0 diagnostic POSTs for ambiguous/missing binding_rev, got %d", diagPosts.Load())
	}
	for _, id := range []string{"acc-dup", "acc-norev"} {
		b, _, _ := repo2.GetTaskBudget(ctx, "srv-codex-1", "activation", id, clk.Now().UTC().Format("2006-01-02"))
		if b.UsedCount != 0 {
			t.Fatalf("target %s consumed %d budget, want 0", id, b.UsedCount)
		}
	}
}

func TestStage4T6_HTTP202RestartPreservesRemoteIDZeroDuplicateBudget(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock(time.Date(2026, 12, 31, 12, 30, 0, 0, time.UTC))
	repo := newTestExtCodexRepo(t, true)
	target := cpaext.RoutingTargetDTO{
		TargetID: "acc-202", TargetKind: "auth", Provider: "codex", BindingRev: "rev-202", Available: true,
	}

	const remoteDiagID = "cpa-remote-diag-999"
	var (
		diagPosts   atomic.Int32
		remoteGets  atomic.Int32
		phaseDone   atomic.Bool
		sawGuardHdr atomic.Bool
	)
	auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
		switch {
		case req.Path == cpaRoutingTargetsPath:
			return codexTargetsResp(target), nil
		case req.Path == cpaQuotaReadPath:
			if !phaseDone.Load() {
				used := 0.0
				weekly := 10.0
				resetAfter := int64(18000)
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status: "ok", Complete: true, Metadata: map[string]any{"plan_type": "plus"},
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "5h", Kind: "window", Period: "5h", UsedPercent: &used, ResetAfterSeconds: &resetAfter},
						{Key: "7d", Kind: "window", Period: "7d", UsedPercent: &weekly},
					},
				}), nil
			}
			// After diagnostic succeeds, quota-read confirms locked 5h window.
			used := 1.0
			weekly := 11.0
			resetAt := clk.Now().UTC().Add(5 * time.Hour).UnixMilli()
			return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
				Status: "ok", Complete: true, Metadata: map[string]any{"plan_type": "plus"},
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "5h", Kind: "window", Period: "5h", UsedPercent: &used, ResetAtMS: &resetAt},
					{Key: "7d", Kind: "window", Period: "7d", UsedPercent: &weekly},
				},
			}), nil
		case req.Path == cpaDiagnosticRunsPath && req.Method == http.MethodPost:
			if req.Headers.Get(cpaext.HeaderGuard) == cpaext.HeaderGuardStrict {
				sawGuardHdr.Store(true)
			}
			diagPosts.Add(1)
			var reqDTO cpaext.DiagnosticRunRequestDTO
			_ = json.Unmarshal(req.Body, &reqDTO)
			return jsonResp(http.StatusAccepted, cpaext.DiagnosticRunResponseDTO{
				ID:     remoteDiagID,
				RunID:  reqDTO.RunID,
				StepID: reqDTO.StepID,
				BootID: "boot-1",
				Status: cpaext.DiagnosticStatusPending,
			}), nil
		case req.Path == cpaDiagnosticRunsPath+"/"+remoteDiagID && req.Method == http.MethodGet:
			remoteGets.Add(1)
			if !phaseDone.Load() {
				// Simulate timeout / disconnect while still pending.
				return jsonResp(http.StatusAccepted, cpaext.DiagnosticRunResponseDTO{
					ID: remoteDiagID, BootID: "boot-1", Status: cpaext.DiagnosticStatusPending,
				}), nil
			}
			return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{
				ID: remoteDiagID, BootID: "boot-1", Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200,
			}), nil
		}
		return jsonResp(http.StatusNotFound, nil), nil
	})

	svc1 := New(Config{
		Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep,
		DiagnosticPollInterval: time.Millisecond, DiagnosticPollMaxAttempts: 1,
	})
	enableActivationSettings(t, svc1)
	res1, err := svc1.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{"acc-202"}}, "sess")
	if err != nil {
		t.Fatalf("TriggerManual: %v", err)
	}
	if !sawGuardHdr.Load() {
		t.Fatal("expected X-CPA-Guard: 1 on diagnostic POST")
	}
	if len(res1.Results) != 1 || res1.Results[0].Status != codexcontract.ActivationStatusUncertain {
		t.Fatalf("expected uncertain after 202 poll timeout, got %+v", res1.Results)
	}
	// Verify remote ID was persisted in task_step ResultJSON (survives restart).
	step, th, err := repo.GetTaskStep(ctx, "srv-codex-1", res1.Results[0].RunID, res1.Results[0].StepID)
	if err != nil || th || !strings.Contains(step.ResultJSON, remoteDiagID) {
		t.Fatalf("expected persisted remote diag ID %q in ResultJSON, got %q (err=%v th=%v)", remoteDiagID, step.ResultJSON, err, th)
	}

	// Simulate process restart with a brand new Service instance sharing the same SQLite DB.
	phaseDone.Store(true)
	svc2 := New(Config{
		Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep,
		DiagnosticPollInterval: time.Millisecond, DiagnosticPollMaxAttempts: 3,
	})
	recRes, err := svc2.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{"acc-202"}, ReconcileOnly: true}, "sess")
	if err != nil {
		t.Fatalf("reconcile after restart failed: %v", err)
	}
	if len(recRes.Results) != 1 || recRes.Results[0].Status != codexcontract.ActivationStatusConfirmed {
		t.Fatalf("expected confirmed after reconciling original remote ID, got %+v", recRes.Results)
	}
	if diagPosts.Load() != 1 {
		t.Fatalf("expected exactly 1 diagnostic POST (zero duplicate), got %d", diagPosts.Load())
	}
	if remoteGets.Load() < 2 {
		t.Fatalf("expected polling on original remote ID %q, got %d GETs", remoteDiagID, remoteGets.Load())
	}
	budget, _, _ := repo.GetTaskBudget(ctx, "srv-codex-1", "activation", "acc-202", clk.Now().UTC().Format("2006-01-02"))
	if budget.UsedCount != 1 {
		t.Fatalf("expected budget UsedCount=1 (zero duplicate charge), got %d", budget.UsedCount)
	}
}

func TestStage4T6_ConflictOrBindingDriftNeverConfirmsAndSanitizesErrors(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock(time.Date(2026, 12, 31, 13, 0, 0, 0, time.UTC))
	repo := newTestExtCodexRepo(t, true)
	target := cpaext.RoutingTargetDTO{
		TargetID: "acc-drift", TargetKind: "auth", Provider: "codex", BindingRev: "rev-1", Available: true,
	}

	const secretMarker = "SYNTHETIC_SECRET_TOKEN_XYZ_99"
	var quotaCalls atomic.Int32
	auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
		switch {
		case req.Path == cpaRoutingTargetsPath:
			return codexTargetsResp(target), nil
		case req.Path == cpaQuotaReadPath:
			quotaCalls.Add(1)
			used := 0.0
			weekly := 10.0
			resetAfter := int64(18000)
			return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
				Status: "ok", Complete: true, Metadata: map[string]any{"plan_type": "plus"},
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "5h", Kind: "window", Period: "5h", UsedPercent: &used, ResetAfterSeconds: &resetAfter},
					{Key: "7d", Kind: "window", Period: "7d", UsedPercent: &weekly},
				},
			}), nil
		case req.Path == cpaDiagnosticRunsPath && req.Method == http.MethodPost:
			return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{
				ID:                 "diag-drift",
				BootID:             "boot-1",
				Status:             cpaext.DiagnosticStatusSucceeded,
				BindingDrifted:     true,
				ObservedBindingRev: "rev-2",
				InnerHTTPStatus:    200,
				ErrorMessage:       "upstream failed " + secretMarker,
			}), nil
		}
		return jsonResp(http.StatusNotFound, nil), nil
	})
	svc := New(Config{Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep})
	enableActivationSettings(t, svc)
	res, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{"acc-drift"}}, "sess")
	if err != nil {
		t.Fatalf("TriggerManual: %v", err)
	}
	if len(res.Results) != 1 || res.Results[0].Status != codexcontract.ActivationStatusFailed || res.Results[0].ErrorCode != "binding_drifted" {
		t.Fatalf("expected failed/binding_drifted, got %+v", res.Results)
	}
	if strings.Contains(res.Results[0].ErrorMessage, secretMarker) {
		t.Fatalf("secret leaked into ErrorMessage: %q", res.Results[0].ErrorMessage)
	}
	// Must NOT call post-diagnostic quota-read confirmation when binding drifted.
	if quotaCalls.Load() != 1 {
		t.Fatalf("expected only 1 preflight quota-read (no post-drift verify), got %d", quotaCalls.Load())
	}

	// Probe policy rev in probe_policy_json stays separate from activation policy_rev.
	if err := repo.SaveProbePolicy(ctx, codexcontract.ProbePolicyConfig{
		ServerID: "srv-codex-1", Action: codexcontract.ProbeActionAlertOnly, PolicyRev: 42,
	}); err != nil {
		t.Fatalf("SaveProbePolicy: %v", err)
	}
	_, actSettings, err := svc.GetSettings(ctx)
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if actSettings.PolicyRev != 1 {
		t.Fatalf("activation policy_rev changed unexpectedly: got %d, want 1", actSettings.PolicyRev)
	}
}
