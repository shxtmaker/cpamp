package cpaext

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpa"
)

func TestParseWritePolicyFailClosedAndActionAllowlist(t *testing.T) {
	// 缺省、空值、observe 及任意非法写入模式必须一律失败关闭为 observe。
	failClosedModes := []string{"", "   ", "observe", "OBSERVE", "write", "true", "1", "all", "guarded_plus", "invalid"}
	for _, rawMode := range failClosedModes {
		p := ParseWritePolicy(rawMode, "quota_auto,probe_auto,auto_recover,group_write")
		if p.Mode != WriteModeObserve {
			t.Fatalf("ParseWritePolicy(%q) mode = %q, want observe", rawMode, p.Mode)
		}
		if p.AllowControlledDisable {
			t.Fatalf("ParseWritePolicy(%q) must not allow controlled_disable in observe mode", rawMode)
		}
		for _, act := range []ExtAction{ActionQuotaAuto, ActionProbeAuto, ActionAutoRecover, ActionGroupWrite, ActionControlledDisable} {
			if ok, reason := p.AllowsAction(act); ok || reason != ReasonWriteModeObserve {
				t.Fatalf("observe mode AllowsAction(%q) = (%v, %q), want (false, %q)", act, ok, reason, ReasonWriteModeObserve)
			}
		}
		if ok, _ := p.AllowsAction(ActionReconcile); !ok {
			t.Fatalf("observe mode must allow read-only reconcile")
		}
	}

	// guarded 模式下空 allowlist 仅允许 controlled_disable 与 reconcile，拒绝 4 类自动/写动作。
	pEmpty := ParseWritePolicy("guarded", "")
	if pEmpty.Mode != WriteModeGuarded || !pEmpty.AllowControlledDisable {
		t.Fatalf("ParseWritePolicy(guarded, empty) = %+v", pEmpty)
	}
	for _, act := range []ExtAction{ActionQuotaAuto, ActionProbeAuto, ActionAutoRecover, ActionGroupWrite} {
		if ok, reason := pEmpty.AllowsAction(act); ok || reason != ReasonActionNotEnabled {
			t.Fatalf("guarded empty allowlist AllowsAction(%q) = (%v, %q), want (false, %q)", act, ok, reason, ReasonActionNotEnabled)
		}
	}
	if ok, _ := pEmpty.AllowsAction(ActionControlledDisable); !ok {
		t.Fatalf("guarded mode must allow controlled_disable")
	}

	// 未知 token 必须被安全忽略，绝不授予通配或额外权限。
	pMixed := ParseWritePolicy("  GUARDED ", "quota_auto, *, all, admin, GROUP_WRITE, unknown_op, ")
	if pMixed.Mode != WriteModeGuarded {
		t.Fatalf("expected guarded mode, got %q", pMixed.Mode)
	}
	if ok, _ := pMixed.AllowsAction(ActionQuotaAuto); !ok {
		t.Fatal("expected quota_auto enabled")
	}
	if ok, _ := pMixed.AllowsAction(ActionGroupWrite); !ok {
		t.Fatal("expected group_write enabled")
	}
	if ok, reason := pMixed.AllowsAction(ActionProbeAuto); ok || reason != ReasonActionNotEnabled {
		t.Fatalf("expected probe_auto blocked, got (%v, %q)", ok, reason)
	}
	if ok, reason := pMixed.AllowsAction(ActionAutoRecover); ok || reason != ReasonActionNotEnabled {
		t.Fatalf("expected auto_recover blocked, got (%v, %q)", ok, reason)
	}
	if ok, _ := pMixed.AllowsAction(ExtAction("*")); ok {
		t.Fatal("wildcard token must never be granted")
	}
	if len(pMixed.IgnoredActionTokens) != 4 {
		t.Fatalf("expected 4 ignored unknown tokens, got %v", pMixed.IgnoredActionTokens)
	}

	// ComputeAllowedActions 同时受 CPA 能力位（含 Stage 3 guard 能力）、写冻结与身份持久化约束。
	capsFull := CapabilitiesDTO{Capabilities: []string{
		CapQuotaReadV1, CapRuntimeLeaseV1, CapLeaseGuardV1,
		CapDiagnosticRunV1, CapDiagnosticBindingV1,
		CapGroupRoutingV1, CapGroupBindingGuardV1,
	}}
	gotGuarded := pMixed.ComputeAllowedActions(true, true, false, true, true, capsFull)
	wantGuarded := []string{"controlled_disable", "group_write", "quota_auto", "reconcile"}
	if !reflect.DeepEqual(gotGuarded, wantGuarded) {
		t.Fatalf("ComputeAllowedActions(guarded) = %v, want %v", gotGuarded, wantGuarded)
	}
	// 缺少 group_binding_guard_v1 或 lease_guard_v1 时不得公布对应写动作（禁止降级为无条件写入）。
	capsWithoutGuards := CapabilitiesDTO{Capabilities: []string{CapQuotaReadV1, CapRuntimeLeaseV1, CapDiagnosticRunV1, CapGroupRoutingV1}}
	gotWithoutGuards := pMixed.ComputeAllowedActions(true, true, false, true, true, capsWithoutGuards)
	wantWithoutGuards := []string{"reconcile"}
	if !reflect.DeepEqual(gotWithoutGuards, wantWithoutGuards) {
		t.Fatalf("ComputeAllowedActions(without guard caps) = %v, want %v", gotWithoutGuards, wantWithoutGuards)
	}
	// 具备 group_routing_v1 + group_binding_guard_v1 但缺少 runtime_lease_v1 时仅公布 group_write。
	capsRoutingOnly := CapabilitiesDTO{Capabilities: []string{CapGroupRoutingV1, CapGroupBindingGuardV1}}
	gotRoutingOnly := pMixed.ComputeAllowedActions(true, true, false, true, true, capsRoutingOnly)
	wantRoutingOnly := []string{"group_write", "reconcile"}
	if !reflect.DeepEqual(gotRoutingOnly, wantRoutingOnly) {
		t.Fatalf("ComputeAllowedActions(routing-only) = %v, want %v", gotRoutingOnly, wantRoutingOnly)
	}
	// 写冻结时必须清空所有动作。
	if gotFrozen := pMixed.ComputeAllowedActions(true, true, true, true, true, capsFull); len(gotFrozen) != 0 {
		t.Fatalf("ComputeAllowedActions(frozen) = %v, want []", gotFrozen)
	}
	// 零值 Authority 默认失败关闭为 observe。
	defAuth := NewAuthority(AuthorityConfig{})
	if defAuth.WritePolicy().Mode != WriteModeObserve {
		t.Fatalf("NewAuthority default mode = %q, want observe", defAuth.WritePolicy().Mode)
	}
}

func TestValidateGenerationStrictlyDistinguishesZeroFromUnset(t *testing.T) {
	// 0 -> 1 连接代次转换在 HasConnectionEpoch=true 时必须严格拒绝！
	err := ValidateGeneration(
		GenerationTuple{ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ConnectionEpoch: 0, HasConnectionEpoch: true},
		GenerationTuple{ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ConnectionEpoch: 1, HasConnectionEpoch: true},
		true,
	)
	if !errors.Is(err, ErrConnectionEpochMismatch) {
		t.Fatalf("expected ErrConnectionEpochMismatch on 0->1, got %v", err)
	}

	// 0 -> 1 策略代次转换在 HasPolicyRev=true 时必须严格拒绝！
	err = ValidateGeneration(
		GenerationTuple{ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ConnectionEpoch: 0, HasConnectionEpoch: true, PolicyRev: 0, HasPolicyRev: true},
		GenerationTuple{ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ConnectionEpoch: 0, HasConnectionEpoch: true, PolicyRev: 1, HasPolicyRev: true},
		true,
	)
	if !errors.Is(err, ErrPolicyRevMismatch) {
		t.Fatalf("expected ErrPolicyRevMismatch on policy_rev 0->1, got %v", err)
	}

	// 0 == 0 严格匹配时放行。
	if err := ValidateGeneration(
		GenerationTuple{ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ConnectionEpoch: 0, HasConnectionEpoch: true, PolicyRev: 0, HasPolicyRev: true},
		GenerationTuple{ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ConnectionEpoch: 0, HasConnectionEpoch: true, PolicyRev: 0, HasPolicyRev: true},
		true,
	); err != nil {
		t.Fatalf("expected 0==0 to pass, got %v", err)
	}
}

func TestDoGuardedWrite_V19_EpochGuardsHeadersAndSQLiteTxInvariant(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)

	t.Run("managed_switch_zero_requests_to_new_instance_and_header_antispoofing", func(t *testing.T) {
		var (
			mu          sync.Mutex
			hitsA       atomic.Int32
			hitsB       atomic.Int32
			lastSrvHdrA string
			lastBootA   string
			curURL      string
			curEpoch    uint64
		)
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(HeaderServerID, "srv-A")
			if r.URL.Path == CapabilitiesPath {
				_ = json.NewEncoder(w).Encode(CapabilitiesDTO{
					ServerID: "srv-A", IdentityPersisted: true, BootID: "boot-A", ContractVersion: "v1",
					Capabilities: []string{CapRuntimeLeaseV1, CapGroupRoutingV1},
				})
				return
			}
			hitsA.Add(1)
			mu.Lock()
			lastSrvHdrA = r.Header.Get(HeaderServerID)
			lastBootA = r.Header.Get(HeaderBootID)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srvA.Close()

		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitsB.Add(1)
			w.Header().Set(HeaderServerID, "srv-B")
			w.WriteHeader(http.StatusOK)
		}))
		defer srvB.Close()

		curURL = srvA.URL
		curEpoch = 0 // 测试初始代次 0！

		auth := NewAuthority(AuthorityConfig{
			WritePolicy:              GuardedWritePolicy(ActionGroupWrite),
			RequireConfirmedSnapshot: true,
			NowFunc:                  func() time.Time { return now },
			HTTPClient:               srvA.Client(),
			ResolvePosture: func(context.Context) (PostureState, error) {
				mu.Lock()
				u, ep := curURL, curEpoch
				mu.Unlock()
				return PostureState{
					Mode:                 ModeManaged,
					InstallationID:       "inst-1",
					ConnectionID:         "conn-1",
					ConnectionEpoch:      ep,
					ProductComplete:      true,
					ManagedBaseURL:       u,
					ManagedManagementKey: "secret",
				}, nil
			},
		})

		ctx := context.Background()
		snap0, err := auth.Snapshot(ctx)
		if err != nil || !snap0.Writable || snap0.ConnectionEpoch != 0 || snap0.LastConfirmedAtMS != now.UnixMilli() {
			t.Fatalf("unexpected initial epoch=0 snapshot: snap=%+v err=%v", snap0, err)
		}

		// 1. 伪造浏览器头 X-CPA-SERVER-ID / X-CPA-Boot-ID 绝不可覆盖权威快照安全头。
		spoofedHdr := http.Header{}
		spoofedHdr.Set("X-CPA-SERVER-ID", "spoofed-evil-server")
		spoofedHdr.Set("X-CPA-Boot-ID", "spoofed-evil-boot")
		spoofedHdr.Set("x-cpa-server-id", "spoofed-lower")
		spoofedHdr.Set("Authorization", "Bearer evil-token")
		_, err = auth.DoGuardedWrite(ctx, WriteGuardSpec{
			Action:                  ActionGroupWrite,
			RequiredCapabilities:    []string{CapGroupRoutingV1},
			InstallationID:          "inst-1",
			ConnectionID:            "conn-1",
			ExpectedServerID:        "srv-A",
			ExpectedBootID:          "boot-A",
			ExpectedConnectionEpoch: Uint64Ptr(0),
			RequirePersisted:        true,
		}, ManagementRequest{
			Method:  http.MethodPut,
			Path:    "/v8/management/routing/group-policy",
			Headers: spoofedHdr,
			Body:    []byte(`{}`),
		})
		if err != nil {
			t.Fatalf("valid epoch=0 write failed: %v", err)
		}
		mu.Lock()
		gotSrv, gotBoot := lastSrvHdrA, lastBootA
		mu.Unlock()
		if gotSrv != "srv-A" || gotBoot != "boot-A" {
			t.Fatalf("security headers overwritten! got server=%q boot=%q, want srv-A/boot-A", gotSrv, gotBoot)
		}

		// 2. 缺少 ExpectedConnectionEpoch (nil) 必须失败关闭（区分 nil 与 0）。
		if _, err := auth.DoGuardedWrite(ctx, WriteGuardSpec{
			Action:           ActionGroupWrite,
			ExpectedServerID: "srv-A",
			ExpectedBootID:   "boot-A",
			RequirePersisted: true,
		}, ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/group-policy"}); !errors.Is(err, ErrMissingPrecondition) {
			t.Fatalf("nil ExpectedConnectionEpoch must return ErrMissingPrecondition, got %v", err)
		}

		// 3. 持有 SQLite 事务期间调用 Do / DoGuardedWrite 必须立即拒绝（0 HTTP）。
		txCtx := WithSQLiteTxActive(ctx)
		beforeHitsA := hitsA.Load()
		if _, err := auth.Do(txCtx, ManagementRequest{Method: http.MethodGet, Path: CapabilitiesPath}); !errors.Is(err, ErrSQLiteTxActive) {
			t.Fatalf("Do inside SQLite tx must return ErrSQLiteTxActive, got %v", err)
		}
		if _, err := auth.DoGuardedWrite(txCtx, WriteGuardSpec{
			Action:                  ActionGroupWrite,
			ExpectedServerID:        "srv-A",
			ExpectedBootID:          "boot-A",
			ExpectedConnectionEpoch: Uint64Ptr(0),
			RequirePersisted:        true,
		}, ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/group-policy"}); !errors.Is(err, ErrSQLiteTxActive) {
			t.Fatalf("DoGuardedWrite inside SQLite tx must return ErrSQLiteTxActive, got %v", err)
		}
		if hitsA.Load() != beforeHitsA {
			t.Fatalf("SQLite tx guard leaked HTTP request")
		}

		// 4. 初始代次 0 -> 1 切换到新实例 srv-B：旧操作被拒，向 srv-B 发送 0 条请求！
		mu.Lock()
		curURL = srvB.URL
		curEpoch = 1
		mu.Unlock()
		if _, err := auth.DoGuardedWrite(ctx, WriteGuardSpec{
			Action:                  ActionGroupWrite,
			RequiredCapabilities:    []string{CapGroupRoutingV1},
			InstallationID:          "inst-1",
			ConnectionID:            "conn-1",
			ExpectedServerID:        "srv-A",
			ExpectedBootID:          "boot-A",
			ExpectedConnectionEpoch: Uint64Ptr(0),
			RequirePersisted:        true,
		}, ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/group-policy", Body: []byte(`{}`)}); !errors.Is(err, ErrConnectionEpochMismatch) {
			t.Fatalf("0->1 managed switch must fail with ErrConnectionEpochMismatch, got %v", err)
		}
		if hitsB.Load() != 0 {
			t.Fatalf("switched managed instance B received %d requests, want 0", hitsB.Load())
		}

		// 5. A -> B -> A (epoch 1 -> 2 -> 3) 即使切回 srv-A，旧 epoch 1 操作永久被拒（0 请求）！
		mu.Lock()
		curURL = srvA.URL
		curEpoch = 3
		mu.Unlock()
		beforeHitsA = hitsA.Load()
		if _, err := auth.DoGuardedWrite(ctx, WriteGuardSpec{
			Action:                  ActionGroupWrite,
			RequiredCapabilities:    []string{CapGroupRoutingV1},
			InstallationID:          "inst-1",
			ConnectionID:            "conn-1",
			ExpectedServerID:        "srv-A",
			ExpectedBootID:          "boot-A",
			ExpectedConnectionEpoch: Uint64Ptr(1),
			RequirePersisted:        true,
		}, ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/group-policy", Body: []byte(`{}`)}); !errors.Is(err, ErrConnectionEpochMismatch) {
			t.Fatalf("A->B->A (1->2->3) replay must fail with ErrConnectionEpochMismatch, got %v", err)
		}
		if hitsA.Load() != beforeHitsA {
			t.Fatalf("A->B->A stale epoch write leaked request to A")
		}
	})

	t.Run("external_gate_epoch_error_and_switch_fail_closed_zero_requests", func(t *testing.T) {
		var (
			mu       sync.Mutex
			hitsA    atomic.Int32
			hitsB    atomic.Int32
			curURL   string
			curEpoch uint64 = 1
			epochErr error
		)
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(HeaderServerID, "srv-ext-A")
			if r.URL.Path == CapabilitiesPath {
				_ = json.NewEncoder(w).Encode(CapabilitiesDTO{
					ServerID: "srv-ext-A", IdentityPersisted: true, BootID: "boot-ext-A", ContractVersion: "v1",
					Capabilities: []string{CapRuntimeLeaseV1},
				})
				return
			}
			hitsA.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srvA.Close()

		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitsB.Add(1)
			w.Header().Set(HeaderServerID, "srv-ext-B")
			w.WriteHeader(http.StatusOK)
		}))
		defer srvB.Close()

		curURL = srvA.URL
		var gateMu sync.Mutex
		gate := func(ctx context.Context, call func(requestCtx context.Context, target cpa.ExternalSavedCredentialTarget) error) error {
			gateMu.Lock()
			defer gateMu.Unlock()
			mu.Lock()
			u := curURL
			mu.Unlock()
			return call(ctx, cpa.ExternalSavedCredentialTarget{
				BaseURL:       u,
				ManagementKey: "ext-secret",
			})
		}

		// 故意让 ResolvePosture 返回旧快照 epoch=1，仅在 ExternalSavedCredentialGate 锁内读取实时代次，
		// 证明即使外层姿态滞后，锁内读取报错或切换仍 100% 失败关闭且发 0 条请求。
		auth := NewAuthority(AuthorityConfig{
			WritePolicy:              GuardedWritePolicy(ActionQuotaAuto),
			RequireConfirmedSnapshot: true,
			HTTPClient:               srvA.Client(),
			ResolvePosture: func(context.Context) (PostureState, error) {
				return PostureState{
					Mode:            ModeExternal,
					InstallationID:  "inst-ext",
					ConnectionID:    "conn-ext",
					ConnectionEpoch: 1, // 故意固定旧值，验证不会回退到此值！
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

		ctx := context.Background()
		if snap, err := auth.Snapshot(ctx); err != nil || !snap.Writable || snap.ConnectionEpoch != 1 {
			t.Fatalf("initial external snapshot failed: snap=%+v err=%v", snap, err)
		}

		// 1. 锁内 ExternalEpochInLockFn 报错：必须立即阻断，严禁回退旧的 state.ConnectionEpoch (1)！
		mu.Lock()
		epochErr = errors.New("simulated sqlite busy inside credential gate")
		mu.Unlock()
		if _, err := auth.DoGuardedWrite(ctx, WriteGuardSpec{
			Action:                  ActionQuotaAuto,
			RequiredCapabilities:    []string{CapRuntimeLeaseV1},
			ExpectedServerID:        "srv-ext-A",
			ExpectedBootID:          "boot-ext-A",
			ExpectedConnectionEpoch: Uint64Ptr(1),
			RequirePersisted:        true,
		}, ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/runtime-overrides/slot-1", Body: []byte(`{}`)}); !errors.Is(err, ErrExternalEpochReadFail) {
			t.Fatalf("ExternalEpochInLockFn error must fail closed with ErrExternalEpochReadFail, got %v", err)
		}
		if hitsA.Load() != 0 || hitsB.Load() != 0 {
			t.Fatalf("ExternalEpochInLockFn failure leaked HTTP request: A=%d B=%d", hitsA.Load(), hitsB.Load())
		}

		// 普通 Do 在锁内读代次报错时同样必须失败关闭！
		if _, err := auth.Do(ctx, ManagementRequest{Method: http.MethodGet, Path: CapabilitiesPath}); !errors.Is(err, ErrExternalEpochReadFail) {
			t.Fatalf("Do() with ExternalEpochInLockFn error must return ErrExternalEpochReadFail, got %v", err)
		}

		// 2. External 连接切到 srv-B (epoch=2)：锁内拒绝旧 epoch=1，srv-B 收到 0 条请求！
		mu.Lock()
		epochErr = nil
		curURL = srvB.URL
		curEpoch = 2
		mu.Unlock()
		if _, err := auth.DoGuardedWrite(ctx, WriteGuardSpec{
			Action:                  ActionQuotaAuto,
			RequiredCapabilities:    []string{CapRuntimeLeaseV1},
			ExpectedServerID:        "srv-ext-A",
			ExpectedBootID:          "boot-ext-A",
			ExpectedConnectionEpoch: Uint64Ptr(1),
			RequirePersisted:        true,
		}, ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/runtime-overrides/slot-1", Body: []byte(`{}`)}); !errors.Is(err, ErrConnectionEpochMismatch) {
			t.Fatalf("external switch 1->2 must return ErrConnectionEpochMismatch, got %v", err)
		}
		if hitsB.Load() != 0 {
			t.Fatalf("switched external instance B received %d requests, want 0", hitsB.Load())
		}

		// 3. External A -> B -> A (epoch 1 -> 2 -> 3) 切回 srv-A 后，旧 epoch=1 操作仍永久被拒！
		mu.Lock()
		curURL = srvA.URL
		curEpoch = 3
		mu.Unlock()
		if _, err := auth.DoGuardedWrite(ctx, WriteGuardSpec{
			Action:                  ActionQuotaAuto,
			RequiredCapabilities:    []string{CapRuntimeLeaseV1},
			ExpectedServerID:        "srv-ext-A",
			ExpectedBootID:          "boot-ext-A",
			ExpectedConnectionEpoch: Uint64Ptr(1),
			RequirePersisted:        true,
		}, ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/runtime-overrides/slot-1", Body: []byte(`{}`)}); !errors.Is(err, ErrConnectionEpochMismatch) {
			t.Fatalf("external A->B->A (1->2->3) must return ErrConnectionEpochMismatch, got %v", err)
		}
		if hitsA.Load() != 0 {
			t.Fatalf("external A->B->A leaked request to A: %d", hitsA.Load())
		}
	})

	t.Run("write_freeze_and_observe_block_with_zero_http", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		// 默认 observe 模式：0 HTTP。
		authObserve := NewStaticManagedAuthority("i", "c", srv.URL, "k", 1, srv.Client())
		if _, err := authObserve.DoGuardedWrite(context.Background(), WriteGuardSpec{
			Action:                  ActionQuotaAuto,
			ExpectedServerID:        "srv-1",
			ExpectedBootID:          "boot-1",
			ExpectedConnectionEpoch: Uint64Ptr(1),
			RequirePersisted:        true,
		}, ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/runtime-overrides/s1"}); !errors.Is(err, ErrWriteModeObserve) {
			t.Fatalf("observe mode expected ErrWriteModeObserve, got %v", err)
		}

		// guarded 模式但在写冻结期间：0 HTTP。
		authGuarded := NewStaticManagedAuthority("i", "c", srv.URL, "k", 1, srv.Client()).WithWritePolicy(AllGuardedWritePolicy())
		middleware.EngageProcessStartupWriteFreeze()
		defer middleware.ReleaseProcessStartupWriteFreeze()
		if _, err := authGuarded.DoGuardedWrite(context.Background(), WriteGuardSpec{
			Action:                  ActionQuotaAuto,
			ExpectedServerID:        "srv-1",
			ExpectedBootID:          "boot-1",
			ExpectedConnectionEpoch: Uint64Ptr(1),
			RequirePersisted:        true,
		}, ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/runtime-overrides/s1"}); !errors.Is(err, ErrWriteFrozen) {
			t.Fatalf("write freeze expected ErrWriteFrozen, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("observe/freeze leaked %d HTTP calls, want 0", hits.Load())
		}
	})
}
