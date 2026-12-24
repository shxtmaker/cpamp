package codexactivation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extcodex"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/quotasnapshot"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
	_ "modernc.org/sqlite"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.Advance(d)
	return nil
}

type fakeAuthority struct {
	mu       sync.Mutex
	snapshot cpaext.AuthoritySnapshot
	handler  func(ctx context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error)
}

func newDefaultFakeAuthority(handler func(ctx context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error)) *fakeAuthority {
	return &fakeAuthority{
		snapshot: cpaext.AuthoritySnapshot{
			Mode:              cpaext.ModeManaged,
			ServerID:          "srv-codex-1",
			IdentityPersisted: true,
			BootID:            "boot-1",
			Supported:         true,
			Writable:          true,
			Capabilities: cpaext.CapabilitiesDTO{
				ServerID:          "srv-codex-1",
				IdentityPersisted: true,
				BootID:            "boot-1",
				Capabilities:      []string{cpaext.CapQuotaReadV1, cpaext.CapDiagnosticRunV1},
			},
		},
		handler: handler,
	}
}

func (a *fakeAuthority) Snapshot(_ context.Context) (cpaext.AuthoritySnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snapshot, nil
}

func (a *fakeAuthority) Capabilities(_ context.Context) (cpaext.CapabilitiesDTO, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snapshot.Capabilities, a.snapshot.Supported, nil
}

func (a *fakeAuthority) Do(ctx context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
	return a.handler(ctx, req)
}

func (a *fakeAuthority) WriteAllowed(_ context.Context) (bool, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snapshot.Writable, a.snapshot.ReadOnlyReason
}

type spyQuotaWriter struct {
	mu       sync.Mutex
	requests []quotasnapshot.WriteRequest
}

func (w *spyQuotaWriter) Write(_ context.Context, req quotasnapshot.WriteRequest) (quotasnapshot.WriteResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.requests = append(w.requests, req)
	return quotasnapshot.WriteResponse{ObservedAtMS: time.Now().UnixMilli()}, nil
}

func newTestExtCodexRepo(t *testing.T, migrate bool) *extcodex.Repository {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)", filepath.Join(t.TempDir(), "act.sqlite"))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if migrate {
		if err := sqlite.MigrateExtCPAWave1(db); err != nil {
			t.Fatalf("migrate wave1: %v", err)
		}
		if err := sqlite.MigrateExtCPAWave2(db); err != nil {
			t.Fatalf("migrate wave2: %v", err)
		}
	}
	return extcodex.New(db)
}

func jsonResp(status int, payload any) cpaext.ManagementResponse {
	b, _ := json.Marshal(payload)
	return cpaext.ManagementResponse{StatusCode: status, Body: b}
}

func f64p(v float64) *float64 { return &v }
func i64p(v int64) *int64     { return &v }

func codexTargetsResp(targets ...cpaext.RoutingTargetDTO) cpaext.ManagementResponse {
	return jsonResp(http.StatusOK, cpaext.RoutingTargetsDTO{
		ServerID: "srv-codex-1",
		BootID:   "boot-1",
		Targets:  targets,
	})
}

func enableActivationSettings(t *testing.T, svc *Service) {
	t.Helper()
	s := DefaultActivationSettings("srv-codex-1")
	s.Enabled = true
	if _, err := svc.SaveSettings(context.Background(), s, "sess-1"); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
}

func TestPrecedenceHierarchyAndPlanAllowlist(t *testing.T) {
	base := DefaultActivationSettings("srv-1")
	base.Enabled = true
	base.DefaultDailyBudget = 2
	base.DefaultScheduleMode = codexcontract.ScheduleModeResetFollow

	customPol := codexcontract.AccountPolicy{
		AccountID:    "acc-1",
		Mode:         codexcontract.AccountPolicyCustom,
		ScheduleMode: codexcontract.ScheduleModeTimePoints,
		DailyBudget:  4,
	}
	disabledPol := codexcontract.AccountPolicy{AccountID: "acc-1", Mode: codexcontract.AccountPolicyDisabled}
	inheritPol := codexcontract.AccountPolicy{AccountID: "acc-1", Mode: codexcontract.AccountPolicyInherit}

	// EmergencyStop > Enabled > AccountDisabled > AccountCustom > GlobalDefault
	em := base
	em.EmergencyStop = true
	if eff := ResolveEffectivePolicy(em, customPol); eff.Allowed || eff.SkipReason != "emergency_stop" {
		t.Fatalf("EmergencyStop must override all, got %#v", eff)
	}

	off := base
	off.Enabled = false
	if eff := ResolveEffectivePolicy(off, customPol); eff.Allowed || eff.SkipReason != "global_disabled" {
		t.Fatalf("Global disabled must override custom, got %#v", eff)
	}

	if eff := ResolveEffectivePolicy(base, disabledPol); eff.Allowed || eff.SkipReason != "account_disabled" {
		t.Fatalf("AccountDisabled must block account, got %#v", eff)
	}

	if eff := ResolveEffectivePolicy(base, customPol); !eff.Allowed || eff.ScheduleMode != codexcontract.ScheduleModeTimePoints || eff.DailyBudget != 4 {
		t.Fatalf("AccountCustom should override GlobalDefault, got %#v", eff)
	}

	if eff := ResolveEffectivePolicy(base, inheritPol); !eff.Allowed || eff.ScheduleMode != codexcontract.ScheduleModeResetFollow || eff.DailyBudget != 2 {
		t.Fatalf("Inherit should use GlobalDefault, got %#v", eff)
	}
}

func TestV22WindowStateMachineStateAStateBAndStateCVariants(t *testing.T) {
	ctx := context.Background()
	baseNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	target := cpaext.RoutingTargetDTO{
		TargetID:    "auth-plus-1",
		TargetKind:  "auth",
		Provider:    "codex",
		DisplayName: "plus@example.com",
		AuthIndex:   "idx-1",
		BindingRev:  "rev-1",
		Available:   true,
	}

	t.Run("StateA_ActiveInProgress_SkipsAndUpdatesAnchor", func(t *testing.T) {
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)
		var diagCalls atomic.Int32
		resetAt := baseNow.Add(3 * time.Hour).UnixMilli()

		auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			switch req.Path {
			case cpaRoutingTargetsPath:
				return codexTargetsResp(target), nil
			case cpaQuotaReadPath:
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status:           "ok",
					Complete:         true,
					ObservedAtUnixMS: clk.Now().UnixMilli(),
					Metadata:         map[string]any{"plan_type": "plus", "workspace_id": "ws-1"},
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(15), ResetAtMS: i64p(resetAt)},
						{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(30), ResetAtMS: i64p(baseNow.Add(5 * 24 * time.Hour).UnixMilli())},
					},
				}), nil
			case cpaDiagnosticRunsPath:
				diagCalls.Add(1)
				return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{Status: "succeeded"}), nil
			}
			return jsonResp(http.StatusNotFound, nil), nil
		})

		svc := New(Config{Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep})
		enableActivationSettings(t, svc)

		res, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
		if err != nil || len(res.Results) != 1 {
			t.Fatalf("TriggerManual: res=%#v err=%v", res, err)
		}
		if diagCalls.Load() != 0 {
			t.Fatalf("State A must dispatch 0 requests, got %d", diagCalls.Load())
		}
		if res.Results[0].WindowState != codexcontract.WindowStateActiveInProgress || res.Results[0].Status != codexcontract.ActivationStatusSkipped {
			t.Fatalf("unexpected State A result: %#v", res.Results[0])
		}
		pol, _, _ := repo.GetAccountPolicy(ctx, "srv-codex-1", target.TargetID)
		if pol.LastConfirmedResetAtMS != resetAt {
			t.Fatalf("anchor = %d, want %d", pol.LastConfirmedResetAtMS, resetAt)
		}
	})

	t.Run("StateB_ConfirmedZeroAnchorWithin120s_SkipsNoDoubleActivate", func(t *testing.T) {
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)
		var diagCalls atomic.Int32
		localAnchor := baseNow.Add(5 * time.Hour).UnixMilli()
		upstreamReset := localAnchor + 45_000 // +45s（在 ±120s 容差内）

		// 预置本地已确认锚点
		if err := repo.UpdateAccountConfirmedAnchor(ctx, "srv-codex-1", target.TargetID, codexcontract.WindowStateActiveConfirmedZero, localAnchor, baseNow.UnixMilli()); err != nil {
			t.Fatalf("seed anchor: %v", err)
		}

		auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			switch req.Path {
			case cpaRoutingTargetsPath:
				return codexTargetsResp(target), nil
			case cpaQuotaReadPath:
				// 即便 reset_after_seconds=17990，存在未过期本地确认锚点也必须命中 State B 跳过！
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status:   "ok",
					Complete: true,
					Metadata: map[string]any{"plan_type": "plus"},
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0), ResetAtMS: i64p(upstreamReset), ResetAfterSeconds: i64p(17990)},
						{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(20)},
					},
				}), nil
			case cpaDiagnosticRunsPath:
				diagCalls.Add(1)
				return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{Status: "succeeded"}), nil
			}
			return jsonResp(http.StatusNotFound, nil), nil
		})

		svc := New(Config{Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep})
		enableActivationSettings(t, svc)

		res, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
		if err != nil || len(res.Results) != 1 {
			t.Fatalf("TriggerManual: res=%#v err=%v", res, err)
		}
		if diagCalls.Load() != 0 {
			t.Fatalf("State B must dispatch 0 requests, got %d", diagCalls.Load())
		}
		if res.Results[0].WindowState != codexcontract.WindowStateActiveConfirmedZero || res.Results[0].Status != codexcontract.ActivationStatusSkipped {
			t.Fatalf("unexpected State B result: %#v", res.Results[0])
		}
	})

	t.Run("StateC3_3sDriftFloatingWindow_DispatchesExactlyOnceAndWritesQuotaSnapshot", func(t *testing.T) {
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)
		spy := &spyQuotaWriter{}
		var quotaReads, diagPosts atomic.Int32
		lockedResetAt := baseNow.Add(5*time.Hour + 5*time.Second).UnixMilli()

		auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			switch req.Path {
			case cpaRoutingTargetsPath:
				return codexTargetsResp(target), nil
			case cpaQuotaReadPath:
				n := quotaReads.Add(1)
				switch n {
				case 1:
					// 仅返回未来 reset_at（不含 reset_after_seconds>=17940），触发 3s 二次漂移复核。
					return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
						Status:   "ok",
						Complete: true,
						Metadata: map[string]any{"plan_type": "plus", "workspace_id": "ws-drift"},
						Metrics: []cpaext.QuotaMetricDTO{
							{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0), ResetAtMS: i64p(clk.Now().Add(4 * time.Hour).UnixMilli())},
							{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(40)},
						},
					}), nil
				case 2:
					// 3s 后 clk.Now() 前进了 3s，reset_at 也漂移了 +3000ms (>= 2000ms) -> 浮动未激活态！
					return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
						Status:   "ok",
						Complete: true,
						Metadata: map[string]any{"plan_type": "plus", "workspace_id": "ws-drift"},
						Metrics: []cpaext.QuotaMetricDTO{
							{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0), ResetAtMS: i64p(clk.Now().Add(4 * time.Hour).UnixMilli())},
							{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(40)},
						},
					}), nil
				default:
					// 激活成功后的只读核验 quota-read（Complete: true -> complete 模式写回 quotasnapshot）。
					return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
						Status:           "ok",
						Complete:         true,
						ObservedAtUnixMS: clk.Now().UnixMilli(),
						Metadata:         map[string]any{"plan_type": "plus", "workspace_id": "ws-drift", "email": "plus@example.com"},
						Metrics: []cpaext.QuotaMetricDTO{
							{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(1), ResetAtMS: i64p(lockedResetAt)},
							{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(40), ResetAtMS: i64p(baseNow.Add(6 * 24 * time.Hour).UnixMilli())},
						},
					}), nil
				}
			case cpaDiagnosticRunsPath:
				diagPosts.Add(1)
				var reqDTO cpaext.DiagnosticRunRequestDTO
				_ = json.Unmarshal(req.Body, &reqDTO)
				if reqDTO.Kind != cpaext.DiagnosticKindActivation || reqDTO.TemplateVersion != cpaext.DiagnosticTemplateCodexActivationV1 || !reqDTO.YieldOnInFlight {
					t.Errorf("unexpected diagnostic run request: %#v", reqDTO)
				}
				return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{
					ID:              reqDTO.RunID,
					RunID:           reqDTO.RunID,
					StepID:          reqDTO.StepID,
					Status:          cpaext.DiagnosticStatusSucceeded,
					InnerHTTPStatus: 200,
					LatencyMS:       280,
					Usage:           &cpaext.DiagnosticRunUsageDTO{InputTokens: 15, OutputTokens: 6, TotalTokens: 21},
				}), nil
			}
			return jsonResp(http.StatusNotFound, nil), nil
		})

		svc := New(Config{Authority: auth, Store: repo, QuotaWriter: spy, Now: clk.Now, Sleep: clk.Sleep})
		enableActivationSettings(t, svc)

		res, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
		if err != nil || len(res.Results) != 1 {
			t.Fatalf("TriggerManual: res=%#v err=%v", res, err)
		}
		if quotaReads.Load() != 3 || diagPosts.Load() != 1 {
			t.Fatalf("quotaReads=%d diagPosts=%d, want 3 / 1", quotaReads.Load(), diagPosts.Load())
		}
		got := res.Results[0]
		if got.Status != codexcontract.ActivationStatusConfirmed || got.ConfirmedResetAtMS != lockedResetAt || got.InputTokens != 15 {
			t.Fatalf("unexpected confirmed log: %#v", got)
		}
		if len(spy.requests) != 1 || spy.requests[0].Entries[0].Observation.InventoryMode != "complete" || len(spy.requests[0].Entries[0].Windows) != 2 {
			t.Fatalf("unexpected quotasnapshot write: %#v", spy.requests)
		}
	})

	t.Run("StateC3_LockedZeroWindowOn3sRecheck_ClassifiesStateBZeroDispatch", func(t *testing.T) {
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)
		var quotaReads, diagPosts atomic.Int32
		fixedReset := baseNow.Add(4*time.Hour + 30*time.Minute).UnixMilli()

		auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			switch req.Path {
			case cpaRoutingTargetsPath:
				return codexTargetsResp(target), nil
			case cpaQuotaReadPath:
				quotaReads.Add(1)
				// 两次读取返回相同锁定 reset_at（未随墙钟平移）-> 外部客户端已激活且仍为 0%！
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status:   "ok",
					Complete: true,
					Metadata: map[string]any{"plan_type": "plus"},
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0), ResetAtMS: i64p(fixedReset)},
						{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(20)},
					},
				}), nil
			case cpaDiagnosticRunsPath:
				diagPosts.Add(1)
				return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{Status: "succeeded"}), nil
			}
			return jsonResp(http.StatusNotFound, nil), nil
		})

		svc := New(Config{Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep})
		enableActivationSettings(t, svc)

		res, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
		if err != nil || len(res.Results) != 1 {
			t.Fatalf("TriggerManual: res=%#v err=%v", res, err)
		}
		if quotaReads.Load() != 2 || diagPosts.Load() != 0 {
			t.Fatalf("locked 0%% window must do 2 quota reads and 0 dispatches; got reads=%d posts=%d", quotaReads.Load(), diagPosts.Load())
		}
		if res.Results[0].WindowState != codexcontract.WindowStateActiveConfirmedZero || res.Results[0].SkipReason != "window_reset_at_locked_on_recheck" {
			t.Fatalf("unexpected locked window log: %#v", res.Results[0])
		}
		pol, _, _ := repo.GetAccountPolicy(ctx, "srv-codex-1", target.TargetID)
		if pol.LastConfirmedResetAtMS != fixedReset {
			t.Fatalf("locked 0%% window must record anchor %d, got %d", fixedReset, pol.LastConfirmedResetAtMS)
		}
	})

	t.Run("StateC1_MissingResetAt_And_StateC2_ResetAfter17940_DispatchAndPartialSnapshot", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			metric cpaext.QuotaMetricDTO
		}{
			{
				name:   "C1_missing_reset_at",
				metric: cpaext.QuotaMetricDTO{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0)},
			},
			{
				name:   "C2_reset_after_17960",
				metric: cpaext.QuotaMetricDTO{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0), ResetAtMS: i64p(baseNow.Add(5 * time.Hour).UnixMilli()), ResetAfterSeconds: i64p(17960)},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clk := newFakeClock(baseNow)
				repo := newTestExtCodexRepo(t, true)
				spy := &spyQuotaWriter{}
				var diagPosts atomic.Int32
				var quotaReads atomic.Int32
				lockedReset := baseNow.Add(5 * time.Hour).UnixMilli()

				auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
					switch req.Path {
					case cpaRoutingTargetsPath:
						return codexTargetsResp(target), nil
					case cpaQuotaReadPath:
						if quotaReads.Add(1) == 1 {
							return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
								Status:   "ok",
								Complete: true,
								Metadata: map[string]any{"plan_type": "plus"},
								Metrics: []cpaext.QuotaMetricDTO{
									tc.metric,
									{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(50)},
								},
							}), nil
						}
						// 验证 Complete=false 时写回 InventoryMode="partial"。
						return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
							Status:           "ok",
							Complete:         false,
							ObservedAtUnixMS: clk.Now().UnixMilli(),
							Metadata:         map[string]any{"plan_type": "plus"},
							Metrics: []cpaext.QuotaMetricDTO{
								{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0), ResetAtMS: i64p(lockedReset)},
							},
						}), nil
					case cpaDiagnosticRunsPath:
						diagPosts.Add(1)
						var reqDTO cpaext.DiagnosticRunRequestDTO
						_ = json.Unmarshal(req.Body, &reqDTO)
						return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{
							ID: reqDTO.RunID, RunID: reqDTO.RunID, StepID: reqDTO.StepID,
							Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200,
						}), nil
					}
					return jsonResp(http.StatusNotFound, nil), nil
				})

				svc := New(Config{Authority: auth, Store: repo, QuotaWriter: spy, Now: clk.Now, Sleep: clk.Sleep})
				enableActivationSettings(t, svc)

				res, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
				if err != nil || len(res.Results) != 1 || res.Results[0].Status != codexcontract.ActivationStatusConfirmed {
					t.Fatalf("unexpected result: res=%#v err=%v", res, err)
				}
				if diagPosts.Load() != 1 || quotaReads.Load() != 2 {
					t.Fatalf("posts=%d reads=%d, want 1/2", diagPosts.Load(), quotaReads.Load())
				}
				if len(spy.requests) != 1 || spy.requests[0].Entries[0].Observation.InventoryMode != "partial" {
					t.Fatalf("expected partial InventoryMode, got %#v", spy.requests)
				}
			})
		}
	})
}

func TestWeeklyCeilingYieldAndUncertainReconcileWithoutNewRunID(t *testing.T) {
	ctx := context.Background()
	baseNow := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	target := cpaext.RoutingTargetDTO{
		TargetID:    "auth-plus-2",
		TargetKind:  "auth",
		Provider:    "codex",
		DisplayName: "user2@example.com",
		AuthIndex:   "idx-2",
		BindingRev:  "rev-2",
		Available:   true,
	}

	t.Run("WeeklyCeiling95BlocksDispatch", func(t *testing.T) {
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)
		var diagPosts atomic.Int32

		auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			switch req.Path {
			case cpaRoutingTargetsPath:
				return codexTargetsResp(target), nil
			case cpaQuotaReadPath:
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status:   "ok",
					Complete: true,
					Metadata: map[string]any{"plan_type": "plus"},
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0)},
						{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(95.0)},
					},
				}), nil
			case cpaDiagnosticRunsPath:
				diagPosts.Add(1)
				return jsonResp(http.StatusOK, nil), nil
			}
			return jsonResp(http.StatusNotFound, nil), nil
		})

		svc := New(Config{Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep})
		enableActivationSettings(t, svc)

		res, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
		if err != nil || len(res.Results) != 1 || res.Results[0].SkipReason != "weekly_ceiling_reached" || diagPosts.Load() != 0 {
			t.Fatalf("weekly ceiling failed: res=%#v posts=%d err=%v", res, diagPosts.Load(), err)
		}
	})

	t.Run("YieldedDoesNotMarkConfirmed", func(t *testing.T) {
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)

		auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			switch req.Path {
			case cpaRoutingTargetsPath:
				return codexTargetsResp(target), nil
			case cpaQuotaReadPath:
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status:   "ok",
					Complete: true,
					Metadata: map[string]any{"plan_type": "plus"},
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0)},
						{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(10)},
					},
				}), nil
			case cpaDiagnosticRunsPath:
				var reqDTO cpaext.DiagnosticRunRequestDTO
				_ = json.Unmarshal(req.Body, &reqDTO)
				return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{
					ID: reqDTO.RunID, RunID: reqDTO.RunID, StepID: reqDTO.StepID,
					Status: cpaext.DiagnosticStatusYielded, YieldedReason: "target_auth_in_flight_business",
				}), nil
			}
			return jsonResp(http.StatusNotFound, nil), nil
		})

		svc := New(Config{Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep})
		enableActivationSettings(t, svc)

		res, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
		if err != nil || len(res.Results) != 1 {
			t.Fatalf("TriggerManual: res=%#v err=%v", res, err)
		}
		if res.Results[0].Status != codexcontract.ActivationStatusYielded || res.Results[0].ConfirmedResetAtMS != 0 {
			t.Fatalf("yielded must not mark confirmed: %#v", res.Results[0])
		}
	})

	t.Run("UncertainReconcilesOnlyViaOriginalRunIDNeverMintsNewRunID", func(t *testing.T) {
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)
		spy := &spyQuotaWriter{}
		var postCount, getCount atomic.Int32
		var capturedRunID string
		var mu sync.Mutex
		verifiedReset := baseNow.Add(5 * time.Hour).UnixMilli()

		auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			switch {
			case req.Path == cpaRoutingTargetsPath:
				return codexTargetsResp(target), nil
			case req.Path == cpaQuotaReadPath:
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status:           "ok",
					Complete:         true,
					ObservedAtUnixMS: clk.Now().UnixMilli(),
					Metadata:         map[string]any{"plan_type": "plus"},
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0), ResetAtMS: i64p(verifiedReset), ResetAfterSeconds: i64p(17980)},
						{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(20)},
					},
				}), nil
			case req.Path == cpaDiagnosticRunsPath && req.Method == http.MethodPost:
				postCount.Add(1)
				var reqDTO cpaext.DiagnosticRunRequestDTO
				_ = json.Unmarshal(req.Body, &reqDTO)
				mu.Lock()
				capturedRunID = reqDTO.RunID
				mu.Unlock()
				// 首次发送遭遇网络超时 -> 必须标 uncertain。
				return cpaext.ManagementResponse{}, errors.New("upstream connection timeout")
			case strings.HasPrefix(req.Path, cpaDiagnosticRunsPath+"/") && req.Method == http.MethodGet:
				getCount.Add(1)
				mu.Lock()
				wantSuffix := "/" + capturedRunID
				origID := capturedRunID
				mu.Unlock()
				if !strings.HasSuffix(req.Path, wantSuffix) {
					t.Errorf("reconcile queried %q, want suffix %q", req.Path, wantSuffix)
				}
				return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{
					ID: origID, RunID: origID, StepID: "activate",
					Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200,
				}), nil
			}
			return jsonResp(http.StatusNotFound, nil), nil
		})

		svc := New(Config{Authority: auth, Store: repo, QuotaWriter: spy, Now: clk.Now, Sleep: clk.Sleep})
		enableActivationSettings(t, svc)

		// 第 1 次触发 -> 网络超时 -> 标记 uncertain，保留原 run_id。
		res1, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
		if err != nil || len(res1.Results) != 1 || res1.Results[0].Status != codexcontract.ActivationStatusUncertain {
			t.Fatalf("expected uncertain on timeout: res=%#v err=%v", res1, err)
		}
		origRunID := res1.Results[0].RunID
		if origRunID == "" || postCount.Load() != 1 {
			t.Fatalf("origRunID=%q postCount=%d", origRunID, postCount.Load())
		}

		// 第 2 次对账（ReconcileOnly=true）：仅查原 run_id + quota-read，严禁新增 POST！
		res2, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{ReconcileOnly: true}, "sess")
		if err != nil || len(res2.Results) != 1 {
			t.Fatalf("reconcile failed: res=%#v err=%v", res2, err)
		}
		if postCount.Load() != 1 {
			t.Fatalf("reconcile MUST NOT POST a new run_id; postCount=%d", postCount.Load())
		}
		if getCount.Load() != 1 || res2.Results[0].RunID != origRunID || res2.Results[0].Status != codexcontract.ActivationStatusConfirmed {
			t.Fatalf("unexpected reconciled log: getCount=%d log=%#v", getCount.Load(), res2.Results[0])
		}
		if len(spy.requests) != 1 {
			t.Fatalf("reconciled confirmation must write quotasnapshot, got %d writes", len(spy.requests))
		}
	})
}

func TestRealQuotaSnapshotServiceWriteIntegrationAndTrialHoldSuspension(t *testing.T) {
	ctx := context.Background()
	baseNow := time.Now().UTC().Truncate(time.Second)
	clk := newFakeClock(baseNow)

	// 1. 真实 *quotasnapshot.Service 端到端写回验证！
	mainStore, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatalf("open main store: %v", err)
	}
	t.Cleanup(func() { _ = mainStore.Close() })
	realQuotaSvc := quotasnapshot.New(mainStore)

	repo := newTestExtCodexRepo(t, true)
	target := cpaext.RoutingTargetDTO{
		TargetID:    "auth-real-qs",
		TargetKind:  "auth",
		Provider:    "codex",
		DisplayName: "codex-plus.json",
		AuthIndex:   "idx-real-1",
		BindingRev:  "rev-real",
		Available:   true,
	}
	locked5h := baseNow.Add(5 * time.Hour).UnixMilli()
	locked7d := baseNow.Add(7 * 24 * time.Hour).UnixMilli()
	var reads atomic.Int32

	auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
		switch req.Path {
		case cpaRoutingTargetsPath:
			return codexTargetsResp(target), nil
		case cpaQuotaReadPath:
			if reads.Add(1) == 1 {
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status: "ok", Complete: true, ObservedAtUnixMS: clk.Now().UnixMilli(),
					Metadata: map[string]any{"plan_type": "plus", "workspace_id": "ws-real", "email": "real@example.com"},
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0)},
						{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(12), ResetAtMS: i64p(locked7d)},
					},
				}), nil
			}
			return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
				Status: "ok", Complete: true, ObservedAtUnixMS: clk.Now().UnixMilli(),
				Metadata: map[string]any{"plan_type": "plus", "workspace_id": "ws-real", "email": "real@example.com"},
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(1), ResetAtMS: i64p(locked5h)},
					{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(12), ResetAtMS: i64p(locked7d)},
				},
			}), nil
		case cpaDiagnosticRunsPath:
			var reqDTO cpaext.DiagnosticRunRequestDTO
			_ = json.Unmarshal(req.Body, &reqDTO)
			return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{
				ID: reqDTO.RunID, RunID: reqDTO.RunID, StepID: reqDTO.StepID,
				Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200,
			}), nil
		}
		return jsonResp(http.StatusNotFound, nil), nil
	})

	svc := New(Config{Authority: auth, Store: repo, QuotaWriter: realQuotaSvc, Now: clk.Now, Sleep: clk.Sleep})
	enableActivationSettings(t, svc)

	res, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
	if err != nil || len(res.Results) != 1 || res.Results[0].Status != codexcontract.ActivationStatusConfirmed {
		t.Fatalf("real quotasnapshot integration trigger failed: res=%#v err=%v", res, err)
	}

	// 从真实 quotasnapshot.Service 查回刚刚写入的 5h 与 7d 窗口！
	qRes, err := realQuotaSvc.Query(ctx, quotasnapshot.QueryRequest{
		NowMS: baseNow.UnixMilli(),
		Accounts: []quotasnapshot.QueryAccount{{
			RowKey:   target.TargetID,
			Provider: "codex",
			Account: quotasnapshot.AccountTarget{
				AuthFileSnapshot:      target.DisplayName,
				AuthProviderSnapshot:  "codex",
				AuthIndex:             target.AuthIndex,
				AuthAccountIDSnapshot: "ws-real",
				AccountSnapshot:       "real@example.com",
				Source:                target.DisplayName,
			},
		}},
	})
	if err != nil || len(qRes.Items) != 1 || len(qRes.Items[0].Windows) != 2 {
		t.Fatalf("real quotasnapshot.Query = (%#v, %v), want 2 persisted windows", qRes, err)
	}

	// 2. Trial Hold 启动写冻结期间：只读接口返回 trial_hold_uninitialized，后台调度器挂起零调用！
	uninitRepo := newTestExtCodexRepo(t, false)
	var cpaCalls atomic.Int32
	trialAuth := newDefaultFakeAuthority(func(_ context.Context, _ cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
		cpaCalls.Add(1)
		return jsonResp(http.StatusOK, nil), nil
	})
	trialSvc := New(Config{Authority: trialAuth, Store: uninitRepo, Now: clk.Now, Sleep: clk.Sleep})

	middleware.EngageProcessStartupWriteFreeze()
	defer middleware.ReleaseProcessStartupWriteFreeze()

	if status, _, err := trialSvc.GetSettings(ctx); err != nil || status != cpaext.TrialHoldUninitializedStatus {
		t.Fatalf("GetSettings under trial hold = (%q, %v), want trial_hold_uninitialized", status, err)
	}
	if status, items, err := trialSvc.ListAccountPolicies(ctx); err != nil || status != cpaext.TrialHoldUninitializedStatus || len(items) != 0 {
		t.Fatalf("ListAccountPolicies under trial hold = (%q, len=%d, %v)", status, len(items), err)
	}
	if status, logs, err := trialSvc.ListLogs(ctx, "", 20); err != nil || status != cpaext.TrialHoldUninitializedStatus || len(logs) != 0 {
		t.Fatalf("ListLogs under trial hold = (%q, len=%d, %v)", status, len(logs), err)
	}
	trialSvc.RunSchedulerTick(ctx)
	if cpaCalls.Load() != 0 {
		t.Fatalf("scheduler must stay suspended during startup write freeze; cpaCalls=%d", cpaCalls.Load())
	}
}

func TestPlanAllowlistSparkScopeAndSchedulerQuietHoursLifecycle(t *testing.T) {
	ctx := context.Background()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	target := cpaext.RoutingTargetDTO{
		TargetID:    "auth-team-1",
		TargetKind:  "auth",
		Provider:    "codex",
		DisplayName: "team@example.com",
		AuthIndex:   "idx-team",
		BindingRev:  "rev-team",
		Available:   true,
	}

	t.Run("PlanAllowlistExtensibleAndIgnoresSparkSubwindow", func(t *testing.T) {
		baseNow := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)
		var planMu sync.Mutex
		currentPlan := "free"
		var diagPosts atomic.Int32

		auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			switch req.Path {
			case cpaRoutingTargetsPath:
				return codexTargetsResp(target), nil
			case cpaQuotaReadPath:
				planMu.Lock()
				pt := currentPlan
				planMu.Unlock()
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status:   "ok",
					Complete: true,
					Metadata: map[string]any{"plan_type": pt},
					Metrics: []cpaext.QuotaMetricDTO{
						// Spark 子窗口 80% 必须被忽略，不干扰主 5h 0% 未激活识别。
						{Key: "spark.5h", Kind: "window", Period: "5h", ModelScope: "spark", UsedPercent: f64p(80), ResetAtMS: i64p(baseNow.Add(3 * time.Hour).UnixMilli())},
						{Key: "window.5h", Kind: "window", Period: "5h", ModelScope: "codex_main", UsedPercent: f64p(0)},
						{Key: "window.7d", Kind: "window", Period: "7d", ModelScope: "codex_main", UsedPercent: f64p(15)},
					},
				}), nil
			case cpaDiagnosticRunsPath:
				diagPosts.Add(1)
				var reqDTO cpaext.DiagnosticRunRequestDTO
				_ = json.Unmarshal(req.Body, &reqDTO)
				return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{
					ID: reqDTO.RunID, RunID: reqDTO.RunID, StepID: reqDTO.StepID,
					Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200,
				}), nil
			}
			return jsonResp(http.StatusNotFound, nil), nil
		})

		svc := New(Config{Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep})
		s := DefaultActivationSettings("srv-codex-1")
		s.Enabled = true
		s.AllowedPlanTypes = []string{"plus", "prolite", "team"}
		if _, err := svc.SaveSettings(ctx, s, "sess"); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}

		// free 不在白名单 -> 跳过
		resFree, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
		if err != nil || len(resFree.Results) != 1 || resFree.Results[0].SkipReason != "plan_type_not_allowed" || diagPosts.Load() != 0 {
			t.Fatalf("free plan should skip: res=%#v posts=%d err=%v", resFree, diagPosts.Load(), err)
		}

		// team 在扩展白名单内且忽略 spark 80% 子窗口 -> 正常放行激活
		planMu.Lock()
		currentPlan = "team"
		planMu.Unlock()
		resTeam, err := svc.TriggerManual(ctx, codexcontract.ActivationTriggerRequest{AccountIDs: []string{target.TargetID}}, "sess")
		if err != nil || len(resTeam.Results) != 1 || resTeam.Results[0].Status != codexcontract.ActivationStatusConfirmed || diagPosts.Load() != 1 {
			t.Fatalf("team plan should activate: res=%#v posts=%d err=%v", resTeam, diagPosts.Load(), err)
		}
	})

	t.Run("SchedulerResetFollowQuietHoursAndCleanStartStop", func(t *testing.T) {
		// 设定已确认重置时刻为 23:30 Asia/Shanghai，免打扰 23:00-06:00：
		// 02:00 后台 tick 必须顺延不触发；推进至 06:00 活跃起点后应精确触发 1 次。
		resetAt := time.Date(2026, 12, 24, 23, 30, 0, 0, shanghai)
		clk := newFakeClock(time.Date(2026, 12, 25, 2, 0, 0, 0, shanghai))
		repo := newTestExtCodexRepo(t, true)
		var diagPosts atomic.Int32

		auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			switch req.Path {
			case cpaRoutingTargetsPath:
				return codexTargetsResp(target), nil
			case cpaQuotaReadPath:
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status:   "ok",
					Complete: true,
					Metadata: map[string]any{"plan_type": "plus"},
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(0)},
						{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(20)},
					},
				}), nil
			case cpaDiagnosticRunsPath:
				diagPosts.Add(1)
				var reqDTO cpaext.DiagnosticRunRequestDTO
				_ = json.Unmarshal(req.Body, &reqDTO)
				return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{
					ID: reqDTO.RunID, RunID: reqDTO.RunID, StepID: reqDTO.StepID,
					Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200,
				}), nil
			}
			return jsonResp(http.StatusNotFound, nil), nil
		})

		svc := New(Config{Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep, TickInterval: time.Hour})
		s := DefaultActivationSettings("srv-codex-1")
		s.Enabled = true
		s.DefaultScheduleMode = codexcontract.ScheduleModeResetFollow
		s.DefaultScheduleConfig = codexcontract.ScheduleConfig{Timezone: "Asia/Shanghai", PostResetDelayS: 30}
		s.QuietHours = codexcontract.QuietHoursConfig{Enabled: true, Start: "23:00", End: "06:00", Timezone: "Asia/Shanghai"}
		if _, err := svc.SaveSettings(ctx, s, "sess"); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}
		if err := repo.UpdateAccountConfirmedAnchor(ctx, "srv-codex-1", target.TargetID, codexcontract.WindowStateActiveInProgress, resetAt.UnixMilli(), resetAt.Add(-time.Hour).UnixMilli()); err != nil {
			t.Fatalf("seed anchor: %v", err)
		}

		// 02:00 仍在静默期内：0 次发送。
		svc.RunSchedulerTick(ctx)
		if diagPosts.Load() != 0 {
			t.Fatalf("expected 0 dispatches inside quiet hours, got %d", diagPosts.Load())
		}

		// 推进至 06:00 活跃起点：触发 1 次。
		clk.Advance(4 * time.Hour)
		svc.RunSchedulerTick(ctx)
		if diagPosts.Load() != 1 {
			t.Fatalf("expected 1 dispatch at active window start 06:00, got %d", diagPosts.Load())
		}

		// 验证 Start / Stop 生命周期无竞态、可安全退出。
		svc.Start(ctx)
		svc.Stop()
	})
}

func TestCrashOrphanedDispatchingReconcileAndHTTPStatusErrors(t *testing.T) {
	ctx := context.Background()
	baseNow := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	target := cpaext.RoutingTargetDTO{
		TargetID:    "auth-crash-1",
		TargetKind:  "auth",
		Provider:    "codex",
		DisplayName: "crash@example.com",
		AuthIndex:   "idx-crash",
		BindingRev:  "rev-crash",
		Available:   true,
	}

	t.Run("CrashOrphanedDispatchingRowReconciledViaOriginalRunIDWithoutNewPost", func(t *testing.T) {
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)
		spy := &spyQuotaWriter{}
		var postCount, getCount atomic.Int32
		verifiedReset := baseNow.Add(5 * time.Hour).UnixMilli()

		// 模拟进程在 ClaimActivationDispatch 提交 status='dispatching' 后立即崩溃，遗留 2 分钟前的孤儿行。
		orphanTime := baseNow.Add(-2 * time.Minute).UnixMilli()
		claimRes, err := repo.ClaimActivationDispatch(ctx, codexcontract.ClaimActivationDispatchInput{
			Log: codexcontract.ActivationLog{
				LogID:         "act-orphan-1",
				ServerID:      "srv-codex-1",
				BillingDomain: "codex",
				AccountID:     target.TargetID,
				WorkspaceID:   "ws-crash",
				WindowScope:   "5h",
				CycleBucket:   "5h:999",
				DedupeKey:     "codex|auth-crash-1|ws-crash|5h|5h:999",
				RunID:         "actrun_orphan_orig",
				StepID:        "activate",
				TriggerSource: "scheduled",
				WindowState:   codexcontract.WindowStateUnactivatedReady,
				CreatedAtMS:   orphanTime,
				UpdatedAtMS:   orphanTime,
			},
			DailyBucket: "2026-12-24",
			DailyLimit:  2,
		})
		if err != nil || !claimRes.Claimed {
			t.Fatalf("seed orphaned dispatching row failed: res=%#v err=%v", claimRes, err)
		}

		auth := newDefaultFakeAuthority(func(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			switch {
			case req.Path == cpaRoutingTargetsPath:
				return codexTargetsResp(target), nil
			case req.Path == cpaQuotaReadPath:
				return jsonResp(http.StatusOK, cpaext.QuotaReadResponseDTO{
					Status:           "ok",
					Complete:         true,
					ObservedAtUnixMS: clk.Now().UnixMilli(),
					Metadata:         map[string]any{"plan_type": "plus", "workspace_id": "ws-crash"},
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(1), ResetAtMS: i64p(verifiedReset)},
						{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(20)},
					},
				}), nil
			case req.Path == cpaDiagnosticRunsPath && req.Method == http.MethodPost:
				postCount.Add(1)
				return jsonResp(http.StatusOK, nil), nil
			case req.Path == cpaDiagnosticRunsPath+"/actrun_orphan_orig" && req.Method == http.MethodGet:
				getCount.Add(1)
				return jsonResp(http.StatusOK, cpaext.DiagnosticRunResponseDTO{
					ID: "actrun_orphan_orig", RunID: "actrun_orphan_orig", StepID: "activate",
					Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200,
				}), nil
			}
			return jsonResp(http.StatusNotFound, nil), nil
		})

		svc := New(Config{Authority: auth, Store: repo, QuotaWriter: spy, Now: clk.Now, Sleep: clk.Sleep})
		enableActivationSettings(t, svc)

		// 后台 tick 必须自动通过原 run_id 对账崩溃孤儿 dispatching 行，且绝不新发 POST。
		svc.RunSchedulerTick(ctx)
		if postCount.Load() != 0 {
			t.Fatalf("reconciling orphaned dispatching row must NOT POST new run_id; postCount=%d", postCount.Load())
		}
		if getCount.Load() != 1 {
			t.Fatalf("expected 1 GET on original run_id, got %d", getCount.Load())
		}
		logs, _, err := repo.ListActivationLogs(ctx, "srv-codex-1", target.TargetID, 10)
		if err != nil || len(logs) != 1 || logs[0].Status != codexcontract.ActivationStatusConfirmed || logs[0].ConfirmedResetAtMS != verifiedReset {
			t.Fatalf("orphaned dispatching log not reconciled to confirmed: %#v err=%v", logs, err)
		}
		if len(spy.requests) != 1 {
			t.Fatalf("expected 1 quotasnapshot write after reconcile, got %d", len(spy.requests))
		}
	})

	t.Run("Cross5hBoundaryConcurrentClaimBlockedByUnresolvedDispatching", func(t *testing.T) {
		// 两个并发协程跨越 5h 墙钟边界（不同 cycle_bucket / dedupe_key）抢占同一账号：
		// 仅允许 1 个成功，另一个必须因未收敛 dispatching 行而回滚返回 DuplicateCycle=true。
		repo := newTestExtCodexRepo(t, true)
		const n = 8
		var claimed, dup atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				bucket := fmt.Sprintf("5h:%d", 500+(idx%2)) // 故意跨越相邻两个 5h 墙钟桶
				res, err := repo.ClaimActivationDispatch(ctx, codexcontract.ClaimActivationDispatchInput{
					Log: codexcontract.ActivationLog{
						LogID:         fmt.Sprintf("act-xb-%d", idx),
						ServerID:      "srv-codex-1",
						BillingDomain: "codex",
						AccountID:     target.TargetID,
						WorkspaceID:   "ws-xb",
						WindowScope:   "5h",
						CycleBucket:   bucket,
						DedupeKey:     fmt.Sprintf("codex|%s|ws-xb|5h|%s", target.TargetID, bucket),
						RunID:         fmt.Sprintf("run-xb-%d", idx),
						StepID:        "activate",
						CreatedAtMS:   baseNow.UnixMilli() + int64(idx),
					},
					DailyBucket: "2026-12-24",
					DailyLimit:  5,
				})
				if err != nil {
					t.Errorf("ClaimActivationDispatch error: %v", err)
					return
				}
				if res.Claimed {
					claimed.Add(1)
				} else if res.DuplicateCycle && res.ExistingLog != nil {
					dup.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if claimed.Load() != 1 || dup.Load() != n-1 {
			t.Fatalf("cross-boundary concurrent claim: claimed=%d dup=%d, want 1/%d", claimed.Load(), dup.Load(), n-1)
		}
	})

	t.Run("TrialHoldAndReadOnlyAuthorityErrorsExposeHTTPStatus", func(t *testing.T) {
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)
		var coded interface{ HTTPStatus() int }

		// 1. 启动写冻结 -> 503 + 包含 trial_hold/write_frozen
		auth := newDefaultFakeAuthority(func(_ context.Context, _ cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
			return jsonResp(http.StatusOK, nil), nil
		})
		svc := New(Config{Authority: auth, Store: repo, Now: clk.Now, Sleep: clk.Sleep})

		middleware.EngageProcessStartupWriteFreeze()
		_, err := svc.SaveSettings(ctx, DefaultActivationSettings("srv-codex-1"), "sess")
		middleware.ReleaseProcessStartupWriteFreeze()
		if err == nil || !errors.As(err, &coded) || coded.HTTPStatus() != http.StatusServiceUnavailable {
			t.Fatalf("write freeze SaveSettings err = %v, want HTTPStatus 503", err)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "trial_hold") {
			t.Fatalf("write freeze error should contain trial_hold, got %q", err.Error())
		}

		// 2. 只读原因映射：server_id_mismatch -> 409, trial_hold_uninitialized -> 503, 常规只读 -> 403
		for _, tc := range []struct {
			reason     string
			wantStatus int
		}{
			{reason: cpaext.TrialHoldUninitializedStatus, wantStatus: http.StatusServiceUnavailable},
			{reason: cpaext.ReasonTrialHoldActive, wantStatus: http.StatusServiceUnavailable},
			{reason: cpaext.ReasonServerIDMismatch, wantStatus: http.StatusConflict},
			{reason: cpaext.ReasonIdentityNotPersisted, wantStatus: http.StatusConflict},
			{reason: cpaext.ReasonInstallationIncomplete, wantStatus: http.StatusPreconditionRequired},
			{reason: cpaext.ReasonExtensionsUnsupported, wantStatus: http.StatusNotImplemented},
			{reason: "custom_readonly_policy", wantStatus: http.StatusForbidden},
		} {
			auth.mu.Lock()
			auth.snapshot.Writable = false
			auth.snapshot.ReadOnlyReason = tc.reason
			auth.mu.Unlock()
			_, roErr := svc.SaveSettings(ctx, DefaultActivationSettings("srv-codex-1"), "sess")
			if roErr == nil || !errors.As(roErr, &coded) || coded.HTTPStatus() != tc.wantStatus {
				t.Fatalf("reason=%q err=%v, want HTTPStatus %d", tc.reason, roErr, tc.wantStatus)
			}
		}
	})

	t.Run("WriteVerifiedQuotaSnapshotTreatsCPACompletedStatusAsComplete", func(t *testing.T) {
		clk := newFakeClock(baseNow)
		repo := newTestExtCodexRepo(t, true)
		spy := &spyQuotaWriter{}
		svc := New(Config{
			Authority: newDefaultFakeAuthority(func(_ context.Context, _ cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
				return jsonResp(http.StatusOK, nil), nil
			}),
			Store:       repo,
			QuotaWriter: spy,
			Now:         clk.Now,
			Sleep:       clk.Sleep,
		})
		reset5h := baseNow.Add(5 * time.Hour).UnixMilli()
		reset7d := baseNow.Add(7 * 24 * time.Hour).UnixMilli()
		resp := cpaext.QuotaReadResponseDTO{
			Status:           "completed",
			InnerHTTPStatus:  200,
			Complete:         true,
			ObservedAtUnixMS: baseNow.UnixMilli(),
			Metadata:         map[string]any{"plan_type": "plus"},
			Metrics: []cpaext.QuotaMetricDTO{
				{Key: "window.5h", Kind: "window", Period: "5h", UsedPercent: f64p(1), ResetAtMS: i64p(reset5h)},
				{Key: "window.7d", Kind: "window", Period: "7d", UsedPercent: f64p(12), ResetAtMS: i64p(reset7d)},
			},
		}
		parsed := parseCodexQuotaRead(resp, codexcontract.AccountPolicy{AccountID: target.TargetID})
		if err := svc.writeVerifiedQuotaSnapshot(ctx, "run-completed-1", target, codexcontract.AccountPolicy{AccountID: target.TargetID}, "ws-1", "plus", "crash@example.com", resp, parsed); err != nil {
			t.Fatalf("writeVerifiedQuotaSnapshot failed: %v", err)
		}
		if len(spy.requests) != 1 || len(spy.requests[0].Entries) != 1 {
			t.Fatalf("expected 1 quota write entry, got %+v", spy.requests)
		}
		gotMode := spy.requests[0].Entries[0].Observation.InventoryMode
		if gotMode != "complete" {
			t.Fatalf("InventoryMode = %q, want complete when CPA quota-read returns status=completed & Complete=true", gotMode)
		}
	})
}
