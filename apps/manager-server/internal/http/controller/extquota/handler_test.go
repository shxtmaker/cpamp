package extquota

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	repoext "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
	_ "modernc.org/sqlite"
)

func TestControllerTrialHoldUninitializedReturnsHTTP200NoSQL500(t *testing.T) {
	// 打开全新未建表的内存库 + 开启 60s Trial Hold 写冻结。
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	middleware.EngageProcessStartupWriteFreeze()
	defer middleware.ReleaseProcessStartupWriteFreeze()

	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1 under freeze: %v", err)
	}

	repo := repoext.New(db)
	vault, _ := providerquota.NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
	svc := providerquota.NewService(nil, repo, vault, providerquota.ServiceOptions{})
	h := NewHandler(nil, repo, svc)
	rt := &extmount.Router{QuotaHandler: h}

	// 全部只读接口（含 GET/POST /quotas/query、/capabilities、/leases、/quotas/config、/quotas/secrets）
	// 必须返回 HTTP 200 + status="trial_hold_uninitialized" 空数据，严禁 SQL 500。
	readCases := []struct {
		method  string
		subpath string
		body    string
	}{
		{http.MethodGet, "capabilities", ""},
		{http.MethodGet, "quotas/query", ""},
		{http.MethodPost, "quotas/query", `{"targets":[{"target_kind":"provider","target_id":"p1"}]}`},
		{http.MethodGet, "quotas/config", ""},
		{http.MethodGet, "quotas/secrets", ""},
		{http.MethodGet, "leases", ""},
	}
	for _, tc := range readCases {
		req := httptest.NewRequest(tc.method, "/api/v2/extensions/"+tc.subpath, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		rt.ServeSubpath(rec, req, tc.subpath, true)

		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status = %d, want 200; body=%s", tc.method, tc.subpath, rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s %s invalid JSON: %v", tc.method, tc.subpath, err)
		}
		if body["status"] != cpaext.TrialHoldUninitializedStatus {
			t.Fatalf("%s %s status field = %v, want %q", tc.method, tc.subpath, body["status"], cpaext.TrialHoldUninitializedStatus)
		}
	}

	// 全部写入接口在 Trial Hold 期间返回 HTTP 503。
	writeCases := []struct {
		method  string
		subpath string
		body    string
	}{
		{http.MethodPut, "quotas/config", `{"target_kind":"provider","target_id":"p1","source":"deepseek"}`},
		{http.MethodPost, "quotas/refresh", `{"target_kind":"provider","target_id":"p1","source":"deepseek"}`},
		{http.MethodPut, "quotas/secrets", `{"target_id":"p1","source":"openrouter-account","secret":"sk-123"}`},
		{http.MethodPost, "leases/fence", `{"revoke_all":true}`},
	}
	for _, tc := range writeCases {
		req := httptest.NewRequest(tc.method, "/api/v2/extensions/"+tc.subpath, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		rt.ServeSubpath(rec, req, tc.subpath, true)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s under freeze status = %d, want 503; body=%s", tc.method, tc.subpath, rec.Code, rec.Body.String())
		}
	}
}

func TestControllerCapabilitiesFlatContractSecretsMaskingAndFullFlow(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-live-1")
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-live-1",
				IdentityPersisted: true,
				BootID:            "boot-live-1",
				ContractVersion:   "v1",
				AppliedRev:        9,
				Capabilities:      []string{cpaext.CapGroupRoutingV1, cpaext.CapRuntimeLeaseV1, cpaext.CapQuotaReadV1, cpaext.CapKeyHeadersV1},
			})
		case "/v8/management/routing/targets":
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID:   "srv-live-1",
				BootID:     "boot-live-1",
				AppliedRev: 9,
				Targets: []cpaext.RoutingTargetDTO{
					{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-p-ds-v9", Available: true},
				},
			})
		case "/v8/management/extensions/quota-read":
			rem := "128.50"
			_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
				JobID:            "j1",
				Status:           "ok",
				ServerID:         "srv-live-1",
				BootID:           "boot-live-1",
				Source:           providerquota.SourceDeepSeek,
				TargetKind:       "provider",
				TargetID:         "p-ds",
				BindingRev:       "rev-p-ds-v9",
				ObservedAtUnixMS: now.UnixMilli(),
				Complete:         true,
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "balance.CNY", Kind: providerquota.KindBalance, Pool: providerquota.PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem, Status: providerquota.MetricStatusNormal},
				},
			})
		case "/v8/management/routing/runtime-overrides":
			_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideListResponseDTO{
				ServerID: "srv-live-1", BootID: "boot-live-1", WriterEpoch: 2, FencedEpoch: 0, Slots: []cpaext.RuntimeOverrideSlotDTO{},
			})
		case "/v8/management/extensions/writer/fence":
			_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
				ServerID:       "srv-live-1",
				BootID:         "boot-live-1",
				FencedEpoch:    3,
				RevokedSlots:   0,
				FencedAtUnixMS: now.UnixMilli(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	repo := repoext.New(db)
	vault, _ := providerquota.NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "mgmt-secret", 2, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	svc := providerquota.NewService(auth, repo, vault, providerquota.ServiceOptions{
		HTTPClient: cpaSrv.Client(),
		NowFunc:    func() time.Time { return now },
	})
	h := NewHandler(auth, repo, svc)
	rt := &extmount.Router{QuotaHandler: h}

	// 1. GET /capabilities：核验顶层扁平结构与 apps/web/src/types/extensions.ts 对齐。
	reqCap := httptest.NewRequest(http.MethodGet, "/api/v2/extensions/capabilities", nil)
	recCap := httptest.NewRecorder()
	rt.ServeSubpath(recCap, reqCap, "capabilities", true)
	if recCap.Code != http.StatusOK {
		t.Fatalf("GET /capabilities = %d, body=%s", recCap.Code, recCap.Body.String())
	}
	var capRaw map[string]any
	if err := json.Unmarshal(recCap.Body.Bytes(), &capRaw); err != nil {
		t.Fatalf("decode capabilities JSON: %v", err)
	}
	if capRaw["status"] != "ok" || capRaw["supported"] != true || capRaw["writable"] != true ||
		capRaw["contract_version"] != "v1" || capRaw["applied_rev"].(float64) != 9 || capRaw["server_id"] != "srv-live-1" {
		t.Fatalf("capabilities must match flat top-level extensions.ts contract, got: %v", capRaw)
	}
	if _, isSlice := capRaw["capabilities"].([]any); !isSlice {
		t.Fatalf("top-level capabilities must be a JSON string array, got: %T", capRaw["capabilities"])
	}

	// 2. PUT /quotas/secrets & GET /quotas/secrets：绝不回显明文秘密。
	secretPlain := "sk-or-management-never-echo-me-8888"
	reqSec := httptest.NewRequest(http.MethodPut, "/api/v2/extensions/quotas/secrets", bytes.NewBufferString(
		`{"target_id":"p-or","source":"openrouter-account","secret":"`+secretPlain+`"}`,
	))
	reqSec.Header.Set(cpaext.HeaderClientSession, "sess-tab-1")
	recSec := httptest.NewRecorder()
	rt.ServeSubpath(recSec, reqSec, "quotas/secrets", true)
	if recSec.Code != http.StatusOK {
		t.Fatalf("PUT /quotas/secrets = %d body=%s", recSec.Code, recSec.Body.String())
	}
	if strings.Contains(recSec.Body.String(), secretPlain) {
		t.Fatalf("PUT /quotas/secrets response leaked plaintext secret!")
	}
	var secResp map[string]any
	_ = json.Unmarshal(recSec.Body.Bytes(), &secResp)
	if secResp["has_secret"] != true || secResp["secret_updated_at_ms"].(float64) <= 0 {
		t.Fatalf("expected has_secret=true and secret_updated_at_ms, got %v", secResp)
	}

	reqSecList := httptest.NewRequest(http.MethodGet, "/api/v2/extensions/quotas/secrets", nil)
	recSecList := httptest.NewRecorder()
	rt.ServeSubpath(recSecList, reqSecList, "quotas/secrets", true)
	if recSecList.Code != http.StatusOK || strings.Contains(recSecList.Body.String(), secretPlain) {
		t.Fatalf("GET /quotas/secrets failed or leaked plaintext: code=%d body=%s", recSecList.Code, recSecList.Body.String())
	}

	// 3. PUT /quotas/config + 校验拒绝 extra_config["test_origin"] 注入 + POST /quotas/refresh + 5s 节流返回 429 + POST /quotas/query。
	reqBadCfg := httptest.NewRequest(http.MethodPut, "/api/v2/extensions/quotas/config", bytes.NewBufferString(
		`{"target_kind":"provider","target_id":"p-or","source":"openrouter-account","enabled":true,"poll_interval_sec":300,"auto_action":"none","extra_config":{"test_origin":"http://169.254.169.254"}}`,
	))
	recBadCfg := httptest.NewRecorder()
	rt.ServeSubpath(recBadCfg, reqBadCfg, "quotas/config", true)
	if recBadCfg.Code != http.StatusUnprocessableEntity {
		t.Fatalf("PUT /quotas/config with test_origin must be rejected with 422, got %d body=%s", recBadCfg.Code, recBadCfg.Body.String())
	}

	reqCfg := httptest.NewRequest(http.MethodPut, "/api/v2/extensions/quotas/config", bytes.NewBufferString(
		`{"target_kind":"provider","target_id":"p-ds","source":"deepseek","enabled":true,"poll_interval_sec":300,"auto_action":"none"}`,
	))
	recCfg := httptest.NewRecorder()
	rt.ServeSubpath(recCfg, reqCfg, "quotas/config", true)
	if recCfg.Code != http.StatusOK {
		t.Fatalf("PUT /quotas/config = %d body=%s", recCfg.Code, recCfg.Body.String())
	}

	reqRef1 := httptest.NewRequest(http.MethodPost, "/api/v2/extensions/quotas/refresh", bytes.NewBufferString(
		`{"target_kind":"provider","target_id":"p-ds","source":"deepseek"}`,
	))
	recRef1 := httptest.NewRecorder()
	rt.ServeSubpath(recRef1, reqRef1, "quotas/refresh", true)
	if recRef1.Code != http.StatusOK || !strings.Contains(recRef1.Body.String(), "128.50") {
		t.Fatalf("POST /quotas/refresh(1) = %d body=%s", recRef1.Code, recRef1.Body.String())
	}

	// 立即二次手动刷新命中 5s 节流 -> HTTP 429 + Retry-After。
	reqRef2 := httptest.NewRequest(http.MethodPost, "/api/v2/extensions/quotas/refresh", bytes.NewBufferString(
		`{"target_kind":"provider","target_id":"p-ds","source":"deepseek"}`,
	))
	recRef2 := httptest.NewRecorder()
	rt.ServeSubpath(recRef2, reqRef2, "quotas/refresh", true)
	if recRef2.Code != http.StatusTooManyRequests || recRef2.Header().Get("Retry-After") == "" {
		t.Fatalf("POST /quotas/refresh(2 within 5s) = %d Retry-After=%q", recRef2.Code, recRef2.Header().Get("Retry-After"))
	}

	// 批量查询 /quotas/query。
	reqQ := httptest.NewRequest(http.MethodPost, "/api/v2/extensions/quotas/query", bytes.NewBufferString(
		`{"targets":[{"target_kind":"provider","target_id":"p-ds"}]}`,
	))
	recQ := httptest.NewRecorder()
	rt.ServeSubpath(recQ, reqQ, "quotas/query", true)
	if recQ.Code != http.StatusOK {
		t.Fatalf("POST /quotas/query = %d body=%s", recQ.Code, recQ.Body.String())
	}
	var qResp QuotaQueryResponse
	_ = json.Unmarshal(recQ.Body.Bytes(), &qResp)
	if qResp.Status != "ok" || len(qResp.Items) != 1 || qResp.Items[0].CompactSummary != "¥ 128.50" {
		t.Fatalf("unexpected POST /quotas/query response: %+v", qResp)
	}

	// 4. GET /leases 与 POST /leases/fence。
	reqLeases := httptest.NewRequest(http.MethodGet, "/api/v2/extensions/leases", nil)
	recLeases := httptest.NewRecorder()
	rt.ServeSubpath(recLeases, reqLeases, "leases", true)
	if recLeases.Code != http.StatusOK {
		t.Fatalf("GET /leases = %d body=%s", recLeases.Code, recLeases.Body.String())
	}

	reqFence := httptest.NewRequest(http.MethodPost, "/api/v2/extensions/leases/fence", bytes.NewBufferString(`{"revoke_all":true,"reason":"manual_stop"}`))
	recFence := httptest.NewRecorder()
	rt.ServeSubpath(recFence, reqFence, "leases/fence", true)
	if recFence.Code != http.StatusOK || !strings.Contains(recFence.Body.String(), `"fenced"`) {
		t.Fatalf("POST /leases/fence = %d body=%s", recFence.Code, recFence.Body.String())
	}

	// 确认审计日志不留存任何明文凭据。
	evts, err := repo.ListAuditEvents(context.Background(), "srv-live-1", 20)
	if err != nil || len(evts) == 0 {
		t.Fatalf("ListAuditEvents = (%d, %v)", len(evts), err)
	}
	for _, ev := range evts {
		if strings.Contains(ev.DetailJSON, secretPlain) {
			t.Fatalf("audit event leaked plaintext secret: %+v", ev)
		}
	}
}

func TestControllerQuotasConfigF09ReplacementMultiRowAndFencePending(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	failFence := false
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-f09")
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-f09", IdentityPersisted: true, BootID: "boot-f09", ContractVersion: "v1",
				Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
			})
		case "/v8/management/routing/runtime-overrides":
			_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideListResponseDTO{
				ServerID: "srv-f09", BootID: "boot-f09", WriterEpoch: 3, FencedEpoch: 0, Slots: []cpaext.RuntimeOverrideSlotDTO{},
			})
		case "/v8/management/extensions/writer/fence":
			if failFence {
				http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
				ServerID: "srv-f09", BootID: "boot-f09", FencedEpoch: 4, RevokedSlots: 1, FencedAtUnixMS: now.UnixMilli(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	repo := repoext.New(db)
	vault, _ := providerquota.NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "mgmt-secret", 2, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	svc := providerquota.NewService(auth, repo, vault, providerquota.ServiceOptions{
		HTTPClient: cpaSrv.Client(),
		NowFunc:    func() time.Time { return now },
	})
	h := NewHandler(auth, repo, svc)
	rt := &extmount.Router{QuotaHandler: h}

	putConfig := func(body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/v2/extensions/quotas/config", bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		rt.ServeSubpath(rec, req, "quotas/config", true)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// Create two legacy sources on p-ds and one config on p-other.
	if code, _ := putConfig(`{"target_kind":"provider","target_id":"p-ds","source":"deepseek","enabled":true,"poll_interval_sec":60,"auto_action":"cooldown"}`); code != http.StatusOK {
		t.Fatalf("PUT deepseek status = %d", code)
	}
	if code, _ := putConfig(`{"target_kind":"provider","target_id":"p-ds","source":"openrouter","enabled":true,"poll_interval_sec":60,"auto_action":"cooldown"}`); code != http.StatusOK {
		t.Fatalf("PUT openrouter status = %d", code)
	}
	if code, _ := putConfig(`{"target_kind":"provider","target_id":"p-other","source":"moonshot","enabled":true,"poll_interval_sec":60,"auto_action":"none"}`); code != http.StatusOK {
		t.Fatalf("PUT p-other status = %d", code)
	}

	// GET with target_kind & target_id returns ALL rows for p-ds (2 rows) and excludes p-other.
	reqGetTarget := httptest.NewRequest(http.MethodGet, "/api/v2/extensions/quotas/config?target_kind=provider&target_id=p-ds", nil)
	recGetTarget := httptest.NewRecorder()
	rt.ServeSubpath(recGetTarget, reqGetTarget, "quotas/config", true)
	if recGetTarget.Code != http.StatusOK {
		t.Fatalf("GET /quotas/config?target = %d body=%s", recGetTarget.Code, recGetTarget.Body.String())
	}
	var targetResp struct {
		Status string                              `json:"status"`
		Items  []providerquota.ProviderQuotaConfig `json:"items"`
	}
	if err := json.Unmarshal(recGetTarget.Body.Bytes(), &targetResp); err != nil {
		t.Fatalf("decode target GET: %v", err)
	}
	if targetResp.Status != "ok" || len(targetResp.Items) != 2 {
		t.Fatalf("expected 2 rows for p-ds, got %+v", targetResp)
	}
	for _, item := range targetResp.Items {
		if item.TargetID != "p-ds" || item.ScopeKey == "" || item.PolicyRev == 0 {
			t.Fatalf("unexpected target config row: %+v", item)
		}
	}

	// PUT replacing previous_source="deepseek" with source="disabled" (even with enabled=true, auto_action="cooldown"):
	// normalizes disabled row, disables deepseek row, fences deepseek, returns fence_pending=false + disabled_configs.
	code, resp := putConfig(`{"target_kind":"provider","target_id":"p-ds","source":"disabled","previous_source":"deepseek","previous_scope_key":"__global__","enabled":true,"poll_interval_sec":60,"auto_action":"cooldown"}`)
	if code != http.StatusOK {
		t.Fatalf("PUT disable replace status = %d resp=%v", code, resp)
	}
	cfgMap := resp["config"].(map[string]any)
	if cfgMap["source"] != "disabled" || cfgMap["enabled"] != false || cfgMap["auto_action"] != "none" {
		t.Fatalf("disabled config not normalized: %v", cfgMap)
	}
	if resp["fence_pending"] != false {
		t.Fatalf("expected fence_pending=false when CPA fence succeeded, got %v", resp["fence_pending"])
	}
	disabledList, ok := resp["disabled_configs"].([]any)
	if !ok || len(disabledList) != 1 {
		t.Fatalf("expected 1 disabled_configs entry, got %v", resp["disabled_configs"])
	}

	// Now disable remaining openrouter row while CPA writer/fence returns 503 -> fence_pending=true.
	failFence = true
	code2, resp2 := putConfig(`{"target_kind":"provider","target_id":"p-ds","source":"openrouter","scope_key":"__global__","enabled":false,"poll_interval_sec":60,"auto_action":"none"}`)
	if code2 != http.StatusOK {
		t.Fatalf("PUT disable openrouter under 503 status = %d resp=%v", code2, resp2)
	}
	if resp2["fence_pending"] != true {
		t.Fatalf("expected fence_pending=true when CPA fence returned 503, got %v", resp2)
	}
	fenceMap, _ := resp2["fence"].(map[string]any)
	if fenceMap["pending_reconcile"] != true || fenceMap["reconcile_status"] != "pending_reconcile" {
		t.Fatalf("expected fence.pending_reconcile=true, got %v", fenceMap)
	}
}

func TestControllerStagedSecretAndF15ClearAndF10BindingUnverified(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-w23")
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-w23", IdentityPersisted: true, BootID: "boot-w23", ContractVersion: "v1",
				Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
			})
		case "/v8/management/routing/targets":
			// Return empty targets list so manual refresh returns binding_unverified.
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-w23", BootID: "boot-w23", AppliedRev: 1, Targets: []cpaext.RoutingTargetDTO{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	repo := repoext.New(db)
	vault, _ := providerquota.NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "mgmt-secret", 2, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	svc := providerquota.NewService(auth, repo, vault, providerquota.ServiceOptions{
		HTTPClient: cpaSrv.Client(),
		NowFunc:    func() time.Time { return now },
	})
	h := NewHandler(auth, repo, svc)
	rt := &extmount.Router{QuotaHandler: h}

	// 1. S08: PUT /quotas/secrets with staged=true generates a fresh sec_staged_* ref without overwriting live ref.
	reqLive := httptest.NewRequest(http.MethodPut, "/api/v2/extensions/quotas/secrets", bytes.NewBufferString(
		`{"target_id":"p-od","source":"opendesign","secret":"live-cookie-1"}`,
	))
	recLive := httptest.NewRecorder()
	rt.ServeSubpath(recLive, reqLive, "quotas/secrets", true)
	if recLive.Code != http.StatusOK {
		t.Fatalf("PUT live secret = %d body=%s", recLive.Code, recLive.Body.String())
	}
	var liveResp map[string]any
	_ = json.Unmarshal(recLive.Body.Bytes(), &liveResp)
	liveRef := liveResp["secret_ref_id"].(string)

	reqStaged := httptest.NewRequest(http.MethodPut, "/api/v2/extensions/quotas/secrets", bytes.NewBufferString(
		`{"target_id":"p-od","source":"opendesign","secret":"staged-cookie-2","staged":true}`,
	))
	recStaged := httptest.NewRecorder()
	rt.ServeSubpath(recStaged, reqStaged, "quotas/secrets", true)
	if recStaged.Code != http.StatusOK || strings.Contains(recStaged.Body.String(), "staged-cookie-2") {
		t.Fatalf("PUT staged secret failed or leaked: %d body=%s", recStaged.Code, recStaged.Body.String())
	}
	var stagedResp map[string]any
	_ = json.Unmarshal(recStaged.Body.Bytes(), &stagedResp)
	stagedRef := stagedResp["secret_ref_id"].(string)
	if !strings.HasPrefix(stagedRef, "sec_staged_") || stagedRef == liveRef {
		t.Fatalf("expected distinct sec_staged_* ref, got staged=%q live=%q", stagedRef, liveRef)
	}
	if plain, err := vault.ResolvePlaintext(context.Background(), liveRef, "srv-w23", providerquota.SourceOpenDesign); err != nil || plain != "live-cookie-1" {
		t.Fatalf("live secret overwritten by staged secret! got (%q, %v)", plain, err)
	}

	// 2. F15: PUT /quotas/config with empty account_id clears shadow extra_config.account_id while keeping unknown keys.
	reqSet := httptest.NewRequest(http.MethodPut, "/api/v2/extensions/quotas/config", bytes.NewBufferString(
		`{"target_kind":"provider","target_id":"p-na","source":"newapi-user","enabled":false,"poll_interval_sec":60,"auto_action":"none","account_id":"uid-9","extra_config":{"keep":"v1"}}`,
	))
	recSet := httptest.NewRecorder()
	rt.ServeSubpath(recSet, reqSet, "quotas/config", true)
	if recSet.Code != http.StatusOK {
		t.Fatalf("PUT set config = %d body=%s", recSet.Code, recSet.Body.String())
	}
	reqClear := httptest.NewRequest(http.MethodPut, "/api/v2/extensions/quotas/config", bytes.NewBufferString(
		`{"target_kind":"provider","target_id":"p-na","source":"newapi-user","enabled":false,"poll_interval_sec":60,"auto_action":"none","account_id":"","extra_config":{"account_id":"uid-9","keep":"v1"}}`,
	))
	recClear := httptest.NewRecorder()
	rt.ServeSubpath(recClear, reqClear, "quotas/config", true)
	if recClear.Code != http.StatusOK {
		t.Fatalf("PUT clear config = %d body=%s", recClear.Code, recClear.Body.String())
	}
	var clearResp struct {
		Config providerquota.ProviderQuotaConfig `json:"config"`
	}
	_ = json.Unmarshal(recClear.Body.Bytes(), &clearResp)
	if clearResp.Config.AccountID != "" || clearResp.Config.ExtraConfig["account_id"] != nil || clearResp.Config.ExtraConfig["keep"] != "v1" {
		t.Fatalf("F15 clear response mismatch: %+v", clearResp.Config)
	}

	// 3. F10: POST /quotas/refresh for missing catalog target returns HTTP 200 with item.status="binding_unverified".
	reqRef := httptest.NewRequest(http.MethodPost, "/api/v2/extensions/quotas/refresh", bytes.NewBufferString(
		`{"target_kind":"provider","target_id":"p-missing","source":"deepseek"}`,
	))
	recRef := httptest.NewRecorder()
	rt.ServeSubpath(recRef, reqRef, "quotas/refresh", true)
	if recRef.Code != http.StatusOK {
		t.Fatalf("POST /quotas/refresh(missing target) = %d body=%s", recRef.Code, recRef.Body.String())
	}
	var refResp struct {
		Status string                              `json:"status"`
		Item   providerquota.ProviderQuotaSnapshot `json:"item"`
	}
	_ = json.Unmarshal(recRef.Body.Bytes(), &refResp)
	if refResp.Status != "ok" || refResp.Item.Status != providerquota.SnapshotStatusBindingUnverified || refResp.Item.ErrorCode != "binding_unverified" {
		t.Fatalf("expected binding_unverified refresh item, got %+v", refResp)
	}
}

func TestControllerCapabilitiesAllowedActionsObserveGuardedFreezeAndPendingReconcile(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}

	curNow := time.Date(2026, 12, 31, 8, 30, 0, 0, time.UTC)
	persisted := true
	capsList := []string{
		cpaext.CapGroupRoutingV1, cpaext.CapGroupBindingGuardV1,
		cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1,
		cpaext.CapQuotaReadV1,
		cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1,
	}

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-cap-s2")
		if r.URL.Path == cpaext.CapabilitiesPath {
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-cap-s2",
				IdentityPersisted: persisted,
				BootID:            "boot-cap-s2",
				ContractVersion:   "v1",
				AppliedRev:        12,
				Capabilities:      capsList,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer cpaSrv.Close()

	repo := repoext.New(db)
	vault, _ := providerquota.NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

	// 写入 1 条 pending_reconcile 控制行 + 1 条 pending outbox，验证 pending_reconcile_count == 2。
	if err := repo.UpsertControlEpoch(context.Background(), repoext.ControlEpoch{
		InstallationID:  "inst-cap",
		ConnectionID:    "conn-cap",
		ServerID:        "srv-cap-s2",
		BootID:          "boot-cap-s2",
		ConnectionEpoch: 4,
		ReconcileStatus: repoext.ReconcileStatusPendingReconcile,
		UpdatedAtMS:     curNow.UnixMilli(),
	}); err != nil {
		t.Fatalf("seed pending_reconcile control epoch: %v", err)
	}
	if _, _, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(context.Background(), repoext.LeaseSlotRecord{
		ServerID: "srv-cap-s2", SlotID: "slot-pending-1", BootID: "boot-cap-s2",
		TargetKind: "provider", TargetID: "p1", BindingRev: "rev-1",
		Source: providerquota.SourceDeepSeek, Reason: "exhausted", ConstraintID: "balance.CNY",
		Action: providerquota.AutoActionCooldown, DesiredState: repoext.LeaseStateActive,
		WriterEpoch: 1, PolicyDeadlineMS: curNow.Add(time.Hour).UnixMilli(),
	}, repoext.OutboxOpPut, func(rev uint64) (string, error) {
		return `{"revision":1}`, nil
	}, curNow.UnixMilli()); err != nil {
		t.Fatalf("seed pending outbox: %v", err)
	}

	makeAuth := func(policy cpaext.WritePolicy) *cpaext.Authority {
		return cpaext.NewAuthority(cpaext.AuthorityConfig{
			WritePolicy: policy,
			NowFunc:     func() time.Time { return curNow },
			HTTPClient:  cpaSrv.Client(),
			ResolvePosture: func(context.Context) (cpaext.PostureState, error) {
				return cpaext.PostureState{
					Mode:                 cpaext.ModeManaged,
					InstallationID:       "inst-cap",
					ConnectionID:         "conn-cap",
					ConnectionEpoch:      4,
					ProductComplete:      true,
					ManagedBaseURL:       cpaSrv.URL,
					ManagedManagementKey: "secret",
				}, nil
			},
		})
	}

	fetchCaps := func(auth *cpaext.Authority) ExtensionCapabilitiesResponse {
		t.Helper()
		svc := providerquota.NewService(auth, repo, vault, providerquota.ServiceOptions{
			HTTPClient: cpaSrv.Client(),
			NowFunc:    func() time.Time { return curNow },
		})
		rt := &extmount.Router{QuotaHandler: NewHandler(auth, repo, svc)}
		req := httptest.NewRequest(http.MethodGet, "/api/v2/extensions/capabilities", nil)
		rec := httptest.NewRecorder()
		rt.ServeSubpath(rec, req, "capabilities", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /capabilities = %d body=%s", rec.Code, rec.Body.String())
		}
		var out ExtensionCapabilitiesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode capabilities: %v", err)
		}
		return out
	}

	// 1. 默认 observe 模式：保留原始 CPA capabilities，但 allowed_actions 仅含 reconcile（零写动作），
	// 且返回 read_only_reason="write_mode_observe"、last_confirmed_at_ms 与 pending_reconcile_count=2。
	obsResp := fetchCaps(makeAuth(cpaext.DefaultWritePolicy()))
	if obsResp.WriteMode != cpaext.WriteModeObserve || obsResp.Writable || obsResp.ReadOnlyReason != cpaext.ReasonWriteModeObserve {
		t.Fatalf("observe capabilities mismatch: %+v", obsResp)
	}
	if len(obsResp.Capabilities) != 7 {
		t.Fatalf("raw CPA capabilities must be preserved, got %v", obsResp.Capabilities)
	}
	if strings.Join(obsResp.AllowedActions, ",") != "reconcile" {
		t.Fatalf("observe allowed_actions = %v, want [reconcile]", obsResp.AllowedActions)
	}
	if obsResp.LastConfirmedAtMS != curNow.UnixMilli() || obsResp.PendingReconcileCount != 2 {
		t.Fatalf("expected last_confirmed_at_ms=%d pending_reconcile_count=2, got %+v", curNow.UnixMilli(), obsResp)
	}

	// 2. guarded 模式 + 选择性白名单 (quota_auto, group_write)：仅返回允许动作 + controlled_disable + reconcile。
	guardedResp := fetchCaps(makeAuth(cpaext.GuardedWritePolicy(cpaext.ActionQuotaAuto, cpaext.ActionGroupWrite)))
	if guardedResp.WriteMode != cpaext.WriteModeGuarded || !guardedResp.Writable || guardedResp.ReadOnlyReason != "" {
		t.Fatalf("guarded capabilities mismatch: %+v", guardedResp)
	}
	if strings.Join(guardedResp.AllowedActions, ",") != "controlled_disable,group_write,quota_auto,reconcile" {
		t.Fatalf("guarded allowed_actions = %v, want [controlled_disable group_write quota_auto reconcile]", guardedResp.AllowedActions)
	}

	// 3. 写冻结 / Trial Hold 期间：writable=false、read_only_reason="trial_hold_active"、allowed_actions=[]。
	middleware.EngageProcessStartupWriteFreeze()
	frozenResp := fetchCaps(makeAuth(cpaext.AllGuardedWritePolicy()))
	middleware.ReleaseProcessStartupWriteFreeze()
	if frozenResp.Writable || frozenResp.ReadOnlyReason != cpaext.ReasonTrialHoldActive || len(frozenResp.AllowedActions) != 0 {
		t.Fatalf("frozen capabilities mismatch: %+v", frozenResp)
	}

	// 4. identity_persisted=false 时降级只读，allowed_actions 不包含任何写动作。
	persisted = false
	unpersistedResp := fetchCaps(makeAuth(cpaext.AllGuardedWritePolicy()))
	if unpersistedResp.Writable || unpersistedResp.ReadOnlyReason != cpaext.ReasonIdentityNotPersisted || strings.Join(unpersistedResp.AllowedActions, ",") != "reconcile" {
		t.Fatalf("unpersisted capabilities mismatch: %+v", unpersistedResp)
	}
}

func TestControllerCapabilitiesConnectionEpochZeroSafeIntBoundaryAndOldCPAGroupGuard(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}

	curNow := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	capsList := []string{cpaext.CapGroupRoutingV1} // old custom CPA without group_binding_guard_v1

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-cap-s5")
		if r.URL.Path == cpaext.CapabilitiesPath {
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-cap-s5",
				IdentityPersisted: true,
				BootID:            "boot-cap-s5",
				ContractVersion:   "v1",
				AppliedRev:        7,
				Capabilities:      capsList,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer cpaSrv.Close()

	repo := repoext.New(db)
	vault, _ := providerquota.NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

	fetchRaw := func(epoch uint64) map[string]any {
		t.Helper()
		auth := cpaext.NewAuthority(cpaext.AuthorityConfig{
			WritePolicy: cpaext.GuardedWritePolicy(cpaext.ActionGroupWrite),
			NowFunc:     func() time.Time { return curNow },
			HTTPClient:  cpaSrv.Client(),
			ResolvePosture: func(context.Context) (cpaext.PostureState, error) {
				return cpaext.PostureState{
					Mode:                 cpaext.ModeManaged,
					InstallationID:       "inst-cap-s5",
					ConnectionID:         "conn-cap-s5",
					ConnectionEpoch:      epoch,
					ProductComplete:      true,
					ManagedBaseURL:       cpaSrv.URL,
					ManagedManagementKey: "secret",
				}, nil
			},
		})
		svc := providerquota.NewService(auth, repo, vault, providerquota.ServiceOptions{
			HTTPClient: cpaSrv.Client(),
			NowFunc:    func() time.Time { return curNow },
		})
		rt := &extmount.Router{QuotaHandler: NewHandler(auth, repo, svc)}
		req := httptest.NewRequest(http.MethodGet, "/api/v2/extensions/capabilities", nil)
		rec := httptest.NewRecorder()
		rt.ServeSubpath(rec, req, "capabilities", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /capabilities = %d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode capabilities map: %v", err)
		}
		return out
	}

	// 1. connection_epoch == 0 MUST be present in JSON (not omitted by omitempty),
	//    and old custom CPA lacking group_binding_guard_v1 MUST NOT advertise group_write in allowed_actions.
	rawZero := fetchRaw(0)
	epochVal, hasEpoch := rawZero["connection_epoch"]
	if !hasEpoch || epochVal.(float64) != 0 || rawZero["connection_epoch_str"] != "0" || rawZero["applied_rev_str"] != "7" {
		t.Fatalf("epoch=0 capabilities response = %#v, want connection_epoch=0 connection_epoch_str=\"0\" applied_rev_str=\"7\"", rawZero)
	}
	for _, act := range rawZero["allowed_actions"].([]any) {
		if act == string(cpaext.ActionGroupWrite) {
			t.Fatalf("old CPA without group_binding_guard_v1 must not advertise group_write, got %v", rawZero["allowed_actions"])
		}
	}

	// 2. connection_epoch > Number.MAX_SAFE_INTEGER omits numeric connection_epoch and emits lossless connection_epoch_str.
	capsList = []string{cpaext.CapGroupRoutingV1, cpaext.CapGroupBindingGuardV1}
	rawBig := fetchRaw(cpaext.MaxJSSafeInteger + 1)
	if _, hasNumeric := rawBig["connection_epoch"]; hasNumeric {
		t.Fatalf("unsafe epoch > MAX_SAFE_INTEGER must omit numeric connection_epoch, got %v", rawBig["connection_epoch"])
	}
	if rawBig["connection_epoch_str"] != "9007199254740992" {
		t.Fatalf("connection_epoch_str = %v, want 9007199254740992", rawBig["connection_epoch_str"])
	}
	hasGroupWrite := false
	for _, act := range rawBig["allowed_actions"].([]any) {
		if act == string(cpaext.ActionGroupWrite) {
			hasGroupWrite = true
		}
	}
	if !hasGroupWrite {
		t.Fatalf("guarded CPA with group_binding_guard_v1 must advertise group_write, got %v", rawBig["allowed_actions"])
	}
}

func TestControllerCapabilitiesPassthroughExcludedModelsAndSubscriptionSessionHeaders(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}

	curNow := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	expectedCaps := []string{
		cpaext.CapGroupRoutingV1,
		cpaext.CapGroupBindingGuardV1,
		cpaext.CapRuntimeLeaseV1,
		cpaext.CapLeaseGuardV1,
		cpaext.CapQuotaReadV1,
		cpaext.CapDiagnosticRunV1,
		cpaext.CapDiagnosticBindingV1,
		cpaext.CapKeyHeadersV1,
		cpaext.CapOAuthExtensionsV1,
		cpaext.CapExcludedModelsOverrideV1,
		cpaext.CapSubscriptionSessionHeadersV1,
	}

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-cap-f06")
		if r.URL.Path == cpaext.CapabilitiesPath {
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-cap-f06",
				IdentityPersisted: true,
				BootID:            "boot-cap-f06",
				ContractVersion:   "v1",
				AppliedRev:        3,
				Capabilities:      expectedCaps,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer cpaSrv.Close()

	repo := repoext.New(db)
	vault, _ := providerquota.NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

	for _, tc := range []struct {
		name   string
		policy cpaext.WritePolicy
	}{
		{name: "observe", policy: cpaext.DefaultWritePolicy()},
		{name: "guarded", policy: cpaext.AllGuardedWritePolicy()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := cpaext.NewStaticManagedAuthority(
				"inst-f06",
				"conn-f06",
				cpaSrv.URL,
				"mgmt-secret",
				1,
				cpaSrv.Client(),
			).WithWritePolicy(tc.policy)
			svc := providerquota.NewService(auth, repo, vault, providerquota.ServiceOptions{
				HTTPClient: cpaSrv.Client(),
				NowFunc:    func() time.Time { return curNow },
			})
			rt := &extmount.Router{QuotaHandler: NewHandler(auth, repo, svc)}

			req := httptest.NewRequest(http.MethodGet, "/api/v2/extensions/capabilities", nil)
			rec := httptest.NewRecorder()
			rt.ServeSubpath(rec, req, "capabilities", true)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /capabilities = %d body=%s", rec.Code, rec.Body.String())
			}

			var resp ExtensionCapabilitiesResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode capabilities response: %v", err)
			}
			if resp.Status != "ok" || !resp.Supported {
				t.Fatalf("expected status=ok supported=true, got %+v", resp)
			}

			gotSet := make(map[string]bool, len(resp.Capabilities))
			for _, capKey := range resp.Capabilities {
				gotSet[capKey] = true
			}
			for _, required := range []string{
				cpaext.CapExcludedModelsOverrideV1,
				cpaext.CapSubscriptionSessionHeadersV1,
			} {
				if !gotSet[required] {
					t.Fatalf("missing passthrough capability %q in %v", required, resp.Capabilities)
				}
			}
			if len(resp.Capabilities) != len(expectedCaps) {
				t.Fatalf("capabilities count = %d (%v), want %d (%v)", len(resp.Capabilities), resp.Capabilities, len(expectedCaps), expectedCaps)
			}
		})
	}
}
