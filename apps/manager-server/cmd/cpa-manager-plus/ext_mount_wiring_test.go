package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/config"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/domain/bootstrap"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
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
