package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/config"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/domain/bootstrap"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/httpapi"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
	_ "modernc.org/sqlite"
)

func TestExtensionMountWiringRoutesQuotaRoutingAndCodexEndpoints(t *testing.T) {
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-CPA-SERVER-ID", "srv-wire-1")
		switch r.URL.Path {
		case "/v8/management/extensions/capabilities":
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-wire-1",
				IdentityPersisted: true,
				BootID:            "boot-wire-1",
				ContractVersion:   "v1",
				AppliedRev:        2,
				Capabilities: []string{
					cpaext.CapGroupRoutingV1,
					cpaext.CapRuntimeLeaseV1,
					cpaext.CapQuotaReadV1,
					cpaext.CapDiagnosticRunV1,
					cpaext.CapKeyHeadersV1,
				},
			})
		case "/v8/management/routing/targets":
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID:   "srv-wire-1",
				BootID:     "boot-wire-1",
				AppliedRev: 2,
				Targets: []cpaext.RoutingTargetDTO{
					{TargetID: "prov-1", TargetKind: "provider", Provider: "openai-compatibility", DisplayName: "Relay 1", BindingRev: "rev-1", Available: true},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open memory sqlite: %v", err)
	}
	defer db.Close()

	authority := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "mgmt-secret", 1, cpaSrv.Client())
	rt, svcs := buildExtensionRouter(db, config.Config{DataKey: "test-master-key-for-wire"}, "cpamp-test", authority, nil, nil)
	if svcs != nil {
		defer svcs.Stop()
	}

	// 1. Before Wave 1/Wave 2 tables exist (simulating 60s Trial Hold write freeze),
	// read-only endpoints must return HTTP 200 status="trial_hold_uninitialized".
	middleware.EngageProcessStartupWriteFreeze()
	func() {
		defer middleware.ReleaseProcessStartupWriteFreeze()
		freshApp := &freshApplication{extRouter: rt}

		req := httptest.NewRequest(http.MethodPost, "/cpamp/api/v2/extensions/quotas/query", strings.NewReader(`{"targets":[]}`))
		rec := httptest.NewRecorder()
		freshApp.serveExtensions(rec, req, bootstrap.FreshOperation{ProductComplete: true}, "quotas/query")
		if rec.Code != http.StatusOK {
			t.Fatalf("quotas/query during trial hold = %d (%s), want 200", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), sqliterepo.ExtCPATrialHoldUninitializedStatus) {
			t.Fatalf("expected %q in response, got %s", sqliterepo.ExtCPATrialHoldUninitializedStatus, rec.Body.String())
		}

		codexReq := httptest.NewRequest(http.MethodGet, "/cpamp/api/v2/extensions/codex/activation/settings", nil)
		codexRec := httptest.NewRecorder()
		freshApp.serveExtensions(codexRec, codexReq, bootstrap.FreshOperation{ProductComplete: true}, "codex/activation/settings")
		if codexRec.Code != http.StatusOK {
			t.Fatalf("codex/activation/settings during trial hold = %d (%s), want 200", codexRec.Code, codexRec.Body.String())
		}
		if !strings.Contains(codexRec.Body.String(), sqliterepo.ExtCPATrialHoldUninitializedStatus) {
			t.Fatalf("expected %q in codex settings response, got %s", sqliterepo.ExtCPATrialHoldUninitializedStatus, codexRec.Body.String())
		}

		probeReq := httptest.NewRequest(http.MethodGet, "/cpamp/api/v2/extensions/codex/probe/targets", nil)
		probeRec := httptest.NewRecorder()
		freshApp.serveExtensions(probeRec, probeReq, bootstrap.FreshOperation{ProductComplete: true}, "codex/probe/targets")
		if probeRec.Code != http.StatusOK {
			t.Fatalf("codex/probe/targets during trial hold = %d (%s), want 200", probeRec.Code, probeRec.Body.String())
		}
		if !strings.Contains(probeRec.Body.String(), sqliterepo.ExtCPATrialHoldUninitializedStatus) {
			t.Fatalf("expected %q in codex probe targets response, got %s", sqliterepo.ExtCPATrialHoldUninitializedStatus, probeRec.Body.String())
		}
	}()

	// 2. After Wave 1 + Wave 2 migration, both fresh and upgrade_canonical paths serve capabilities, routing/targets, and codex routes.
	if err := sqliterepo.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqliterepo.MigrateExtCPAWave2(db); err != nil {
		t.Fatalf("MigrateExtCPAWave2: %v", err)
	}

	freshApp := &freshApplication{extRouter: rt}
	capReq := httptest.NewRequest(http.MethodGet, "/cpamp/api/v2/extensions/capabilities", nil)
	capRec := httptest.NewRecorder()
	freshApp.serveExtensions(capRec, capReq, bootstrap.FreshOperation{ProductComplete: true}, "capabilities")
	if capRec.Code != http.StatusOK {
		t.Fatalf("GET capabilities = %d (%s), want 200", capRec.Code, capRec.Body.String())
	}
	var capBody map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &capBody); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	if capBody["supported"] != true || capBody["server_id"] != "srv-wire-1" {
		t.Fatalf("unexpected capabilities payload: %v", capBody)
	}

	upgradeSrv := &upgradeCanonicalServer{extRouter: rt}
	tgtReq := httptest.NewRequest(http.MethodGet, "/cpamp/api/v2/extensions/routing/targets", nil)
	tgtRec := httptest.NewRecorder()
	upgradeSrv.serveExtensions(tgtRec, tgtReq, model.UpgradeOperation{Stage: model.UpgradeStageComplete}, "routing/targets")
	if tgtRec.Code != http.StatusOK {
		t.Fatalf("GET routing/targets = %d (%s), want 200", tgtRec.Code, tgtRec.Body.String())
	}
	if !strings.Contains(tgtRec.Body.String(), "prov-1") {
		t.Fatalf("expected prov-1 in routing/targets body, got %s", tgtRec.Body.String())
	}

	probePolicyReq := httptest.NewRequest(http.MethodGet, "/cpamp/api/v2/extensions/codex/probe/settings", nil)
	probePolicyRec := httptest.NewRecorder()
	upgradeSrv.serveExtensions(probePolicyRec, probePolicyReq, model.UpgradeOperation{Stage: model.UpgradeStageComplete}, "codex/probe/settings")
	if probePolicyRec.Code != http.StatusOK {
		t.Fatalf("GET codex/probe/settings = %d (%s), want 200", probePolicyRec.Code, probePolicyRec.Body.String())
	}
	if !strings.Contains(probePolicyRec.Body.String(), `"alert_only"`) {
		t.Fatalf("expected alert_only default policy in codex/probe/settings, got %s", probePolicyRec.Body.String())
	}
}

func TestStage2_ResolveExtensionWritePolicyAndFreshUpgradeFailClosedWiring(t *testing.T) {
	// 1. 缺省/非法 CPAMP_EXT_WRITE_MODE 一律失败关闭为 observe + 空允许集。
	t.Setenv(cpaext.EnvExtWriteMode, "")
	t.Setenv(cpaext.EnvExtEnabledActions, "")
	pDefault := resolveExtensionWritePolicy(config.Config{})
	if pDefault.Mode != cpaext.WriteModeObserve || len(pDefault.EnabledActions) != 0 {
		t.Fatalf("default policy = %+v, want observe + empty", pDefault)
	}

	t.Setenv(cpaext.EnvExtWriteMode, "bogus-mode")
	t.Setenv(cpaext.EnvExtEnabledActions, "quota_auto,group_write")
	pInvalid := resolveExtensionWritePolicy(config.Config{})
	if pInvalid.Mode != cpaext.WriteModeObserve {
		t.Fatalf("invalid mode must fail-closed to observe, got %+v", pInvalid)
	}
	if ok, reason := pInvalid.AllowsAction(cpaext.ActionQuotaAuto); ok || reason != cpaext.ReasonWriteModeObserve {
		t.Fatalf("invalid mode must block quota_auto, got (%v, %q)", ok, reason)
	}

	// 2. guarded + 选择性白名单：同时验证 config.Config 与环境变量一致解析。
	t.Setenv(cpaext.EnvExtWriteMode, "guarded")
	t.Setenv(cpaext.EnvExtEnabledActions, "quota_auto, group_write, bogus_action")
	pGuarded := resolveExtensionWritePolicy(config.Config{})
	if pGuarded.Mode != cpaext.WriteModeGuarded {
		t.Fatalf("expected guarded mode, got %+v", pGuarded)
	}
	if ok, _ := pGuarded.AllowsAction(cpaext.ActionQuotaAuto); !ok {
		t.Fatal("expected quota_auto enabled")
	}
	if ok, _ := pGuarded.AllowsAction(cpaext.ActionGroupWrite); !ok {
		t.Fatal("expected group_write enabled")
	}
	if ok, _ := pGuarded.AllowsAction(cpaext.ActionProbeAuto); ok {
		t.Fatal("expected probe_auto disabled")
	}

	// 3. 验证 fresh 入口在 IsLinuxUserExternal() 模式下即使遇到托管策略也保持 fail-closed 只读且不崩溃。
	t.Setenv(cpaext.EnvExtWriteMode, "")
	t.Setenv(cpaext.EnvExtEnabledActions, "")
	ctx := context.Background()
	app := newInstallationTestApplication(t)
	if app.extServices != nil {
		defer app.extServices.Stop()
	}
	markFreshProductComplete(t, app)
	app.cfg.DeploymentProfile = config.DeploymentProfileLinuxUserExternal

	capReq := httptest.NewRequest(http.MethodGet, "/cpamp/api/v2/extensions/capabilities", nil)
	capRec := httptest.NewRecorder()
	app.serveExtensions(capRec, capReq, bootstrap.FreshOperation{ProductComplete: true}, "capabilities")
	if capRec.Code != http.StatusOK {
		t.Fatalf("linux-user-external capabilities = %d body=%s", capRec.Code, capRec.Body.String())
	}
	var capBody map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &capBody); err != nil {
		t.Fatalf("decode linux-user-external capabilities: %v", err)
	}
	if capBody["writable"] != false || capBody["write_mode"] != string(cpaext.WriteModeObserve) {
		t.Fatalf("linux-user-external must stay fail-closed read-only in observe mode, got %v", capBody)
	}

	// 4. 验证 upgrade 入口与 fresh 入口使用完全一致的写入策略解析（默认 observe，guarded 按白名单生效），
	// 且未配置的外部连接预检失败关闭（绝不回退旧代次）。
	uSrv := &upgradeCanonicalServer{
		targetMode:        model.UpgradeTargetExternal,
		sourceFingerprint: "fp-upgrade-s2",
	}
	if _, _, preErr := uSrv.precheckExternalCredential(ctx); preErr == nil {
		t.Fatal("expected uninitialized upgrade external precheck to fail closed with error")
	}

	cpaUpgradeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-CPA-SERVER-ID", "srv-upg-s2")
		if r.URL.Path == cpaext.CapabilitiesPath {
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-upg-s2",
				IdentityPersisted: true,
				BootID:            "boot-upg-s2",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapGroupRoutingV1, cpaext.CapRuntimeLeaseV1, cpaext.CapQuotaReadV1},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer cpaUpgradeSrv.Close()

	const extMgmtKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	stUpg, cfgUpg, _ := seedCompletedExternalUpgradeStore(t, "/upg-s2-console", cpaUpgradeSrv.URL)
	if err := stUpg.SaveManagerConfig(ctx, model.ManagerConfig{
		CPAConnection: model.ManagerCPAConnectionConfig{
			CPABaseURL:    cpaUpgradeSrv.URL,
			ManagementKey: extMgmtKey,
		},
	}); err != nil {
		t.Fatalf("SaveManagerConfig: %v", err)
	}
	if err := sqliterepo.MigrateExtCPAWave1(stUpg.SQLDB()); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqliterepo.MigrateExtCPAWave2(stUpg.SQLDB()); err != nil {
		t.Fatalf("MigrateExtCPAWave2: %v", err)
	}

	t.Setenv(cpaext.EnvExtWriteMode, "")
	t.Setenv(cpaext.EnvExtEnabledActions, "")
	upgCtx, upgCancel := context.WithCancel(ctx)
	defer upgCancel()
	var canonicalUpg *upgradeCanonicalServer
	upgApp := newTestUpgradeCanonicalApp(t, upgCtx, cfgUpg, stUpg, &canonicalUpg)
	_ = upgApp
	if canonicalUpg == nil {
		t.Fatal("expected canonicalUpg to be initialized")
	}

	upgCapReq := httptest.NewRequest(http.MethodGet, "/upg-s2-console/api/v2/extensions/capabilities", nil)
	upgCapRec := httptest.NewRecorder()
	canonicalUpg.serveExtensions(upgCapRec, upgCapReq, model.UpgradeOperation{Stage: model.UpgradeStageComplete}, "capabilities")
	if upgCapRec.Code != http.StatusOK {
		t.Fatalf("upgrade external capabilities = %d body=%s", upgCapRec.Code, upgCapRec.Body.String())
	}
	var upgCapBody map[string]any
	if err := json.Unmarshal(upgCapRec.Body.Bytes(), &upgCapBody); err != nil {
		t.Fatalf("decode upgrade capabilities: %v", err)
	}
	if upgCapBody["write_mode"] != string(cpaext.WriteModeObserve) || upgCapBody["writable"] != false || upgCapBody["read_only_reason"] != cpaext.ReasonWriteModeObserve {
		t.Fatalf("upgrade external default must be observe read-only, got %v", upgCapBody)
	}

	// 5. 验证 upgrade 外部连接模式下若凭据预检失败（例如连接凭据缺失/被移动），
	// ResolvePosture 必须直接 fail-closed 报错，绝不回退暴露不同源的 op.Revision！
	if err := stUpg.SaveManagerConfig(ctx, model.ManagerConfig{
		CPAConnection: model.ManagerCPAConnectionConfig{
			CPABaseURL:    "http://127.0.0.1:19999",
			ManagementKey: extMgmtKey,
		},
	}); err != nil {
		t.Fatalf("SaveManagerConfig(moved target): %v", err)
	}
	upgMovedReq := httptest.NewRequest(http.MethodGet, "/upg-s2-console/api/v2/extensions/capabilities", nil)
	upgMovedRec := httptest.NewRecorder()
	canonicalUpg.serveExtensions(upgMovedRec, upgMovedReq, model.UpgradeOperation{Stage: model.UpgradeStageComplete}, "capabilities")
	if upgMovedRec.Code != http.StatusBadGateway {
		t.Fatalf("upgrade external precheck failure must fail-closed (502), got %d body=%s", upgMovedRec.Code, upgMovedRec.Body.String())
	}
}

func newTestUpgradeCanonicalApp(
	t *testing.T,
	ctx context.Context,
	cfg config.Config,
	st *store.Store,
	out **upgradeCanonicalServer,
) *httpapi.Server {
	t.Helper()
	serverApp := httpapi.New(cfg, st, nil)
	if err := attachCompletedUpgradeRouting(ctx, cfg, st, serverApp, nil, upgradeCanonicalDependencies{
		CanonicalOut: out,
	}); err != nil {
		t.Fatalf("attachCompletedUpgradeRouting: %v", err)
	}
	return serverApp
}
