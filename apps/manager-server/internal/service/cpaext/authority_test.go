package cpaext

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpa"
)

func TestAuthorityManagedPostureAndCapabilities(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != CapabilitiesPath {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer mgmt-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set(HeaderServerID, "srv-managed-1")
		_ = json.NewEncoder(w).Encode(CapabilitiesDTO{
			ServerID:          "srv-managed-1",
			IdentityPersisted: true,
			BootID:            "boot-1",
			ContractVersion:   "v1",
			AppliedRev:        7,
			Capabilities:      []string{CapGroupRoutingV1, CapRuntimeLeaseV1, CapQuotaReadV1, CapKeyHeadersV1},
		})
	}))
	defer srv.Close()

	auth := NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "mgmt-secret", 3, srv.Client()).WithWritePolicy(AllGuardedWritePolicy())
	snap, err := auth.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	if snap.Mode != ModeManaged || !snap.Supported || !snap.Writable {
		t.Fatalf("unexpected managed snapshot: %+v", snap)
	}
	if snap.ServerID != "srv-managed-1" || snap.BootID != "boot-1" || snap.ConnectionEpoch != 3 {
		t.Fatalf("unexpected identity/epoch in snapshot: %+v", snap)
	}
	if !snap.Capabilities.HasCapability(CapQuotaReadV1) {
		t.Fatalf("expected capability %s", CapQuotaReadV1)
	}
}

func TestAuthorityExternalGateSingleSnapshotAndInnerVsOuter401(t *testing.T) {
	var gateCalls atomic.Int32
	var outerRefusals atomic.Int32
	var innerSeen atomic.Int32
	var currentEpoch atomic.Uint64
	currentEpoch.Store(11)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v8/management/extensions/quota-read":
			// 外层 CPA 返回 200 OK，但内层第三方业务状态为 401/403：绝不可触发管理通道拒绝冻结。
			innerSeen.Add(1)
			w.Header().Set(HeaderServerID, "srv-ext-1")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(QuotaReadResponseDTO{
				JobID:           "job-1",
				Status:          "error",
				ServerID:        "srv-ext-1",
				BootID:          "boot-ext-1",
				Source:          "deepseek",
				TargetKind:      "provider",
				TargetID:        "p-1",
				InnerHTTPStatus: http.StatusUnauthorized,
				ErrorCode:       "upstream_unauthorized",
			})
		case "/v8/management/extensions/capabilities":
			if r.Header.Get("Authorization") != "Bearer good-ext-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set(HeaderServerID, "srv-ext-1")
			_ = json.NewEncoder(w).Encode(CapabilitiesDTO{
				ServerID:          "srv-ext-1",
				IdentityPersisted: true,
				BootID:            "boot-ext-1",
				ContractVersion:   "v1",
				Capabilities:      []string{CapQuotaReadV1, CapRuntimeLeaseV1},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var mu sync.Mutex
	activeKey := "good-ext-key"
	frozen := false

	gate := func(ctx context.Context, call func(requestCtx context.Context, target cpa.ExternalSavedCredentialTarget) error) error {
		mu.Lock()
		defer mu.Unlock()
		gateCalls.Add(1)
		if frozen {
			return cpa.ErrManagementRejected
		}
		target := cpa.ExternalSavedCredentialTarget{
			BaseURL:       srv.URL,
			ManagementKey: activeKey,
		}
		observedCtx := cpa.WithExternalHeaderObserver(ctx, func(statusCode int, _ bool) {
			if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
				outerRefusals.Add(1)
				frozen = true
			}
		})
		return call(observedCtx, target)
	}

	auth := NewStaticExternalAuthority("inst-ext", "conn-ext", gate, func(context.Context) (uint64, error) {
		return currentEpoch.Load(), nil
	}, srv.Client()).WithWritePolicy(AllGuardedWritePolicy())

	// 1. 内层 JSON 401 不得触发管理拒权冻结。
	resp, err := auth.Do(context.Background(), ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v8/management/extensions/quota-read",
		Body:   []byte(`{"source":"deepseek","target_kind":"provider","target_id":"p-1"}`),
	})
	if err != nil {
		t.Fatalf("Do(quota-read inner 401) unexpected error = %v", err)
	}
	if resp.StatusCode != http.StatusOK || resp.ConnectionEpoch != 11 {
		t.Fatalf("unexpected response: status=%d epoch=%d", resp.StatusCode, resp.ConnectionEpoch)
	}
	if outerRefusals.Load() != 0 {
		t.Fatalf("inner 401 must NEVER trip ExternalSavedCredentialGate refusal, got %d", outerRefusals.Load())
	}

	// 验证后续正常管理请求仍可通行。
	caps, supported, err := auth.Capabilities(context.Background())
	if err != nil || !supported || caps.ServerID != "srv-ext-1" {
		t.Fatalf("expected healthy capabilities after inner 401, got caps=%+v supported=%v err=%v", caps, supported, err)
	}

	// 2. 切换为错误 CPA Management Key 后，外层 401 必须触发拒权冻结并返回 ErrManagementRejected。
	mu.Lock()
	activeKey = "bad-ext-key"
	mu.Unlock()
	_, _, err = auth.Capabilities(context.Background())
	if !errors.Is(err, cpa.ErrManagementRejected) {
		t.Fatalf("expected outer 401 to unwrap ErrManagementRejected, got %v", err)
	}
	if outerRefusals.Load() != 1 {
		t.Fatalf("expected exactly 1 outer refusal recorded, got %d", outerRefusals.Load())
	}
	if gateCalls.Load() != 3 {
		t.Fatalf("expected all 3 external calls serialized through gate, got %d", gateCalls.Load())
	}
}

func TestAuthorityGraceful404Degradation(t *testing.T) {
	var hitV0 atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v0/management/config" {
			hitV0.Store(true)
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	auth := NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "mgmt-secret", 1, srv.Client())
	caps, supported, err := auth.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities(404) unexpected error: %v", err)
	}
	if supported || caps.ServerID != "" {
		t.Fatalf("expected unsupported degradation on 404, got supported=%v caps=%+v", supported, caps)
	}
	if hitV0.Load() {
		t.Fatal("must never fall back to /v0/management")
	}

	snap, err := auth.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot(404) unexpected error: %v", err)
	}
	if snap.Supported || snap.Writable || snap.ReadOnlyReason != ReasonExtensionsUnsupported {
		t.Fatalf("unexpected 404 snapshot: %+v", snap)
	}
}

func TestAuthorityIdentityNotPersistedAndABACrossTalkGuard(t *testing.T) {
	var currentServerID atomic.Value
	currentServerID.Store("srv-A")
	var persisted atomic.Bool
	persisted.Store(false)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sid := currentServerID.Load().(string)
		w.Header().Set(HeaderServerID, sid)
		_ = json.NewEncoder(w).Encode(CapabilitiesDTO{
			ServerID:          sid,
			IdentityPersisted: persisted.Load(),
			BootID:            "boot-" + sid,
			ContractVersion:   "v1",
			Capabilities:      []string{CapRuntimeLeaseV1, CapQuotaReadV1},
		})
	}))
	defer srv.Close()

	auth := NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "mgmt-secret", 1, srv.Client()).WithWritePolicy(AllGuardedWritePolicy())

	// identity_persisted == false 必须只读。
	snap, err := auth.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	if snap.Writable || snap.ReadOnlyReason != ReasonIdentityNotPersisted {
		t.Fatalf("expected read-only when identity_persisted=false, got %+v", snap)
	}

	// 持久化后锚定 srv-A。
	persisted.Store(true)
	snap, err = auth.Snapshot(context.Background())
	if err != nil || !snap.Writable || snap.ServerID != "srv-A" {
		t.Fatalf("expected writable srv-A, got snap=%+v err=%v", snap, err)
	}

	// 同 connection_epoch 下底层悄悄切到 srv-B：必须检测冲突并降级只读！
	currentServerID.Store("srv-B")
	snap, err = auth.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot(srv-B) unexpected error: %v", err)
	}
	if snap.Writable || snap.ReadOnlyReason != ReasonServerIDMismatch {
		t.Fatalf("expected server_id mismatch read-only guard, got %+v", snap)
	}

	// 校验 ValidateGeneration 防 A->B->A 串用。
	expected := GenerationTuple{
		ServerID:          "srv-A",
		IdentityPersisted: true,
		BootID:            "boot-1",
		ConnectionEpoch:   1,
		BindingRev:        "rev-1",
		PolicyRev:         2,
	}
	// A -> B -> A 经历 epoch 变更后虽然回到 srv-A，仍因 connection_epoch / boot_id 失配被拦截。
	returnedA := GenerationTuple{
		ServerID:          "srv-A",
		IdentityPersisted: true,
		BootID:            "boot-2",
		ConnectionEpoch:   3,
		BindingRev:        "rev-1",
		PolicyRev:         2,
	}
	if err := ValidateGeneration(expected, returnedA, true); !errors.Is(err, ErrGenerationMismatch) {
		t.Fatalf("expected ErrGenerationMismatch on A->B->A replay, got %v", err)
	}
}

func TestAuthorityTrialHoldAndPathGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(HeaderServerID, "srv-1")
		_ = json.NewEncoder(w).Encode(CapabilitiesDTO{
			ServerID:          "srv-1",
			IdentityPersisted: true,
			BootID:            "boot-1",
			ContractVersion:   "v1",
		})
	}))
	defer srv.Close()

	auth := NewAuthority(AuthorityConfig{
		HTTPClient: srv.Client(),
		ResolvePosture: func(context.Context) (PostureState, error) {
			return PostureState{
				Mode:                 ModeManaged,
				InstallationID:       "inst",
				ConnectionID:         "conn",
				ConnectionEpoch:      1,
				ProductComplete:      true,
				ManagedBaseURL:       srv.URL,
				ManagedManagementKey: "secret",
			}, nil
		},
		SchemaReadyCheck: func(context.Context) (bool, error) {
			return false, nil
		},
	})

	middleware.EngageProcessStartupWriteFreeze()
	defer middleware.ReleaseProcessStartupWriteFreeze()

	allowed, reason := auth.WriteAllowed(context.Background())
	if allowed || reason != TrialHoldUninitializedStatus {
		t.Fatalf("expected trial_hold_uninitialized read-only, got allowed=%v reason=%q", allowed, reason)
	}

	// 禁止访问 /v0/management 或路径穿越。
	for _, bad := range []string{"/v0/management/config", "/v8/management/../v0/config", "http://evil.com/v8/management/x"} {
		if _, err := auth.Do(context.Background(), ManagementRequest{Method: http.MethodGet, Path: bad}); !errors.Is(err, ErrInvalidManagementPath) {
			t.Fatalf("path %q expected ErrInvalidManagementPath, got %v", bad, err)
		}
	}
}
