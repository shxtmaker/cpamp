package codexactivation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

func TestStage2_ObserveAndSelectiveActivationWriteGate(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock(time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC))

	var diagPosts atomic.Int32
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-act")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-act",
				IdentityPersisted: true,
				BootID:            "boot-act",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapQuotaReadV1, cpaext.CapDiagnosticRunV1},
			})
		case r.URL.Path == cpaRoutingTargetsPath:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-act", BootID: "boot-act", AppliedRev: 1,
				Targets: []cpaext.RoutingTargetDTO{
					{TargetKind: "auth", TargetID: "acc-1", Provider: "codex", BindingRev: "rev-1", Available: true},
				},
			})
		case r.URL.Path == cpaQuotaReadPath:
			used := 0.0
			weekly := 10.0
			resetAfter := int64(18000)
			_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
				JobID: "q-1", Status: "ok", ServerID: "srv-act", BootID: "boot-act", Complete: true,
				Metadata: map[string]any{"plan_type": "plus"},
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "5h", Kind: "window", Period: "5h", UsedPercent: &used, ResetAfterSeconds: &resetAfter},
					{Key: "7d", Kind: "window", Period: "7d", UsedPercent: &weekly},
				},
			})
		case r.URL.Path == cpaDiagnosticRunsPath && r.Method == http.MethodPost:
			diagPosts.Add(1)
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID: "act-run-1", Status: cpaext.DiagnosticStatusSucceeded,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	repo := newTestExtCodexRepo(t, true)
	// 先写入启用状态的激活配置，测试观察模式与动作白名单能否彻底拦截远端激活请求。
	settings := DefaultActivationSettings("srv-act")
	settings.Enabled = true
	settings.DefaultScheduleMode = codexcontract.ScheduleModeInterval
	settings.DefaultScheduleConfig = codexcontract.ScheduleConfig{Timezone: "UTC", IntervalMinutes: 30}
	if err := repo.SaveActivationSettings(ctx, settings); err != nil {
		t.Fatalf("SaveActivationSettings: %v", err)
	}

	// 1. 默认 observe 模式：手动触发与后台调度均发 0 条远端 diagnostic-runs POST！
	authObs := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client())
	svcObs := New(Config{Authority: authObs, Store: repo, Now: clk.Now, Sleep: clk.Sleep})
	if _, err := svcObs.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{"acc-1"}}, "tab"); err == nil {
		t.Fatal("observe TriggerManual expected error, got nil")
	}
	svcObs.RunSchedulerTick(ctx)
	if diagPosts.Load() != 0 {
		t.Fatalf("observe activation leaked %d diagnostic-runs POSTs, want 0", diagPosts.Load())
	}

	// 2. guarded 模式但未启用 probe_auto：手动触发与后台调度同样发 0 条远端 diagnostic-runs POST！
	authNoProbe := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).
		WithWritePolicy(cpaext.GuardedWritePolicy(cpaext.ActionQuotaAuto))
	svcNoProbe := New(Config{Authority: authNoProbe, Store: repo, Now: clk.Now, Sleep: clk.Sleep})
	if _, err := svcNoProbe.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{"acc-1"}}, "tab"); err == nil {
		t.Fatal("guarded without probe_auto TriggerManual expected error, got nil")
	}
	svcNoProbe.RunSchedulerTick(ctx)
	if diagPosts.Load() != 0 {
		t.Fatalf("guarded without probe_auto leaked %d diagnostic-runs POSTs, want 0", diagPosts.Load())
	}
}
