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
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpa"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

// TestStage2_V18_AllFourPostReadFailureScenariosZeroMutation verifies all 4 V18
// post-read failure modes:
//
//	(a) post-read snapshot timeout/error (afterErr != nil)
//	(b) post-read snapshot flips to read-only (!afterAuth.Writable)
//	(c) required CPA capability disappears after quota read
//	(d) live routing catalog binding_rev lookup fails or drifts after quota read
//
// Across BOTH lease creation (exhausted sample #2) AND auto-recovery (healthy sample),
// every failure must produce: 0 window progression, 0 outbox enqueue, 0 PUT, 0 DELETE,
// and return a read snapshot annotated with clear read-only / unverified reason.
func TestStage2_V18_AllFourPostReadFailureScenariosZeroMutation(t *testing.T) {
	scenarios := []string{
		"a_snapshot_error",
		"b_snapshot_read_only",
		"c_capability_disappeared",
		"d_catalog_lookup_error",
		"d_catalog_binding_drift",
	}

	for _, sc := range scenarios {
		t.Run(sc+"_blocks_exhaustion_put_and_window_progression", func(t *testing.T) {
			clk := newFakeClock()
			repo := openMigratedRepo(t)
			vault, err := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
			if err != nil {
				t.Fatalf("NewSecretVault: %v", err)
			}

			var (
				mu              sync.Mutex
				armed           bool
				triggered       bool
				balance         = "0.00"
				caps            = []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1, cpaext.CapGroupRoutingV1}
				catalogRev      = "rev-v1"
				catalogFail     = false
				identityPersist = true
				putCalls        atomic.Int32
				delCalls        atomic.Int32
				claimCalls      atomic.Int32
			)

			cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(cpaext.HeaderServerID, "srv-v18")
				switch {
				case r.URL.Path == cpaext.CapabilitiesPath:
					mu.Lock()
					curCaps := append([]string(nil), caps...)
					pers := identityPersist
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
						ServerID:          "srv-v18",
						IdentityPersisted: pers,
						BootID:            "boot-v18",
						ContractVersion:   "v1",
						Capabilities:      curCaps,
					})
				case r.URL.Path == cpaRoutingTargetsPath:
					mu.Lock()
					fail := catalogFail
					rev := catalogRev
					mu.Unlock()
					if fail {
						http.Error(w, "catalog unavailable", http.StatusServiceUnavailable)
						return
					}
					_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
						ServerID: "srv-v18", BootID: "boot-v18", AppliedRev: 1,
						Targets: []cpaext.RoutingTargetDTO{
							{TargetKind: "provider", TargetID: "p-v18", BindingRev: rev, Available: true},
						},
					})
				case r.URL.Path == cpaWriterClaimPath:
					claimCalls.Add(1)
					_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
						ServerID: "srv-v18", BootID: "boot-v18", WriterID: "w", WriterEpoch: 5,
						TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
					})
				case r.URL.Path == cpaQuotaReadPath:
					mu.Lock()
					rem := balance
					if armed {
						triggered = true
						switch sc {
						case "b_snapshot_read_only":
							identityPersist = false
						case "c_capability_disappeared":
							caps = []string{cpaext.CapQuotaReadV1} // runtime_lease_v1 消失
						case "d_catalog_lookup_error":
							catalogFail = true
						case "d_catalog_binding_drift":
							catalogRev = "rev-v2"
						}
					}
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
						JobID: "j", Status: "ok", ServerID: "srv-v18", BootID: "boot-v18",
						Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-v18", BindingRev: "rev-v1",
						ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
						Metrics: []cpaext.QuotaMetricDTO{
							{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem, Status: MetricStatusNormal},
						},
					})
				case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"):
					if r.Method == http.MethodPut {
						putCalls.Add(1)
					} else if r.Method == http.MethodDelete {
						delCalls.Add(1)
					}
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			defer cpaSrv.Close()

			baseAuth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
			var testAuth cpaext.GatewayExtensionAuthority = baseAuth
			var snapFailAuth *baselinePostReadSnapshotFailureAuthority
			if sc == "a_snapshot_error" {
				snapFailAuth = &baselinePostReadSnapshotFailureAuthority{GatewayExtensionAuthority: baseAuth}
				testAuth = snapFailAuth
			}

			svc := NewService(testAuth, repo, vault, ServiceOptions{
				HTTPClient: cpaSrv.Client(),
				WriterID:   "w",
				NowFunc:    clk.Now,
			})
			ctx := context.Background()

			if _, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
				TargetKind: "provider", TargetID: "p-v18", Source: SourceDeepSeek,
				Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
				Threshold: &ThresholdConfig{MinRemaining: "0", RecoveryRemaining: "5.00", ConsecutiveSamples: 2},
			}, "tab"); err != nil {
				t.Fatalf("SaveConfig: %v", err)
			}

			// 第 1 次有效耗尽样本：窗口计数推进到 1，尚无 PUT。
			clk.Advance(10 * time.Second)
			if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-v18", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
				t.Fatalf("sample 1: %v", err)
			}
			// Check Wave 3 evidence head (sole source of truth for streak/evidence).
			headsBefore, err := repo.ListEvidenceHeads(ctx, "srv-v18", "boot-v18", "")
			if err != nil || len(headsBefore) == 0 || headsBefore[0].Streak != 1 {
				t.Fatalf("expected evidence head streak=1 before failure injection, got (%+v, %v)", headsBefore, err)
			}

			// 第 2 次有效耗尽样本期间注入采集后复核故障。
			clk.Advance(10 * time.Second)
			if snapFailAuth != nil {
				snapFailAuth.mu.Lock()
				snapFailAuth.armed = true
				snapFailAuth.mu.Unlock()
			} else {
				mu.Lock()
				armed = true
				mu.Unlock()
			}

			snap2, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-v18", Source: SourceDeepSeek, BypassThrottle: true})
			if err != nil {
				t.Fatalf("sample 2 should return annotated snapshot instead of crashing, got err=%v", err)
			}
			if snapFailAuth != nil {
				snapFailAuth.mu.Lock()
				failed := snapFailAuth.failed
				snapFailAuth.mu.Unlock()
				if !failed {
					t.Fatal("fixture did not trigger post-read snapshot failure")
				}
			} else {
				mu.Lock()
				trig := triggered
				mu.Unlock()
				if !trig {
					t.Fatal("fixture did not trigger post-read failure condition")
				}
			}

			// 断言 1：0 PUT、0 DELETE、0 writer/claim、0 Outbox 入队。
			if putCalls.Load() != 0 || delCalls.Load() != 0 || claimCalls.Load() != 0 {
				t.Fatalf("post-read failure leaked remote writes: puts=%d dels=%d claims=%d", putCalls.Load(), delCalls.Load(), claimCalls.Load())
			}
			pending, _ := repo.ListPendingOutbox(ctx, "srv-v18", clk.Now().Add(time.Hour).UnixMilli(), 64)
			if len(pending) != 0 {
				t.Fatalf("post-read failure must enqueue 0 outbox items, got %d", len(pending))
			}

			// Assertion 2: 0 evidence head streak progression (never advances to 2).
			headsAfter, _ := repo.ListEvidenceHeads(ctx, "srv-v18", "boot-v18", "")
			if len(headsAfter) > 0 && headsAfter[0].Streak > 1 {
				t.Fatalf("post-read failure must NOT advance evidence head streak beyond 1, got %+v", headsAfter)
			}
			if sc != "d_catalog_binding_drift" && (len(headsAfter) == 0 || headsAfter[0].Streak != 1) {
				t.Fatalf("expected untouched evidence head streak=1 on %s, got %+v", sc, headsAfter)
			}

			// 断言 3：返回快照带有清晰的只读/未核实原因标注。
			if strings.HasPrefix(sc, "d_") {
				if snap2.Status != SnapshotStatusBindingUnverified || snap2.ErrorCode == "" {
					t.Fatalf("expected binding_unverified snapshot on %s, got %+v", sc, snap2)
				}
			} else {
				if !strings.HasPrefix(snap2.Note, "read_only:") {
					t.Fatalf("expected read_only annotated note on %s, got snap=%+v", sc, snap2)
				}
			}
		})
	}

	// 验证采集后复核失败同样阻断自动恢复 DELETE！
	t.Run("post_read_failure_blocks_auto_recovery_delete", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

		var (
			mu          sync.Mutex
			balance     = "0.00"
			putCalls    atomic.Int32
			deleteCalls atomic.Int32
		)
		cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-rec")
			switch {
			case r.URL.Path == cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-rec", IdentityPersisted: true, BootID: "boot-rec", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
				})
			case r.URL.Path == cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-rec", BootID: "boot-rec", WriterID: "w", WriterEpoch: 2,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			case r.URL.Path == cpaQuotaReadPath:
				mu.Lock()
				rem := balance
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					JobID: "j", Status: "ok", ServerID: "srv-rec", BootID: "boot-rec",
					Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-rec", BindingRev: "rev-1",
					ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
					Metrics: []cpaext.QuotaMetricDTO{
						{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem, Status: MetricStatusNormal},
					},
				})
			case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"):
				if r.Method == http.MethodPut {
					putCalls.Add(1)
					_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{Active: true, TTLSeconds: 120, ExpiresAtUnixMS: clk.Now().UnixMilli() + 120_000})
					return
				}
				if r.Method == http.MethodDelete {
					deleteCalls.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer cpaSrv.Close()

		baseAuth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		testAuth := &baselinePostReadSnapshotFailureAuthority{GatewayExtensionAuthority: baseAuth}
		svc := NewService(testAuth, repo, vault, ServiceOptions{HTTPClient: cpaSrv.Client(), WriterID: "w", NowFunc: clk.Now})
		ctx := context.Background()

		_, _, _ = svc.SaveConfig(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-rec", Source: SourceDeepSeek,
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
			Threshold: &ThresholdConfig{MinRemaining: "0", RecoveryRemaining: "5.00", ConsecutiveSamples: 1},
		}, "tab")

		// 先建立活跃冷却租约。
		clk.Advance(10 * time.Second)
		if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-rec", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
			t.Fatalf("exhausted refresh: %v", err)
		}
		if putCalls.Load() != 1 {
			t.Fatalf("expected 1 initial PUT, got %d", putCalls.Load())
		}

		// 余额恢复至 20.00，但采集后复核 Snapshot 报错 -> 绝不可触发自动恢复 DELETE！
		clk.Advance(10 * time.Second)
		mu.Lock()
		balance = "20.00"
		mu.Unlock()
		testAuth.mu.Lock()
		testAuth.armed = true
		testAuth.mu.Unlock()

		snap, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-rec", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})
		if err != nil {
			t.Fatalf("recovery refresh unexpected error: %v", err)
		}
		if deleteCalls.Load() != 0 {
			t.Fatalf("post-read failure must emit 0 auto-recovery DELETEs, got %d", deleteCalls.Load())
		}
		if !strings.HasPrefix(snap.Note, "read_only:") {
			t.Fatalf("expected read_only note, got %+v", snap)
		}
	})
}

// TestStage2_V19_OutboxConnectionSwitchZeroWritesToNewInstance verifies V19 across:
// 1. Managed connection switch between enqueue and FlushOutbox (0 requests to new instance)
// 2. External connection switch inside ExternalSavedCredentialGate (0 requests to new instance)
// 3. ExternalEpochInLockFn error inside gate fails closed without stale fallback
// 4. Initial epoch 0 -> 1 transition strictly rejected
// 5. A -> B -> A (epoch 1 -> 2 -> 3) permanently rejects old epoch 1 operation
func TestStage2_V19_OutboxConnectionSwitchZeroWritesToNewInstance(t *testing.T) {
	ctx := context.Background()

	t.Run("managed_0_to_1_and_A_B_A_zero_requests_to_new_instance", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		var (
			mu       sync.Mutex
			curURL   string
			curEpoch uint64
			putsA    atomic.Int32
			hitsB    atomic.Int32
		)
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-A")
			switch r.URL.Path {
			case cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-A", IdentityPersisted: true, BootID: "boot-A", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
				})
			case cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-A", BootID: "boot-A", WriterID: "w", WriterEpoch: 1,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			default:
				if r.Method == http.MethodPut {
					putsA.Add(1)
					_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{Active: true, TTLSeconds: 120})
					return
				}
				http.NotFound(w, r)
			}
		}))
		defer srvA.Close()

		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitsB.Add(1)
			w.Header().Set(cpaext.HeaderServerID, "srv-B")
			w.WriteHeader(http.StatusOK)
		}))
		defer srvB.Close()

		curURL = srvA.URL
		curEpoch = 0 // 初始 epoch = 0！
		auth := cpaext.NewAuthority(cpaext.AuthorityConfig{
			WritePolicy:              cpaext.AllGuardedWritePolicy(),
			RequireConfirmedSnapshot: true,
			HTTPClient:               srvA.Client(),
			ResolvePosture: func(context.Context) (cpaext.PostureState, error) {
				mu.Lock()
				u, ep := curURL, curEpoch
				mu.Unlock()
				return cpaext.PostureState{
					Mode:                 cpaext.ModeManaged,
					InstallationID:       "inst-1",
					ConnectionID:         "conn-1",
					ConnectionEpoch:      ep,
					ProductComplete:      true,
					ManagedBaseURL:       u,
					ManagedManagementKey: "secret",
				}, nil
			},
		})
		worker := NewLeaseOutboxWorker(auth, repo, "w")
		worker.nowFunc = clk.Now

		snap0, err := auth.Snapshot(ctx)
		if err != nil || snap0.ConnectionEpoch != 0 {
			t.Fatalf("Snapshot(epoch=0) = (%+v, %v)", snap0, err)
		}
		_, box0, err := worker.EnqueuePut(ctx, snap0, LeasePutInput{
			InstallationID: "inst-1", ConnectionID: "conn-1", ServerID: "srv-A", BootID: "boot-A",
			ConnectionEpoch: 0, TargetKind: "provider", TargetID: "p-1", BindingRev: "rev-1",
			Source: SourceDeepSeek, Reason: "exhausted", ConstraintID: "balance.CNY",
			Action: AutoActionCooldown, PollIntervalSec: 60, RequireAlternative: true,
		})
		if err != nil {
			t.Fatalf("EnqueuePut(epoch=0): %v", err)
		}

		// 在 FlushOutbox 发送前从 0 -> 1 切换至 srv-B：0 条请求到达 srv-B！
		mu.Lock()
		curURL = srvB.URL
		curEpoch = 1
		mu.Unlock()
		acked, err := worker.FlushOutbox(ctx, "srv-A", "boot-A")
		if err != nil || acked != 0 {
			t.Fatalf("FlushOutbox after 0->1 switch = (%d, %v), want (0, nil)", acked, err)
		}
		if hitsB.Load() != 0 {
			t.Fatalf("new managed instance B received %d requests, want 0", hitsB.Load())
		}
		rec0, _ := repo.GetOutboxRecord(ctx, box0.ServerID, box0.BootID, box0.SlotID, box0.WriterEpoch, box0.Revision)
		if rec0.Status != extquota.OutboxStatusCancelled {
			t.Fatalf("stale epoch-0 PUT must be cancelled, got %+v", rec0)
		}

		// 切到 epoch=1 的 srv-A，入队一条新 PUT，再经历 A(1) -> B(2) -> A(3)，旧 epoch=1 PUT 永久被拒！
		mu.Lock()
		curURL = srvA.URL
		curEpoch = 1
		mu.Unlock()
		snap1, err := auth.Snapshot(ctx)
		if err != nil || snap1.ConnectionEpoch != 1 {
			t.Fatalf("Snapshot(epoch=1) = (%+v, %v)", snap1, err)
		}
		_, box1, err := worker.EnqueuePut(ctx, snap1, LeasePutInput{
			InstallationID: "inst-1", ConnectionID: "conn-1", ServerID: "srv-A", BootID: "boot-A",
			ConnectionEpoch: 1, TargetKind: "provider", TargetID: "p-2", BindingRev: "rev-1",
			Source: SourceDeepSeek, Reason: "exhausted", ConstraintID: "balance.CNY",
			Action: AutoActionCooldown, PollIntervalSec: 60, RequireAlternative: true,
		})
		if err != nil {
			t.Fatalf("EnqueuePut(epoch=1): %v", err)
		}
		// A(1) -> B(2) -> A(3)
		mu.Lock()
		curURL = srvB.URL
		curEpoch = 2
		mu.Unlock()
		mu.Lock()
		curURL = srvA.URL
		curEpoch = 3
		mu.Unlock()
		acked, err = worker.FlushOutbox(ctx, "srv-A", "boot-A")
		if err != nil || acked != 0 || putsA.Load() != 0 || hitsB.Load() != 0 {
			t.Fatalf("A->B->A flush leaked writes: acked=%d err=%v putsA=%d hitsB=%d", acked, err, putsA.Load(), hitsB.Load())
		}
		rec1, _ := repo.GetOutboxRecord(ctx, box1.ServerID, box1.BootID, box1.SlotID, box1.WriterEpoch, box1.Revision)
		if rec1.Status != extquota.OutboxStatusCancelled {
			t.Fatalf("A->B->A stale epoch-1 PUT must be cancelled, got %+v", rec1)
		}
	})

	t.Run("external_switch_and_epoch_reader_error_zero_writes", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		var (
			mu       sync.Mutex
			curURL   string
			curEpoch uint64 = 1
			epochErr error
			putsA    atomic.Int32
			hitsB    atomic.Int32
		)
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-ext-A")
			switch r.URL.Path {
			case cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-ext-A", IdentityPersisted: true, BootID: "boot-ext-A", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
				})
			case cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-ext-A", BootID: "boot-ext-A", WriterID: "w", WriterEpoch: 1,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			default:
				if r.Method == http.MethodPut {
					putsA.Add(1)
					_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{Active: true, TTLSeconds: 120})
					return
				}
				http.NotFound(w, r)
			}
		}))
		defer srvA.Close()

		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitsB.Add(1)
			w.Header().Set(cpaext.HeaderServerID, "srv-ext-B")
			w.WriteHeader(http.StatusOK)
		}))
		defer srvB.Close()

		curURL = srvA.URL
		var gateMu sync.Mutex
		gate := func(callCtx context.Context, fn func(context.Context, cpa.ExternalSavedCredentialTarget) error) error {
			gateMu.Lock()
			defer gateMu.Unlock()
			mu.Lock()
			u := curURL
			mu.Unlock()
			return fn(callCtx, cpa.ExternalSavedCredentialTarget{BaseURL: u, ManagementKey: "ext-k"})
		}

		auth := cpaext.NewAuthority(cpaext.AuthorityConfig{
			WritePolicy:              cpaext.AllGuardedWritePolicy(),
			RequireConfirmedSnapshot: true,
			HTTPClient:               srvA.Client(),
			ResolvePosture: func(context.Context) (cpaext.PostureState, error) {
				return cpaext.PostureState{
					Mode:            cpaext.ModeExternal,
					InstallationID:  "inst-ext",
					ConnectionID:    "conn-ext",
					ConnectionEpoch: 1,
					ProductComplete: true,
					ExternalGate:    gate,
					ExternalEpochInLockFn: func(context.Context) (uint64, error) {
						mu.Lock()
						defer mu.Unlock()
						if epochErr != nil {
							return 0, epochErr
						}
						return curEpoch, nil
					},
				}, nil
			},
		})
		worker := NewLeaseOutboxWorker(auth, repo, "w")
		worker.nowFunc = clk.Now

		snap1, err := auth.Snapshot(ctx)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if _, _, err := worker.EnqueuePut(ctx, snap1, LeasePutInput{
			InstallationID: "inst-ext", ConnectionID: "conn-ext", ServerID: "srv-ext-A", BootID: "boot-ext-A",
			ConnectionEpoch: 1, TargetKind: "provider", TargetID: "p-ext", BindingRev: "rev-1",
			Source: SourceDeepSeek, Reason: "exhausted", ConstraintID: "balance.CNY",
			Action: AutoActionCooldown, PollIntervalSec: 60, RequireAlternative: true,
		}); err != nil {
			t.Fatalf("EnqueuePut: %v", err)
		}

		// 1. 锁内读代次失败 -> 不回退旧代次，0 HTTP。
		mu.Lock()
		epochErr = errors.New("external store unavailable")
		mu.Unlock()
		acked, err := worker.FlushOutbox(ctx, "srv-ext-A", "boot-ext-A")
		if err != nil || acked != 0 || putsA.Load() != 0 {
			t.Fatalf("epoch read error must emit 0 PUTs, got acked=%d err=%v putsA=%d", acked, err, putsA.Load())
		}

		// 2. 切至外部实例 B (epoch=2) 并清除读取错误 -> 锁内拒绝，向 B 发 0 请求！
		clk.Advance(10 * time.Second) // 越过重试退避窗
		mu.Lock()
		epochErr = nil
		curURL = srvB.URL
		curEpoch = 2
		mu.Unlock()
		acked, err = worker.FlushOutbox(ctx, "srv-ext-A", "boot-ext-A")
		if err != nil || acked != 0 || hitsB.Load() != 0 || putsA.Load() != 0 {
			t.Fatalf("external switch 1->2 leaked writes: acked=%d err=%v hitsB=%d putsA=%d", acked, err, hitsB.Load(), putsA.Load())
		}
	})
}

// TestStage2_ObserveZeroWriteAndSelectiveGuardedActions verifies:
//   - Default (observe) mode produces ZERO remote extension writes across refresh,
//     poll, outbox flush/retry, restart recovery, renew, and fence paths.
//   - Guarded mode with selective CPAMP_EXT_ENABLED_ACTIONS allows ONLY enabled
//     actions and blocks disabled ones.
func TestStage2_ObserveZeroWriteAndSelectiveGuardedActions(t *testing.T) {
	ctx := context.Background()

	t.Run("observe_mode_guarantees_zero_remote_writes_across_all_paths", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

		var remoteWrites atomic.Int32
		cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-obs")
			switch r.URL.Path {
			case cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-obs", IdentityPersisted: true, BootID: "boot-obs", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1, cpaext.CapGroupRoutingV1},
				})
			case cpaRoutingTargetsPath:
				_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
					ServerID: "srv-obs", BootID: "boot-obs", AppliedRev: 1,
					Targets: []cpaext.RoutingTargetDTO{{TargetKind: "provider", TargetID: "p-obs", BindingRev: "rev-1", Available: true}},
				})
			case cpaQuotaReadPath:
				rem := "0.00"
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					JobID: "j", Status: "ok", ServerID: "srv-obs", BootID: "boot-obs",
					Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-obs", BindingRev: "rev-1",
					ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
					Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem, Status: MetricStatusNormal}},
				})
			case cpaWriterClaimPath, cpaWriterFencePath:
				remoteWrites.Add(1)
				w.WriteHeader(http.StatusOK)
			default:
				if strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/") && (r.Method == http.MethodPut || r.Method == http.MethodDelete) {
					remoteWrites.Add(1)
					w.WriteHeader(http.StatusOK)
					return
				}
				http.NotFound(w, r)
			}
		}))
		defer cpaSrv.Close()

		// 默认 NewStaticManagedAuthority 即为失败关闭 observe 模式！
		auth := cpaext.NewStaticManagedAuthority("inst-obs", "conn-obs", cpaSrv.URL, "secret", 1, cpaSrv.Client())
		svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: cpaSrv.Client(), WriterID: "w", NowFunc: clk.Now})

		// 1. 连续 3 次手动/轮询耗尽刷新：0 写请求。
		if _, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-obs", Source: SourceDeepSeek,
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
			Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 1},
		}, "tab"); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		for i := 0; i < 3; i++ {
			clk.Advance(65 * time.Second)
			snap, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-obs", Source: SourceDeepSeek, BypassThrottle: true})
			if err != nil {
				t.Fatalf("RefreshTarget(%d): %v", i, err)
			}
			if !strings.Contains(snap.Note, cpaext.ReasonWriteModeObserve) {
				t.Fatalf("expected observe read_only note, got %+v", snap)
			}
		}
		clk.Advance(65 * time.Second)
		svc.runPollCycle(ctx)

		// 2. 模拟重启前 SQLite 遗留的待发 PUT 与 DELETE：observe 模式下 FlushOutbox 与 RenewDueLeases 必须发 0 条写请求！
		futureDeadline := clk.Now().Add(5 * time.Minute).UnixMilli()
		_ = repo.UpsertControlEpoch(ctx, extquota.ControlEpoch{
			InstallationID: "inst-obs", ConnectionID: "conn-obs", ServerID: "srv-obs", BootID: "boot-obs",
			ConnectionEpoch: 1, WriterEpoch: 1, ReconcileStatus: extquota.ReconcileStatusActive, UpdatedAtMS: clk.Now().UnixMilli(),
		})
		_, _, _ = repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-obs", SlotID: "slot-legacy-put", BootID: "boot-obs", TargetKind: "provider", TargetID: "p-obs",
			BindingRev: "rev-1", Source: SourceDeepSeek, Reason: "exhausted", ConstraintID: "balance.CNY",
			Action: AutoActionCooldown, DesiredState: extquota.LeaseStateActive, WriterEpoch: 1,
			PolicyDeadlineMS: futureDeadline, LeaseExpiresAtMS: futureDeadline,
		}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
			b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{
				TargetKind: "provider", TargetID: "p-obs", BindingRev: "rev-1", Source: SourceDeepSeek,
				Revision: rev, TTLSeconds: 300, PolicyDeadlineUnixMS: futureDeadline,
			})
			return string(b), nil
		}, clk.Now().UnixMilli())
		_, _, _ = repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-obs", SlotID: "slot-legacy-del", BootID: "boot-obs", TargetKind: "provider", TargetID: "p-obs",
			BindingRev: "rev-1", Source: SourceDeepSeek, Reason: "exhausted", ConstraintID: "balance.CNY",
			Action: AutoActionCooldown, DesiredState: extquota.LeaseStateRevoked, WriterEpoch: 1,
		}, extquota.OutboxOpDelete, func(rev uint64) (string, error) { return `{"revision":1}`, nil }, clk.Now().UnixMilli())

		if acked, err := svc.Outbox().FlushOutbox(ctx, "srv-obs", "boot-obs"); err != nil || acked != 0 {
			t.Fatalf("observe FlushOutbox = (%d, %v), want (0, nil)", acked, err)
		}
		snapObs, _ := auth.Snapshot(ctx)
		clk.Advance(3 * time.Minute)
		if renewed, err := svc.Outbox().RenewDueLeases(ctx, snapObs, func(context.Context, extquota.LeaseSlotRecord) (bool, int, *int64, error) {
			return true, 60, nil, nil
		}); err != nil || renewed != 0 {
			t.Fatalf("observe RenewDueLeases = (%d, %v), want (0, nil)", renewed, err)
		}

		// 3. 停用/封存在 observe 模式下仅本地封存并记 pending_reconcile，零远端写请求！
		fenceRes, err := svc.FenceLeases(ctx, FenceRequest{RevokeAll: true, Reason: "operator_stop"}, "tab")
		if err != nil {
			t.Fatalf("observe FenceLeases: %v", err)
		}
		if !fenceRes.PendingReconcile {
			t.Fatalf("observe FenceLeases must mark pending_reconcile instead of claiming remote disabled: %+v", fenceRes)
		}

		if remoteWrites.Load() != 0 {
			t.Fatalf("observe mode leaked %d remote extension write requests, want 0", remoteWrites.Load())
		}
	})

	t.Run("guarded_selective_actions_quota_auto_without_auto_recover", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

		var (
			mu          sync.Mutex
			balance     = "0.00"
			putCalls    atomic.Int32
			deleteCalls atomic.Int32
			fenceCalls  atomic.Int32
		)
		cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-sel")
			switch {
			case r.URL.Path == cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-sel", IdentityPersisted: true, BootID: "boot-sel", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
				})
			case r.URL.Path == cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-sel", BootID: "boot-sel", WriterID: "w", WriterEpoch: 3,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			case r.URL.Path == cpaWriterFencePath:
				fenceCalls.Add(1)
				_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
					ServerID: "srv-sel", BootID: "boot-sel", FencedEpoch: 4, FencedAtUnixMS: clk.Now().UnixMilli(),
				})
			case r.URL.Path == cpaQuotaReadPath:
				mu.Lock()
				rem := balance
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					JobID: "j", Status: "ok", ServerID: "srv-sel", BootID: "boot-sel",
					Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-sel", BindingRev: "rev-1",
					ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
					Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem, Status: MetricStatusNormal}},
				})
			case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"):
				if r.Method == http.MethodPut {
					putCalls.Add(1)
					_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{Active: true, TTLSeconds: 120, ExpiresAtUnixMS: clk.Now().UnixMilli() + 120_000})
					return
				}
				if r.Method == http.MethodDelete {
					deleteCalls.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer cpaSrv.Close()

		// 仅启用 quota_auto（未启用 auto_recover）。
		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).
			WithWritePolicy(cpaext.GuardedWritePolicy(cpaext.ActionQuotaAuto))
		svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: cpaSrv.Client(), WriterID: "w", NowFunc: clk.Now})

		_, _, _ = svc.SaveConfig(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-sel", Source: SourceDeepSeek,
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
			Threshold: &ThresholdConfig{MinRemaining: "0", RecoveryRemaining: "5.00", ConsecutiveSamples: 1},
		}, "tab")

		// 耗尽 -> quota_auto 已启用，放行 PUT。
		clk.Advance(10 * time.Second)
		if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-sel", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
			t.Fatalf("exhausted refresh: %v", err)
		}
		if putCalls.Load() != 1 {
			t.Fatalf("quota_auto enabled: expected 1 PUT, got %d", putCalls.Load())
		}

		// 恢复 -> auto_recover 未启用，必须阻断 DELETE！
		clk.Advance(10 * time.Second)
		mu.Lock()
		balance = "20.00"
		mu.Unlock()
		if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-sel", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
			t.Fatalf("recovery refresh: %v", err)
		}
		if deleteCalls.Load() != 0 {
			t.Fatalf("auto_recover disabled: expected 0 DELETEs, got %d", deleteCalls.Load())
		}

		// 受控停用（controlled_disable）在 guarded 模式下独立放行。
		fenceRes, err := svc.FenceLeases(ctx, FenceRequest{RevokeAll: true, Reason: "manual"}, "tab")
		if err != nil || fenceRes.PendingReconcile || fenceCalls.Load() != 1 {
			t.Fatalf("guarded controlled_disable fence expected 1 remote call, got res=%+v err=%v calls=%d", fenceRes, err, fenceCalls.Load())
		}
	})
}
