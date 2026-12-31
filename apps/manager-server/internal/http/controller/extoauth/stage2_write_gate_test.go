package extoauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpa"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

func TestHandler_Stage2_GuardedWriteObserveEpochZeroAndSwitchBlocking(t *testing.T) {
	var (
		mu          sync.Mutex
		hitsA       atomic.Int32
		hitsB       atomic.Int32
		lastEpoch   string
		lastSrvHdr  string
		lastBootHdr string
		curURL      string
		curEpoch    uint64
	)

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-oauth-A")
		if r.URL.Path == cpaext.CapabilitiesPath {
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-oauth-A",
				IdentityPersisted: true,
				BootID:            "boot-oauth-A",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapOAuthExtensionsV1},
			})
			return
		}
		hitsA.Add(1)
		mu.Lock()
		lastEpoch = r.Header.Get(cpaext.HeaderConnectionEpoch)
		lastSrvHdr = r.Header.Get(cpaext.HeaderServerID)
		lastBootHdr = r.Header.Get(cpaext.HeaderBootID)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"session_id":"s-zero","provider":"qoder-cn","status":"pending"}`))
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		w.Header().Set(cpaext.HeaderServerID, "srv-oauth-B")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"session_id":"s-wrong","provider":"qoder-cn","status":"pending"}`))
	}))
	defer srvB.Close()

	curURL = srvA.URL
	curEpoch = 0 // 初始代次 0：必须透传 "0"，绝不可省略！

	var gateMu sync.Mutex
	gate := func(ctx context.Context, call func(requestCtx context.Context, target cpa.ExternalSavedCredentialTarget) error) error {
		gateMu.Lock()
		defer gateMu.Unlock()
		mu.Lock()
		u := curURL
		if u == "SWITCH_TO_B" {
			u = srvB.URL
		}
		mu.Unlock()
		return call(ctx, cpa.ExternalSavedCredentialTarget{
			BaseURL:       u,
			ManagementKey: "ext-secret",
		})
	}

	makeAuth := func(policy cpaext.WritePolicy) *cpaext.Authority {
		return cpaext.NewAuthority(cpaext.AuthorityConfig{
			WritePolicy:              policy,
			RequireConfirmedSnapshot: true,
			HTTPClient:               srvA.Client(),
			ResolvePosture: func(context.Context) (cpaext.PostureState, error) {
				mu.Lock()
				ep := curEpoch
				mu.Unlock()
				return cpaext.PostureState{
					Mode:            cpaext.ModeExternal,
					InstallationID:  "inst-oauth",
					ConnectionID:    "conn-oauth",
					ConnectionEpoch: ep,
					ProductComplete: true,
					ExternalGate:    gate,
					ExternalEpochInLockFn: func(context.Context) (uint64, error) {
						mu.Lock()
						defer mu.Unlock()
						return curEpoch, nil
					},
				}, nil
			},
		})
	}

	// 1. 默认 observe 模式：POST /oauth/sessions、POST /oauth/import、callback、DELETE 均发 0 条写请求！
	obsRouter := &extmount.Router{OAuthHandler: NewHandler(makeAuth(cpaext.DefaultWritePolicy()))}
	obsCases := []struct {
		method, subpath, body string
	}{
		{http.MethodPost, "oauth/sessions", `{"provider":"qoder-cn"}`},
		{http.MethodPost, "oauth/import", `{"provider":"qoder-cn","mode":"pat","token":"x"}`},
		{http.MethodPost, "oauth/sessions/s1/callback", `{"callback_url":"http://127.0.0.1/cb?code=1"}`},
		{http.MethodDelete, "oauth/sessions/s1", ""},
	}
	for _, tc := range obsCases {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, "/api/v2/extensions/"+tc.subpath, strings.NewReader(tc.body))
		req.Header.Set(cpaext.HeaderClientSession, "tab-obs")
		obsRouter.ServeSubpath(w, req, tc.subpath, true)
		if w.Code != http.StatusConflict {
			t.Fatalf("observe %s %s = %d %s, want 409", tc.method, tc.subpath, w.Code, w.Body.String())
		}
	}
	if hitsA.Load() != 0 || hitsB.Load() != 0 {
		t.Fatalf("observe OAuth writes leaked HTTP calls: A=%d B=%d", hitsA.Load(), hitsB.Load())
	}

	// 2. guarded 模式 + 初始连接代次 0：X-CPAMP-Connection-Epoch 必须严格发送 "0"，
	// 且携带已核验的 X-CPA-SERVER-ID 与 X-CPA-Boot-ID（浏览器伪造头不得覆盖）。
	guardedRouter := &extmount.Router{OAuthHandler: NewHandler(makeAuth(cpaext.GuardedWritePolicy()))}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v2/extensions/oauth/sessions", strings.NewReader(`{"provider":"qoder-cn"}`))
	req.Header.Set(cpaext.HeaderClientSession, "tab-guarded")
	req.Header.Set(cpaext.HeaderServerID, "browser-spoof-server")
	req.Header.Set(cpaext.HeaderBootID, "browser-spoof-boot")
	guardedRouter.ServeSubpath(w, req, "oauth/sessions", true)
	if w.Code != http.StatusCreated {
		t.Fatalf("guarded epoch=0 POST /oauth/sessions = %d %s, want 201", w.Code, w.Body.String())
	}
	mu.Lock()
	gotEp, gotSrv, gotBoot := lastEpoch, lastSrvHdr, lastBootHdr
	mu.Unlock()
	if gotEp != "0" {
		t.Fatalf("X-CPAMP-Connection-Epoch at epoch=0 = %q, want \"0\"", gotEp)
	}
	if gotSrv != "srv-oauth-A" || gotBoot != "boot-oauth-A" {
		t.Fatalf("verified headers overwritten: server=%q boot=%q", gotSrv, gotBoot)
	}

	// 3. 在 Snapshot 与 DoGuardedWrite 之间发生 0 -> 1 外部连接切换至 srv-B：
	// WriteAllowed 会先做一次 Snapshot，随后 handler 的 Snapshot 读到 epoch=0 的 srv-A，
	// 再在 DoGuardedWrite 发送前切换为 epoch=1 的 srv-B；ExternalSavedCredentialGate 锁内必须拒绝，
	// 返回 409，且向 srv-B 发 0 条请求！
	var capCalls atomic.Int32
	srvA2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-oauth-A")
		if r.URL.Path == cpaext.CapabilitiesPath {
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-oauth-A",
				IdentityPersisted: true,
				BootID:            "boot-oauth-A",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapOAuthExtensionsV1},
			})
			// 第 2 次 capabilities（对应 handler.Snapshot）返回后立即发生 0 -> 1 切换到 srv-B。
			if capCalls.Add(1) == 2 {
				mu.Lock()
				curURL = "SWITCH_TO_B"
				curEpoch = 1
				mu.Unlock()
			}
			return
		}
		hitsA.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srvA2.Close()

	mu.Lock()
	curURL = srvA2.URL
	curEpoch = 0
	mu.Unlock()
	guardedSwitchRouter := &extmount.Router{OAuthHandler: NewHandler(makeAuth(cpaext.GuardedWritePolicy()))}
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/v2/extensions/oauth/sessions", strings.NewReader(`{"provider":"qoder-cn"}`))
	req2.Header.Set(cpaext.HeaderClientSession, "tab-switch")
	guardedSwitchRouter.ServeSubpath(w2, req2, "oauth/sessions", true)
	if w2.Code != http.StatusConflict {
		t.Fatalf("mid-flight 0->1 external switch on OAuth write = %d %s, want 409", w2.Code, w2.Body.String())
	}
	if hitsB.Load() != 0 {
		t.Fatalf("OAuth write leaked %d requests to switched external instance B, want 0", hitsB.Load())
	}
}
