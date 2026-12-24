package extcodex

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexprobe"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

type stubAuthority struct {
	mu          sync.Mutex
	writable    bool
	reason      string
	writeChecks int
}

func (a *stubAuthority) Snapshot(context.Context) (cpaext.AuthoritySnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return cpaext.AuthoritySnapshot{
		Mode:              cpaext.ModeManaged,
		ServerID:          "srv-ctrl",
		IdentityPersisted: a.writable,
		BootID:            "boot-ctrl",
		Supported:         true,
		Writable:          a.writable,
		ReadOnlyReason:    a.reason,
	}, nil
}

func (a *stubAuthority) Capabilities(context.Context) (cpaext.CapabilitiesDTO, bool, error) {
	return cpaext.CapabilitiesDTO{ServerID: "srv-ctrl", IdentityPersisted: true, BootID: "boot-ctrl"}, true, nil
}

func (a *stubAuthority) Do(context.Context, cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
	return cpaext.ManagementResponse{StatusCode: http.StatusOK, Body: []byte(`{}`)}, nil
}

func (a *stubAuthority) WriteAllowed(context.Context) (bool, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.writeChecks++
	return a.writable, a.reason
}

type stubActivationService struct {
	mu          sync.Mutex
	trialHold   bool
	settings    codexcontract.ActivationSettings
	policies    map[string]codexcontract.AccountPolicy
	logs        []codexcontract.ActivationLog
	lastSession string
	lastTrigger codexcontract.ActivationTriggerRequest
}

func newStubActivationService() *stubActivationService {
	return &stubActivationService{
		settings: defaultActivationSettings(),
		policies: map[string]codexcontract.AccountPolicy{
			"acc-1": {AccountID: "acc-1", Mode: codexcontract.AccountPolicyInherit, PlanType: "plus"},
		},
		logs: []codexcontract.ActivationLog{
			{LogID: "log-1", AccountID: "acc-1", WindowState: codexcontract.WindowStateUnactivatedReady, Status: codexcontract.ActivationStatusConfirmed},
		},
	}
}

func (s *stubActivationService) GetSettings(context.Context) (string, codexcontract.ActivationSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trialHold {
		return cpaext.TrialHoldUninitializedStatus, defaultActivationSettings(), nil
	}
	return "ok", s.settings, nil
}

func (s *stubActivationService) SaveSettings(_ context.Context, settings codexcontract.ActivationSettings, actorSession string) (codexcontract.ActivationSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSession = actorSession
	settings.PolicyRev++
	s.settings = settings
	return settings, nil
}

func (s *stubActivationService) PreviewSchedule(_ context.Context, req codexcontract.ActivationSchedulePreviewRequest) (codexcontract.ActivationSchedulePreviewResponse, error) {
	return codexcontract.ActivationSchedulePreviewResponse{
		PreviewID:            "act-prv-1",
		Valid:                req.ScheduleMode != "",
		NextFireTimesMS:      []int64{1766577600000},
		NextFireTimesISO:     []string{"2026-12-24T12:00:00Z"},
		EligibleAccounts:     1,
		EstimatedDailyCalls:  2,
		EstimatedDailyTokens: 42,
	}, nil
}

func (s *stubActivationService) ListAccountPolicies(context.Context) (string, []codexcontract.AccountPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trialHold {
		return cpaext.TrialHoldUninitializedStatus, nil, nil
	}
	items := make([]codexcontract.AccountPolicy, 0, len(s.policies))
	for _, p := range s.policies {
		items = append(items, p)
	}
	return "ok", items, nil
}

func (s *stubActivationService) SaveAccountPolicy(_ context.Context, policy codexcontract.AccountPolicy, actorSession string) (codexcontract.AccountPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSession = actorSession
	s.policies[policy.AccountID] = policy
	return policy, nil
}

func (s *stubActivationService) ListLogs(_ context.Context, accountID string, limit int) (string, []codexcontract.ActivationLog, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trialHold {
		return cpaext.TrialHoldUninitializedStatus, nil, nil
	}
	var out []codexcontract.ActivationLog
	for _, l := range s.logs {
		if accountID == "" || l.AccountID == accountID {
			out = append(out, l)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return "ok", out, nil
}

func (s *stubActivationService) TriggerManual(_ context.Context, req codexcontract.ActivationTriggerRequest, actorSession string) (codexcontract.ActivationTriggerResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSession = actorSession
	s.lastTrigger = req
	return codexcontract.ActivationTriggerResponse{
		Status:  "ok",
		Results: s.logs,
	}, nil
}

func (s *stubActivationService) Start(context.Context) {}
func (s *stubActivationService) Stop()                 {}

type stubProbeService struct {
	mu           sync.Mutex
	trialHold    bool
	budgetHit    bool
	policy       codexcontract.ProbePolicyConfig
	runs         map[string]codexcontract.ProbeRunRecord
	summaries    []codexcontract.TargetDegradationSummary
	observations []codexcontract.ResponseObservationRecord
	coverages    []codexcontract.CoverageWindowRecord
	lastSession  string
}

func newStubProbeService() *stubProbeService {
	run1 := codexcontract.ProbeRunRecord{
		RunID:            "prb-1",
		TargetKind:       "auth",
		TargetID:         "acc-1",
		Model:            codexprobe.DefaultProbeModel,
		Status:           codexprobe.RunStatusCompleted,
		Verdict:          codexcontract.ProbeVerdictConfirmedDegraded,
		AudioCapable:     true,
		AudioStepStatus:  codexcontract.AudioStatusDegraded,
		ActionTaken:      codexprobe.ActionTakenSuppressedNoAlt,
		SuppressedReason: "no_healthy_alternative",
	}
	return &stubProbeService{
		policy: codexprobe.DefaultProbePolicy("srv-ctrl"),
		runs:   map[string]codexcontract.ProbeRunRecord{"prb-1": run1},
		summaries: []codexcontract.TargetDegradationSummary{
			{TargetKind: "auth", TargetID: "acc-1", Badge: codexcontract.DegradationBadgeConfirmed, ActiveAction: codexprobe.ActionTakenSuppressedNoAlt, SuppressedReason: "no_healthy_alternative"},
		},
		observations: []codexcontract.ResponseObservationRecord{
			{AttemptID: "att-1", TrafficKind: cpaext.TrafficKindBusiness, TargetKind: "auth", TargetID: "acc-1", TopPComparable: true, TopPAnomalous: true},
		},
		coverages: []codexcontract.CoverageWindowRecord{
			{ServerID: "srv-ctrl", BootID: "boot-ctrl", FirstSeq: 1, LastSeq: 10, ExpectedCount: 10, ObservedCount: 10, Complete: true},
		},
	}
}

func (s *stubProbeService) GetPolicy(context.Context) (string, codexcontract.ProbePolicyConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trialHold {
		return cpaext.TrialHoldUninitializedStatus, codexprobe.DefaultProbePolicy(""), nil
	}
	return "ok", s.policy, nil
}

func (s *stubProbeService) SavePolicy(_ context.Context, policy codexcontract.ProbePolicyConfig, actorSession string) (codexcontract.ProbePolicyConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSession = actorSession
	s.policy = policy
	return policy, nil
}

func (s *stubProbeService) PreviewBudget(_ context.Context, req codexcontract.ProbeBudgetPreviewRequest) (codexcontract.ProbeBudgetPreviewResponse, error) {
	return codexcontract.ProbeBudgetPreviewResponse{
		PreviewID:            "prb-prv-1",
		EligibleCount:        len(req.Targets),
		TotalEstimatedSteps:  len(req.Targets) * 2,
		TotalEstimatedTokens: int64(len(req.Targets) * 88),
		Targets:              []codexcontract.ProbeBudgetPreviewTarget{},
	}, nil
}

func (s *stubProbeService) RunSingleProbe(_ context.Context, req codexcontract.ProbeTriggerRequest, actorSession string) (codexcontract.ProbeRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSession = actorSession
	if s.budgetHit {
		return codexcontract.ProbeRunRecord{}, codexprobe.ErrBudgetExhausted
	}
	rec := codexcontract.ProbeRunRecord{
		RunID:      "prb-new",
		TargetKind: req.Target.TargetKind,
		TargetID:   req.Target.TargetID,
		Verdict:    codexcontract.ProbeVerdictNormal,
	}
	s.runs[rec.RunID] = rec
	return rec, nil
}

func (s *stubProbeService) RunBatchProbe(_ context.Context, req codexcontract.ProbeBatchTriggerRequest, actorSession string) ([]codexcontract.ProbeRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSession = actorSession
	out := make([]codexcontract.ProbeRunRecord, 0, len(req.Targets))
	for _, t := range req.Targets {
		out = append(out, codexcontract.ProbeRunRecord{
			RunID:      "prb-batch-" + t.TargetID,
			TargetKind: t.TargetKind,
			TargetID:   t.TargetID,
			Verdict:    codexcontract.ProbeVerdictNormal,
		})
	}
	return out, nil
}

func (s *stubProbeService) ListRuns(_ context.Context, targetID string, _ int) (string, []codexcontract.ProbeRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trialHold {
		return cpaext.TrialHoldUninitializedStatus, nil, nil
	}
	out := make([]codexcontract.ProbeRunRecord, 0, len(s.runs))
	for _, r := range s.runs {
		if targetID == "" || r.TargetID == targetID {
			out = append(out, r)
		}
	}
	return "ok", out, nil
}

func (s *stubProbeService) GetRun(_ context.Context, runID string) (string, *codexcontract.ProbeRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trialHold {
		return cpaext.TrialHoldUninitializedStatus, nil, nil
	}
	r, ok := s.runs[runID]
	if !ok {
		return "ok", nil, nil
	}
	cp := r
	return "ok", &cp, nil
}

func (s *stubProbeService) ListTargetSummaries(context.Context) (string, []codexcontract.TargetDegradationSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trialHold {
		return cpaext.TrialHoldUninitializedStatus, nil, nil
	}
	return "ok", s.summaries, nil
}

func (s *stubProbeService) ListObservations(_ context.Context, targetID string, _ int) (string, []codexcontract.ResponseObservationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trialHold {
		return cpaext.TrialHoldUninitializedStatus, nil, nil
	}
	var out []codexcontract.ResponseObservationRecord
	for _, o := range s.observations {
		if targetID == "" || o.TargetID == targetID {
			out = append(out, o)
		}
	}
	return "ok", out, nil
}

func (s *stubProbeService) ListCoverageWindows(context.Context, int) (string, []codexcontract.CoverageWindowRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trialHold {
		return cpaext.TrialHoldUninitializedStatus, nil, nil
	}
	return "ok", s.coverages, nil
}

func (s *stubProbeService) OnPassiveObservation(context.Context, codexcontract.ResponseObservationRecord) {
}
func (s *stubProbeService) Start(context.Context) {}
func (s *stubProbeService) Stop()                 {}

func TestExtCodexTrialHoldUninitializedReturnsHTTP200AndBlocksMutations503(t *testing.T) {
	middleware.EngageProcessStartupWriteFreeze()
	defer middleware.ReleaseProcessStartupWriteFreeze()

	actSvc := newStubActivationService()
	actSvc.trialHold = true
	probeSvc := newStubProbeService()
	probeSvc.trialHold = true

	// 同时测试已注入服务报 trialHold 与 nil 服务回退两种场景。
	for _, tcName := range []string{"services_report_trial_hold", "nil_services"} {
		t.Run(tcName, func(t *testing.T) {
			var h *Handler
			if tcName == "nil_services" {
				h = NewHandler(nil, nil, nil)
			} else {
				h = NewHandler(&stubAuthority{writable: false, reason: cpaext.TrialHoldUninitializedStatus}, actSvc, probeSvc)
			}
			rt := &extmount.Router{CodexHandler: h}

			readCases := []struct {
				method  string
				subpath string
				body    string
				hasList string
			}{
				{http.MethodGet, "codex/activation/settings", "", ""},
				{http.MethodGet, "codex/activation/policies", "", "items"},
				{http.MethodGet, "codex/activation/logs", "", "items"},
				{http.MethodGet, "codex/probe/settings", "", ""},
				{http.MethodGet, "codex/probe/runs", "", "items"},
				{http.MethodGet, "codex/probe/runs/prb-1", "", ""},
				{http.MethodGet, "codex/probe/targets", "", "items"},
				{http.MethodGet, "codex/observations", "", "items"},
				{http.MethodGet, "codex/coverage", "", "items"},
			}
			for _, rc := range readCases {
				req := httptest.NewRequest(rc.method, "/api/v2/extensions/"+rc.subpath, strings.NewReader(rc.body))
				rec := httptest.NewRecorder()
				rt.ServeSubpath(rec, req, rc.subpath, true)

				if rec.Code != http.StatusOK {
					t.Fatalf("%s %s = %d, want 200; body=%s", rc.method, rc.subpath, rec.Code, rec.Body.String())
				}
				var payload map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
					t.Fatalf("%s %s invalid JSON: %v", rc.method, rc.subpath, err)
				}
				if payload["status"] != cpaext.TrialHoldUninitializedStatus {
					t.Fatalf("%s %s status = %v, want %q", rc.method, rc.subpath, payload["status"], cpaext.TrialHoldUninitializedStatus)
				}
				if rc.hasList != "" {
					arr, ok := payload[rc.hasList].([]any)
					if !ok || len(arr) != 0 {
						t.Fatalf("%s %s %s = %T(%v), want empty JSON array []", rc.method, rc.subpath, rc.hasList, payload[rc.hasList], payload[rc.hasList])
					}
				}
			}

			// 两个只读 preview POST 接口在 Trial Hold 下也必须返回 HTTP 200 而非 503/500。
			for _, p := range []struct {
				subpath string
				body    string
			}{
				{"codex/activation/preview", `{"schedule_mode":"cron","schedule_config":{"cron_expression":"0 */6 * * *"}}`},
				{"codex/probe/preview", `{"targets":[{"target_kind":"auth","target_id":"acc-1"}]}`},
			} {
				req := httptest.NewRequest(http.MethodPost, "/api/v2/extensions/"+p.subpath, strings.NewReader(p.body))
				rec := httptest.NewRecorder()
				rt.ServeSubpath(rec, req, p.subpath, true)
				if rec.Code != http.StatusOK {
					t.Fatalf("POST %s under Trial Hold = %d, want 200; body=%s", p.subpath, rec.Code, rec.Body.String())
				}
			}

			// 全部 6 个写接口在 Trial Hold 下必须返回 HTTP 503。
			writeCases := []struct {
				method  string
				subpath string
				body    string
			}{
				{http.MethodPut, "codex/activation/settings", `{"enabled":true}`},
				{http.MethodPut, "codex/activation/policies/acc-1", `{"mode":"disabled"}`},
				{http.MethodPost, "codex/activation/trigger", `{}`},
				{http.MethodPut, "codex/probe/settings", `{"action":"deprioritize"}`},
				{http.MethodPost, "codex/probe/run", `{"target":{"target_kind":"auth","target_id":"acc-1"}}`},
				{http.MethodPost, "codex/probe/batch", `{"targets":[{"target_kind":"auth","target_id":"acc-1"}]}`},
			}
			for _, wc := range writeCases {
				req := httptest.NewRequest(wc.method, "/api/v2/extensions/"+wc.subpath, strings.NewReader(wc.body))
				rec := httptest.NewRecorder()
				rt.ServeSubpath(rec, req, wc.subpath, true)
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("%s %s under Trial Hold = %d, want 503; body=%s", wc.method, wc.subpath, rec.Code, rec.Body.String())
				}
			}
		})
	}
}

func TestExtCodexAll17RoutesAndWriteAllowedGuard(t *testing.T) {
	auth := &stubAuthority{writable: true}
	actSvc := newStubActivationService()
	probeSvc := newStubProbeService()
	h := NewHandler(auth, actSvc, probeSvc)
	rt := &extmount.Router{CodexHandler: h}

	call := func(method, subpath, query, body string) *httptest.ResponseRecorder {
		targetURL := "/api/v2/extensions/" + subpath
		if query != "" {
			targetURL += "?" + query
		}
		req := httptest.NewRequest(method, targetURL, bytes.NewBufferString(body))
		req.Header.Set(cpaext.HeaderClientSession, "tab-sess-99")
		rec := httptest.NewRecorder()
		rt.ServeSubpath(rec, req, subpath, true)
		return rec
	}

	// 1-7: Activation 全部接口
	if rec := call(http.MethodGet, "codex/activation/settings", "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"settings"`) {
		t.Fatalf("GET activation/settings: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodPut, "codex/activation/settings", "", `{"enabled":true,"default_daily_budget":2}`); rec.Code != http.StatusOK || actSvc.lastSession != "tab-sess-99" {
		t.Fatalf("PUT activation/settings: %d %s session=%q", rec.Code, rec.Body.String(), actSvc.lastSession)
	}
	if rec := call(http.MethodPost, "codex/activation/preview", "", `{"schedule_mode":"time_points","schedule_config":{"time_points":["08:00"]}}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"act-prv-1"`) {
		t.Fatalf("POST activation/preview: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodGet, "codex/activation/policies", "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"acc-1"`) {
		t.Fatalf("GET activation/policies: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodPut, "codex/activation/policies/acc%2B2", "", `{"mode":"custom","daily_budget":1}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"acc+2"`) {
		t.Fatalf("PUT activation/policies/:accountId: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodPut, "codex/activation/policies/acc-1", "", `{"account_id":"other","mode":"disabled"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT activation/policies mismatch should return 400, got %d", rec.Code)
	}
	if rec := call(http.MethodGet, "codex/activation/logs", "account_id=acc-1&limit=5", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"log-1"`) {
		t.Fatalf("GET activation/logs: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodPost, "codex/activation/trigger", "", `{"account_ids":["acc-1"],"reconcile_only":true}`); rec.Code != http.StatusOK || !actSvc.lastTrigger.ReconcileOnly {
		t.Fatalf("POST activation/trigger: %d %s", rec.Code, rec.Body.String())
	}

	// 8-17: Probe / Observations / Coverage 全部接口
	if rec := call(http.MethodGet, "codex/probe/settings", "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"policy"`) {
		t.Fatalf("GET probe/settings: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodPut, "codex/probe/settings", "", `{"action":"deprioritize","hourly_budget_per_target":1}`); rec.Code != http.StatusOK || probeSvc.lastSession != "tab-sess-99" {
		t.Fatalf("PUT probe/settings: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodPost, "codex/probe/preview", "", `{"targets":[{"target_kind":"auth","target_id":"acc-1"}]}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"prb-prv-1"`) {
		t.Fatalf("POST probe/preview: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodPost, "codex/probe/run", "", `{"target":{"target_kind":"auth","target_id":"acc-1"}}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"prb-new"`) {
		t.Fatalf("POST probe/run: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodPost, "codex/probe/batch", "", `{"targets":[{"target_kind":"provider","target_id":"p-1"}]}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"prb-batch-p-1"`) {
		t.Fatalf("POST probe/batch: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodGet, "codex/probe/runs", "target_id=acc-1&limit=10", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"prb-1"`) {
		t.Fatalf("GET probe/runs: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodGet, "codex/probe/runs/prb-1", "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"suppressed_no_alternative"`) {
		t.Fatalf("GET probe/runs/:runId: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodGet, "codex/probe/runs/missing-id", "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing probe run should return 404, got %d", rec.Code)
	}
	if rec := call(http.MethodGet, "codex/probe/targets", "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"confirmed_degraded"`) {
		t.Fatalf("GET probe/targets: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodGet, "codex/observations", "target_id=acc-1&limit=20", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"att-1"`) {
		t.Fatalf("GET observations: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(http.MethodGet, "codex/coverage", "limit=20", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"expected_count":10`) {
		t.Fatalf("GET coverage: %d %s", rec.Code, rec.Body.String())
	}

	// 验证预算耗尽映射为 HTTP 429。
	probeSvc.budgetHit = true
	if rec := call(http.MethodPost, "codex/probe/run", "", `{"target":{"target_kind":"auth","target_id":"acc-1"}}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("budget exhausted should return 429, got %d %s", rec.Code, rec.Body.String())
	}
	probeSvc.budgetHit = false

	// 验证非数字 limit 返回 400，未知路由返回 404，错误方法返回 405。
	if rec := call(http.MethodGet, "codex/observations", "limit=abc", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid limit should return 400, got %d", rec.Code)
	}
	if rec := call(http.MethodGet, "codex/unknown/path", "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown subpath should return 404, got %d", rec.Code)
	}
	if rec := call(http.MethodDelete, "codex/probe/settings", "", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE probe/settings should return 405, got %d", rec.Code)
	}

	// 验证 authority.WriteAllowed 拒绝写操作。
	auth.mu.Lock()
	auth.writable = false
	auth.reason = cpaext.ReasonIdentityNotPersisted
	auth.mu.Unlock()
	if rec := call(http.MethodPut, "codex/probe/settings", "", `{"action":"deprioritize"}`); rec.Code != http.StatusConflict {
		t.Fatalf("WriteAllowed(identity_not_persisted) should return 409, got %d %s", rec.Code, rec.Body.String())
	}
	auth.mu.Lock()
	auth.reason = "read_only_policy"
	auth.mu.Unlock()
	if rec := call(http.MethodPost, "codex/activation/trigger", "", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("WriteAllowed(read_only_policy) should return 403, got %d %s", rec.Code, rec.Body.String())
	}
	if auth.writeChecks < 8 {
		t.Fatalf("expected authority.WriteAllowed to be invoked on every mutation, got %d", auth.writeChecks)
	}
}
