package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/config"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/domain/bootstrap"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/httpapi"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	extquotarepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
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

	// 2. After Wave 1 + Wave 2 + Wave 3 migration, both fresh and upgrade_canonical paths serve capabilities, routing/targets, and codex routes.
	if err := sqliterepo.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqliterepo.MigrateExtCPAWave2(db); err != nil {
		t.Fatalf("MigrateExtCPAWave2: %v", err)
	}
	if err := sqliterepo.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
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
	if err := sqliterepo.MigrateExtCPAWave3(stUpg.SQLDB()); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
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

func TestStage4_ExtMountWiringTrialHoldAndWave3Mismatch(t *testing.T) {
	ctx := context.Background()

	// 1. During Trial Hold / startup write freeze: zero DDL executed and readiness stays false.
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()
	repo := extquotarepo.New(db)
	fenceRestored := false
	lifecycle := &extSchemaLifecycle{
		db:        db,
		quotaRepo: repo,
		onFenceRestore: func(context.Context) error {
			fenceRestored = true
			return nil
		},
	}

	middleware.EngageProcessTrialHold()
	ready, err := lifecycle.EnsureReady(ctx)
	if err != nil || ready {
		middleware.ReleaseProcessTrialHold()
		t.Fatalf("EnsureReady during Trial Hold = (%v, %v), want (false, nil)", ready, err)
	}
	var tableCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 'ext_cpa_%'`).Scan(&tableCount); err != nil {
		middleware.ReleaseProcessTrialHold()
		t.Fatal(err)
	}
	if tableCount != 0 || fenceRestored {
		middleware.ReleaseProcessTrialHold()
		t.Fatalf("expected 0 ext_cpa tables and no fence restore during Trial Hold; got tables=%d restored=%v", tableCount, fenceRestored)
	}
	middleware.ReleaseProcessTrialHold()

	// 2. After unfreeze: serial migration creates Wave 1/2/3, resets repo cache, and restores fence state.
	ready, err = lifecycle.EnsureReady(ctx)
	if err != nil || !ready {
		t.Fatalf("EnsureReady after unfreeze = (%v, %v), want (true, nil)", ready, err)
	}
	if !fenceRestored {
		t.Fatal("expected fence state restore to execute before reporting ready")
	}
	if w3, wErr := sqliterepo.IsExtCPAWave3SchemaReady(ctx, db); wErr != nil || !w3 {
		t.Fatalf("expected Wave 3 schema ready after unfreeze, got (%v, %v)", w3, wErr)
	}

	// 3. Wave 3 checksum mismatch keeps lifecycle read-only and never overwrites the mismatched marker.
	dbMismatch, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dbMismatch.Close() }()
	if err := sqliterepo.MigrateExtCPAWave1(dbMismatch); err != nil {
		t.Fatal(err)
	}
	if err := sqliterepo.MigrateExtCPAWave2(dbMismatch); err != nil {
		t.Fatal(err)
	}
	if err := sqliterepo.MigrateExtCPAWave3(dbMismatch); err != nil {
		t.Fatal(err)
	}
	if _, err := dbMismatch.Exec(`UPDATE ext_cpa_schema_migrations SET checksum = 'bad_checksum' WHERE version = 3`); err != nil {
		t.Fatal(err)
	}
	mismatchRestored := false
	mismatchLifecycle := &extSchemaLifecycle{
		db:        dbMismatch,
		quotaRepo: extquotarepo.New(dbMismatch),
		onFenceRestore: func(context.Context) error {
			mismatchRestored = true
			return nil
		},
	}
	ready, err = mismatchLifecycle.EnsureReady(ctx)
	if ready || !errors.Is(err, sqliterepo.ErrExtCPASchemaMismatch) {
		t.Fatalf("expected (false, ErrExtCPASchemaMismatch), got (%v, %v)", ready, err)
	}
	if mismatchRestored {
		t.Fatal("fence restore/polling must not proceed on Wave 3 checksum mismatch")
	}
	var gotChecksum string
	if err := dbMismatch.QueryRow(`SELECT checksum FROM ext_cpa_schema_migrations WHERE version = 3`).Scan(&gotChecksum); err != nil {
		t.Fatal(err)
	}
	if gotChecksum != "bad_checksum" {
		t.Fatalf("checksum must remain untouched on mismatch, got %q", gotChecksum)
	}
}

func TestStage4_RestoreLocalFencesScopesToUnresolvedCurrentIdentity(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()
	if err := sqliterepo.MigrateExtCPAWave1(db); err != nil {
		t.Fatal(err)
	}
	if err := sqliterepo.MigrateExtCPAWave2(db); err != nil {
		t.Fatal(err)
	}
	if err := sqliterepo.MigrateExtCPAWave3(db); err != nil {
		t.Fatal(err)
	}

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(cpaext.HeaderServerID, "srv-cur")
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-cur",
				IdentityPersisted: true,
				BootID:            "boot-cur",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
		case "/v8/management/extensions/writer/claim":
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID:    "srv-cur",
				BootID:      "boot-cur",
				WriterID:    "cpamp-test",
				WriterEpoch: 10,
				TTLSeconds:  300,
				ExpiresAtMS: 9_999_999_999_999,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	// Seed:
	// 1. Historical CONFIRMED revoke_all=1 on current identity -> must NOT fence.
	// 2. PENDING revoke_all=1 on old boot_id -> must NOT fence.
	// 3. PENDING revoke_all=1 on different connection_epoch -> must NOT fence.
	// 4. PENDING scoped fence on different server_id -> must NOT fence.
	// 5. PENDING scoped fence on exact current identity (deepseek/provider/p-fenced) -> MUST fence.
	seed := []struct {
		opID, inst, conn, srv, boot, src, tk, tid, state string
		connEpoch, revokeAll                             int
	}{
		{"op-confirmed-all", "inst-cur", "conn-cur", "srv-cur", "boot-cur", "", "", "", extquotarepo.FenceOpStateConfirmed, 2, 1},
		{"op-old-boot-all", "inst-cur", "conn-cur", "srv-cur", "boot-old", "", "", "", extquotarepo.FenceOpStatePending, 2, 1},
		{"op-old-epoch-all", "inst-cur", "conn-cur", "srv-cur", "boot-cur", "", "", "", extquotarepo.FenceOpStatePending, 1, 1},
		{"op-other-srv", "inst-cur", "conn-cur", "srv-other", "boot-cur", "openai", "provider", "p-ok", extquotarepo.FenceOpStatePending, 2, 0},
		{"op-cur-scoped", "inst-cur", "conn-cur", "srv-cur", "boot-cur", "deepseek", "provider", "p-fenced", extquotarepo.FenceOpStatePending, 2, 0},
	}
	for _, s := range seed {
		if _, err := db.Exec(`INSERT INTO ext_cpa_fence_ops (
			op_id, installation_id, connection_id, connection_epoch, server_id, boot_id,
			writer_id, fence_through, control_rev, source, target_kind, target_id,
			revoke_all, state, updated_at_ms, last_code
		) VALUES (?, ?, ?, ?, ?, ?, 'w1', 5, 1, ?, ?, ?, ?, ?, 1000, '')`,
			s.opID, s.inst, s.conn, s.connEpoch, s.srv, s.boot,
			s.src, s.tk, s.tid, s.revokeAll, s.state,
		); err != nil {
			t.Fatal(err)
		}
	}

	authority := cpaext.NewStaticManagedAuthority("inst-cur", "conn-cur", cpaSrv.URL, "secret", 2, cpaSrv.Client()).
		WithWritePolicy(cpaext.AllGuardedWritePolicy())
	repo := extquotarepo.New(db)
	outbox := providerquota.NewLeaseOutboxWorker(authority, repo, "cpamp-test")
	if err := restoreLocalFencesFromDB(ctx, authority, repo, outbox); err != nil {
		t.Fatalf("restoreLocalFencesFromDB: %v", err)
	}
	snap, err := authority.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	// Exact current unresolved scoped op MUST block EnqueuePut with ErrScopeFenced.
	if _, _, err := outbox.EnqueuePut(ctx, snap, providerquota.LeasePutInput{
		InstallationID:  "inst-cur",
		ConnectionID:    "conn-cur",
		ServerID:        "srv-cur",
		BootID:          "boot-cur",
		ConnectionEpoch: 2,
		TargetKind:      "provider",
		TargetID:        "p-fenced",
		BindingRev:      "rev-1",
		Source:          "deepseek",
		Action:          "cooldown",
		PollIntervalSec: 60,
	}); !errors.Is(err, providerquota.ErrScopeFenced) {
		t.Fatalf("expected ErrScopeFenced for current unresolved scoped op, got %v", err)
	}

	// Unrelated target MUST NOT be blocked by confirmed/old-boot/old-epoch/other-server ops.
	if _, _, err := outbox.EnqueuePut(ctx, snap, providerquota.LeasePutInput{
		InstallationID:  "inst-cur",
		ConnectionID:    "conn-cur",
		ServerID:        "srv-cur",
		BootID:          "boot-cur",
		ConnectionEpoch: 2,
		TargetKind:      "provider",
		TargetID:        "p-ok",
		BindingRev:      "rev-1",
		Source:          "openai",
		Action:          "cooldown",
		PollIntervalSec: 60,
	}); errors.Is(err, providerquota.ErrScopeFenced) {
		t.Fatalf("unrelated target must NOT be fenced by historical confirmed or mismatched ops, got %v", err)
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
