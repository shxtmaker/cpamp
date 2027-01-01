package codexprobe

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

func TestStage2_ObserveAndSelectiveProbeAndAutoRecoverWriteGates(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)

	var (
		diagPosts   atomic.Int32
		leasePuts   atomic.Int32
		leaseDels   atomic.Int32
		writerCalls atomic.Int32
	)
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-prb")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-prb",
				IdentityPersisted: true,
				BootID:            "boot-prb",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
		case r.URL.Path == cpaRoutingTargetsPath:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-prb", BootID: "boot-prb", AppliedRev: 1,
				Targets: []cpaext.RoutingTargetDTO{
					{TargetKind: "auth", TargetID: "acc-1", Provider: "codex", BindingRev: "rev-1", Available: true},
				},
			})
		case r.URL.Path == cpaDiagnosticRunsPath && r.Method == http.MethodPost:
			diagPosts.Add(1)
			topP := 1.0
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID:     "diag-1",
				Status: cpaext.DiagnosticStatusSucceeded,
				Model:  "gpt-5.4",
				Observation: &cpaext.ResponseObservationDTO{
					ResponseModel: "gpt-5.4",
					ResponseTopP:  &topP,
				},
			})
		case r.URL.Path == "/v8/management/extensions/writer/claim" || r.URL.Path == "/v8/management/extensions/writer/fence":
			writerCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesPath+"/"):
			if r.Method == http.MethodPut {
				leasePuts.Add(1)
			} else if r.Method == http.MethodDelete {
				leaseDels.Add(1)
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	// 1. 默认 observe 模式：手动探针、批量探针、定时巡检、被动复核均发 0 条远端写请求！
	storeObs := newMemoryCodexStore()
	_ = storeObs.SaveProbePolicy(ctx, codexcontract.ProbePolicyConfig{
		ServerID: "srv-prb", Action: codexcontract.ProbeActionDeprioritize,
		AutoRecheckOnPassive: true, ScheduledEnabled: true, ScheduledIntervalMin: 5,
		HourlyBudgetPerTarget: 5, DefaultModel: "gpt-5.4", LeaseDurationSec: 300,
	})
	authObs := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client())
	_, outboxObs := newWave1LeaseFixture(t, authObs, func() time.Time { return now })
	svcObs := New(authObs, storeObs, outboxObs, Options{NowFunc: func() time.Time { return now }})

	var wna *WriteNotAllowedError
	if _, err := svcObs.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1", BindingRev: "rev-1", Model: "gpt-5.4"},
	}, "tab"); !errors.As(err, &wna) || wna.Reason != cpaext.ReasonWriteModeObserve {
		t.Fatalf("observe RunSingleProbe expected WriteNotAllowedError(write_mode_observe), got %v", err)
	}
	if _, err := svcObs.RunBatchProbe(ctx, codexcontract.ProbeBatchTriggerRequest{
		Targets: []codexcontract.ProbeTargetSpec{{TargetKind: "auth", TargetID: "acc-1", BindingRev: "rev-1", Model: "gpt-5.4"}},
	}, "tab"); !errors.As(err, &wna) {
		t.Fatalf("observe RunBatchProbe expected WriteNotAllowedError, got %v", err)
	}
	svcObs.runScheduledCycle(ctx)
	badTopP := 0.2
	svcObs.OnPassiveObservation(ctx, codexcontract.ResponseObservationRecord{
		TargetKind: "auth", TargetID: "acc-1", Model: "gpt-5.4",
		TopPComparable: true, TopPAnomalous: true, ResponseTopP: &badTopP, ObservedAtMS: now.UnixMilli(),
	})
	svcObs.Stop()

	if diagPosts.Load() != 0 || leasePuts.Load() != 0 || leaseDels.Load() != 0 || writerCalls.Load() != 0 {
		t.Fatalf("observe mode leaked codexprobe writes: diag=%d puts=%d dels=%d writer=%d",
			diagPosts.Load(), leasePuts.Load(), leaseDels.Load(), writerCalls.Load())
	}

	// 2. guarded 模式仅启用 quota_auto（未启用 probe_auto）：拒绝主动探针（0 远端写入）。
	authNoProbe := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).
		WithWritePolicy(cpaext.GuardedWritePolicy(cpaext.ActionQuotaAuto))
	svcNoProbe := New(authNoProbe, storeObs, outboxObs, Options{NowFunc: func() time.Time { return now }})
	if _, err := svcNoProbe.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1", BindingRev: "rev-1", Model: "gpt-5.4"},
	}, "tab"); !errors.As(err, &wna) || wna.Reason != cpaext.ReasonActionNotEnabled {
		t.Fatalf("guarded without probe_auto expected WriteNotAllowedError(action_not_enabled), got %v", err)
	}
	if diagPosts.Load() != 0 {
		t.Fatalf("guarded without probe_auto leaked %d diagnostic POSTs, want 0", diagPosts.Load())
	}

	// 3. guarded + probe_auto（未启用 auto_recover）：探针可运行，但健康恢复时不发 DELETE！
	storeSel := newMemoryCodexStore()
	_ = storeSel.SaveProbePolicy(ctx, codexcontract.ProbePolicyConfig{
		ServerID: "srv-prb", Action: codexcontract.ProbeActionDeprioritize,
		HourlyBudgetPerTarget: 5, DefaultModel: "gpt-5.4", LeaseDurationSec: 300,
	})
	// 预置一条历史已降权探针记录，使本次正常探针进入恢复分支。
	_ = storeSel.UpsertProbeRun(ctx, codexcontract.ProbeRunRecord{
		RunID: "prior-deg", ServerID: "srv-prb", TargetKind: "auth", TargetID: "acc-1",
		BindingRev: "rev-1", Model: "gpt-5.4", Verdict: codexcontract.ProbeVerdictConfirmedDegraded,
		ActionTaken: ActionTakenDeprioritize, StartedAtMS: now.Add(-10 * time.Minute).UnixMilli(),
		FinishedAtMS: now.Add(-10 * time.Minute).UnixMilli(), UpdatedAtMS: now.Add(-10 * time.Minute).UnixMilli(),
	})
	authProbeOnly := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).
		WithWritePolicy(cpaext.GuardedWritePolicy(cpaext.ActionProbeAuto))
	_, outboxProbeOnly := newWave1LeaseFixture(t, authProbeOnly, func() time.Time { return now })
	svcProbeOnly := New(authProbeOnly, storeSel, outboxProbeOnly, Options{NowFunc: func() time.Time { return now }})
	run, err := svcProbeOnly.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1", BindingRev: "rev-1", Model: "gpt-5.4"},
	}, "tab")
	if err != nil {
		t.Fatalf("guarded+probe_auto RunSingleProbe failed: %v", err)
	}
	if diagPosts.Load() != 1 {
		t.Fatalf("expected 1 text diagnostic POST, got %d", diagPosts.Load())
	}
	if leaseDels.Load() != 0 || run.ActionTaken == ActionTakenLeaseRevoked {
		t.Fatalf("auto_recover disabled must block recovery DELETE: dels=%d action=%q detail=%s", leaseDels.Load(), run.ActionTaken, run.DetailJSON)
	}
}
