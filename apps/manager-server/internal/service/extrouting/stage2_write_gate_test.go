package extrouting

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

func TestStage2_ObserveAndSelectiveGroupWriteGateAndHeaderAntispoofing(t *testing.T) {
	ctx := context.Background()
	var (
		mu           sync.Mutex
		putCalls     atomic.Int32
		lastSrvHdr   string
		lastBootHdr  string
		lastGuardHdr string
	)
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-CPA-SERVER-ID", "srv-grp")
		w.Header().Set("X-CPA-Boot-ID", "boot-grp")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-grp",
				IdentityPersisted: true,
				BootID:            "boot-grp",
				ContractVersion:   "v1",
				AppliedRev:        1,
				Capabilities:      []string{cpaext.CapGroupRoutingV1, cpaext.CapGroupBindingGuardV1},
			})
		case r.URL.Path == cpaPathRoutingTargets:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-grp", BootID: "boot-grp", AppliedRev: 1,
				Targets: []cpaext.RoutingTargetDTO{
					{TargetID: "p1", TargetKind: "provider", Provider: "openai", BindingRev: "b1", Available: true},
				},
			})
		case r.URL.Path == cpaPathRoutingGroupPolicy && r.Method == http.MethodGet:
			w.Header().Set("ETag", `"etag-1"`)
			_ = json.NewEncoder(w).Encode(cpaext.GroupPolicyDTO{
				ServerID: "srv-grp", BootID: "boot-grp", AppliedRev: 1, ETag: `"etag-1"`,
				ProviderGroups: []cpaext.ProviderGroupDTO{{ID: "g1", Enabled: true, Strategy: "round-robin", Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1", Weight: 1}}}},
				GroupRouting:   cpaext.GroupRoutingDTO{Enabled: true, MaxAttempts: 2, DefaultGroup: "g1", UnboundPolicy: "default"},
			})
		case r.URL.Path == cpaPathRoutingGroupPolicy && r.Method == http.MethodPut:
			putCalls.Add(1)
			mu.Lock()
			lastSrvHdr = r.Header.Get("X-CPA-SERVER-ID")
			lastBootHdr = r.Header.Get("X-CPA-Boot-ID")
			lastGuardHdr = r.Header.Get(cpaext.HeaderGuard)
			mu.Unlock()
			w.Header().Set("ETag", `"etag-2"`)
			_ = json.NewEncoder(w).Encode(cpaext.GroupPolicyDTO{
				ServerID: "srv-grp", BootID: "boot-grp", AppliedRev: 2, ETag: `"etag-2"`,
				ProviderGroups: []cpaext.ProviderGroupDTO{{ID: "g1", Enabled: true, Strategy: "round-robin", Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1", Weight: 1}}}},
				GroupRouting:   cpaext.GroupRoutingDTO{Enabled: true, MaxAttempts: 2, DefaultGroup: "g1", UnboundPolicy: "default"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	saveReq := GroupPolicySaveRequest{
		ETag:                    `"etag-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-grp",
		ExpectedBootID:          "boot-grp",
		ExpectedConnectionEpoch: SafeUint64Ptr(0),
		ProviderGroups:          []cpaext.ProviderGroupDTO{{ID: "g1", Enabled: true, Strategy: "round-robin", Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1", Weight: 1}}}},
		GroupRouting:            cpaext.GroupRoutingDTO{Enabled: true, MaxAttempts: 2, DefaultGroup: "g1", UnboundPolicy: "default"},
	}

	// 1. 默认 observe 模式：只读 GET 正常，PUT 必须被拒且发 0 条远端 PUT！
	authObs := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 0, cpaSrv.Client())
	svcObs := New(authObs, Options{})
	if _, err := svcObs.GetGroupPolicy(ctx); err != nil {
		t.Fatalf("observe GetGroupPolicy should succeed: %v", err)
	}
	if _, err := svcObs.SaveGroupPolicy(ctx, "tab-1", `"etag-1"`, saveReq); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("observe SaveGroupPolicy expected ErrReadOnly, got %v", err)
	}
	if putCalls.Load() != 0 {
		t.Fatalf("observe SaveGroupPolicy leaked %d PUTs, want 0", putCalls.Load())
	}

	// 2. guarded 模式但未启用 group_write（仅启用 quota_auto）：PUT 被拒且 0 PUT！
	authNoGroup := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 0, cpaSrv.Client()).
		WithWritePolicy(cpaext.GuardedWritePolicy(cpaext.ActionQuotaAuto))
	svcNoGroup := New(authNoGroup, Options{})
	if _, err := svcNoGroup.SaveGroupPolicy(ctx, "tab-1", `"etag-1"`, saveReq); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("guarded without group_write expected ErrReadOnly, got %v", err)
	}
	if putCalls.Load() != 0 {
		t.Fatalf("guarded without group_write leaked %d PUTs, want 0", putCalls.Load())
	}

	// 3. guarded + group_write（初始 epoch=0）：PUT 成功且携带权威验证的 X-CPA-SERVER-ID 与 X-CPA-Boot-ID！
	authGroup := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 0, cpaSrv.Client()).
		WithWritePolicy(cpaext.GuardedWritePolicy(cpaext.ActionGroupWrite))
	svcGroup := New(authGroup, Options{})
	res, err := svcGroup.SaveGroupPolicy(ctx, "tab-1", `"etag-1"`, saveReq)
	if err != nil {
		t.Fatalf("guarded+group_write SaveGroupPolicy failed: %v", err)
	}
	if res.AppliedRev != 2 || putCalls.Load() != 1 {
		t.Fatalf("unexpected save result: res=%+v puts=%d", res, putCalls.Load())
	}
	mu.Lock()
	gotSrv, gotBoot, gotGuard := lastSrvHdr, lastBootHdr, lastGuardHdr
	mu.Unlock()
	if gotSrv != "srv-grp" || gotBoot != "boot-grp" || gotGuard != cpaext.HeaderGuardStrict {
		t.Fatalf("expected verified headers srv-grp/boot-grp/guard=1, got %q/%q/%q", gotSrv, gotBoot, gotGuard)
	}
}
