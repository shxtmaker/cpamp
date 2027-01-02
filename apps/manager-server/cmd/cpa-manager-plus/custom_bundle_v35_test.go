package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/app"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/config"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/domain/bootstrap"
	cpaupdatectrl "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/controller/cpaupdate"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	extquotarepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/adminauth"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	cpaupdateservice "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaupdate"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/freshstrategy"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
	runtimeservice "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/runtime"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
	_ "modernc.org/sqlite"
)

const (
	v35PinnedCustomDigest   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	v35PreviousPairedDigest = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	v35StaleOfficialDigest  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	v35CustomCommit         = "eee60bb774b69958a2d3c0aa85ee7980350849fa"
	v35PrevCustomCommit     = "1111111111111111111111111111111111111111"
	v35CustomVersion        = "8.1.29-custom.eee60bb774b6"
	v35PrevCustomVersion    = "8.1.28-custom.111111111111"
)

type v35MockRuntime struct {
	mu            sync.RWMutex
	status        model.RuntimeObservedStatus
	statusErr     error
	prepareCalls  atomic.Int32
	uploadCalls   atomic.Int32
	activateCalls atomic.Int32
}

func (r *v35MockRuntime) setStatus(status model.RuntimeObservedStatus, err error) {
	r.mu.Lock()
	r.status = status
	r.statusErr = err
	r.mu.Unlock()
}

func (r *v35MockRuntime) Status(context.Context) (model.RuntimeObservedStatus, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.status, r.statusErr
}

func (*v35MockRuntime) Start(context.Context, model.RuntimeMutationRequest) (model.RuntimeOperationResult, error) {
	return model.RuntimeOperationResult{}, errors.New("unexpected Start")
}

func (*v35MockRuntime) Stop(context.Context, model.RuntimeMutationRequest) (model.RuntimeOperationResult, error) {
	return model.RuntimeOperationResult{}, errors.New("unexpected Stop")
}

func (*v35MockRuntime) Restart(context.Context, model.RuntimeMutationRequest) (model.RuntimeOperationResult, error) {
	return model.RuntimeOperationResult{}, errors.New("unexpected Restart")
}

func (r *v35MockRuntime) PrepareUpdate(context.Context, model.RuntimePrepareUpdateRequest) (model.RuntimeOperationResult, error) {
	r.prepareCalls.Add(1)
	return model.RuntimeOperationResult{}, &runtimeservice.ProtocolError{
		Code:       runtimeservice.ProtocolErrorCustomBundlePairedUpgradeOnly,
		HTTPStatus: http.StatusConflict,
	}
}

func (r *v35MockRuntime) PrepareUpdateUpload(context.Context, model.RuntimePrepareUpdateRequest, io.Reader, int64) (model.RuntimeOperationResult, error) {
	r.uploadCalls.Add(1)
	return model.RuntimeOperationResult{}, &runtimeservice.ProtocolError{
		Code:       runtimeservice.ProtocolErrorCustomBundlePairedUpgradeOnly,
		HTTPStatus: http.StatusConflict,
	}
}

func (r *v35MockRuntime) ActivateUpdate(context.Context, model.RuntimeActivateUpdateRequest) (model.RuntimeOperationResult, error) {
	r.activateCalls.Add(1)
	return model.RuntimeOperationResult{}, &runtimeservice.ProtocolError{
		Code:       runtimeservice.ProtocolErrorCustomBundlePairedUpgradeOnly,
		HTTPStatus: http.StatusConflict,
	}
}

func (*v35MockRuntime) ObserveUpdateOperation(context.Context, model.RuntimeObserveUpdateOperationRequest) (model.RuntimeUpdateOperationObservation, error) {
	return model.RuntimeUpdateOperationObservation{}, errors.New("unexpected ObserveUpdateOperation")
}

type v35MemoryUpdateStore struct {
	mu   sync.Mutex
	data []byte
}

func (s *v35MemoryUpdateStore) LoadCPAUpdateCheck(context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.data...), nil
}

func (s *v35MemoryUpdateStore) SaveCPAUpdateCheck(_ context.Context, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = append([]byte(nil), data...)
	return nil
}

func writeV35CustomManifest(t *testing.T, path, version, digest, commit string) {
	t.Helper()
	raw := fmt.Sprintf(
		`{"schemaVersion":1,"engine":"cpa","version":%q,"artifactId":%q,"sourceType":"custom-pinned","sourceRepo":"https://github.com/shxtmaker/CLIProxyAPI","sourceCommit":%q,"requiredCapabilities":["lease_guard_v1","diagnostic_binding_v1","group_binding_guard_v1"]}`,
		version, digest, commit,
	)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func openV35ExtSQLite(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := sqliterepo.MigrateExtCPAWave1(db); err != nil {
		t.Fatal(err)
	}
	if err := sqliterepo.MigrateExtCPAWave2(db); err != nil {
		t.Fatal(err)
	}
	if err := sqliterepo.MigrateExtCPAWave3(db); err != nil {
		t.Fatal(err)
	}
	return db
}

func seedV35HistoricalOutboxRow(t *testing.T, db *sql.DB, serverID, bootID, slotID string, connEpoch uint64, policyRev uint64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO ext_cpa_lease_outbox (
		server_id, boot_id, slot_id, writer_epoch, revision,
		op, payload_json, status, attempts, last_error, next_retry_at_ms, acked_at_ms, updated_at_ms
	) VALUES (?, ?, ?, 3, 1, 'PUT', '{"action":"cooldown","ttl_seconds":120,"target_kind":"provider","target_id":"prov-1","binding_rev":"rev-1","source":"openai"}', 'pending', 0, '', 0, 0, 1000)`,
		serverID, bootID, slotID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ext_cpa_delivery_guards (
		server_id, boot_id, slot_id, writer_epoch, revision,
		installation_id, connection_id, connection_epoch, control_rev,
		policy_kind, policy_rev, scope_key, expected_slot_rev,
		input_kind, input_id, input_binding_rev,
		guard_state, claim_token, claim_until_ms, last_code
	) VALUES (?, ?, ?, 3, 1, 'inst-v35', 'conn-v35', ?, 1, 'quota', ?, '', 0,
		'provider', 'prov-1', 'rev-1', 'ready', NULL, NULL, '')`,
		serverID, bootID, slotID, connEpoch, policyRev,
	); err != nil {
		t.Fatal(err)
	}
}

func TestV35_Scenario1_StalePersistentVolumeBinaryForcesObserveReadOnly(t *testing.T) {
	manifestPath := filepath.Join(t.TempDir(), "cpa-artifact.json")
	writeV35CustomManifest(t, manifestPath, v35CustomVersion, v35PinnedCustomDigest, v35CustomCommit)

	t.Setenv(cpaext.EnvBundleFlavor, cpaext.BundleFlavorFullCustom)
	t.Setenv(cpaext.EnvCPAArtifactManifest, manifestPath)
	t.Setenv(cpaext.EnvExtWriteMode, string(cpaext.WriteModeGuarded))
	t.Setenv(cpaext.EnvExtEnabledActions, "quota_auto,probe_auto,auto_recover,group_write")

	var remoteWrites atomic.Int32
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(cpaext.HeaderServerID, "srv-stale-official")
		if r.URL.Path == cpaext.CapabilitiesPath && r.Method == http.MethodGet {
			// Even if the stale binary exposes capabilities, binary digest mismatch MUST lock observe.
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-stale-official",
				IdentityPersisted: true,
				BootID:            "boot-stale-1",
				ContractVersion:   "v1",
				Capabilities: []string{
					cpaext.CapGroupRoutingV1,
					cpaext.CapGroupBindingGuardV1,
					cpaext.CapRuntimeLeaseV1,
					cpaext.CapLeaseGuardV1,
					cpaext.CapQuotaReadV1,
					cpaext.CapDiagnosticRunV1,
					cpaext.CapDiagnosticBindingV1,
				},
			})
			return
		}
		remoteWrites.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer cpaSrv.Close()

	// Supervisor reports stale official CPA digest from persistent volume selection.json
	// while pinned custom manifest requires v35PinnedCustomDigest.
	mockRT := &v35MockRuntime{}
	mockRT.setStatus(model.RuntimeObservedStatus{
		Identity:                "embedded-default",
		Generation:              11,
		ProtocolVersion:         "v1",
		State:                   model.RuntimeStateReady,
		CPAObservedVersion:      "8.1.29",
		ActiveGatewayArtifact:   &model.ActiveGatewayArtifact{Engine: "cpa", ArtifactID: v35StaleOfficialDigest, Version: "8.1.29"},
		PinnedGatewayArtifactID: v35PinnedCustomDigest,
		PinnedGatewayVersion:    v35CustomVersion,
		SourceType:              model.CPASourceTypeCustomPinned,
		SourceCommit:            v35CustomCommit,
		BundleFlavor:            model.BundleFlavorFullCustom,
		Capabilities:            model.RuntimeCapabilities{model.RuntimeCapabilityStart, model.RuntimeCapabilityStop, model.RuntimeCapabilityRestart},
	}, nil)

	db := openV35ExtSQLite(t)
	seedV35HistoricalOutboxRow(t, db, "srv-stale-official", "boot-stale-1", "slot-stale-1", 1, 1)

	authority := cpaext.NewAuthority(cpaext.AuthorityConfig{
		WritePolicy:              resolveExtensionWritePolicy(config.Config{}),
		RequireConfirmedSnapshot: true,
		HTTPClient:               cpaSrv.Client(),
		SchemaReadyCheck:         func(ctx context.Context) (bool, error) { return checkAllExtCPASchemasReady(ctx, db) },
		BundleIntegrityCheck:     buildCustomBundleIntegrityChecker(mockRT.Status),
		ResolvePosture: func(context.Context) (cpaext.PostureState, error) {
			return cpaext.PostureState{
				Mode:                 cpaext.ModeManaged,
				InstallationID:       "inst-v35",
				ConnectionID:         "conn-v35",
				ConnectionEpoch:      1,
				ProductComplete:      true,
				ManagedBaseURL:       cpaSrv.URL,
				ManagedManagementKey: "mgmt-secret",
			}, nil
		},
	})

	rt, svcs := buildExtensionRouter(db, config.Config{DataKey: "v35-test-key"}, "cpamp-v35", authority, nil, nil)
	if svcs != nil {
		defer svcs.Stop()
	}

	// 1. Fresh capabilities endpoint reports effective write_mode=observe + custom_bundle_binary_mismatch + empty allowed_actions.
	freshApp := &freshApplication{extRouter: rt}
	capReq := httptest.NewRequest(http.MethodGet, "/cpamp/api/v2/extensions/capabilities", nil)
	capRec := httptest.NewRecorder()
	freshApp.serveExtensions(capRec, capReq, bootstrap.FreshOperation{ProductComplete: true}, "capabilities")
	if capRec.Code != http.StatusOK {
		t.Fatalf("GET capabilities = %d (%s)", capRec.Code, capRec.Body.String())
	}
	var capBody map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &capBody); err != nil {
		t.Fatal(err)
	}
	if capBody["write_mode"] != string(cpaext.WriteModeObserve) ||
		capBody["writable"] != false ||
		capBody["read_only_reason"] != cpaext.ReasonCustomBundleBinaryMismatch {
		t.Fatalf("stale binary must force observe read-only, got %v", capBody)
	}
	if actions, ok := capBody["allowed_actions"].([]any); !ok || len(actions) != 0 {
		t.Fatalf("stale binary must expose empty allowed_actions, got %v", capBody["allowed_actions"])
	}

	// 2. Direct guarded write is rejected with ErrWriteModeObserve.
	if _, err := cpaext.DoGuardedWrite(t.Context(), authority, cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionQuotaAuto,
		RequiredCapabilities:    []string{cpaext.CapLeaseGuardV1},
		ExpectedServerID:        "srv-stale-official",
		ExpectedBootID:          "boot-stale-1",
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(1),
		RequirePersisted:        true,
		StrictGuard:             true,
	}, cpaext.ManagementRequest{
		Method: http.MethodPut,
		Path:   "/v8/management/extensions/runtime-overrides/slot-stale-1",
		Body:   []byte(`{"action":"cooldown"}`),
	}); !errors.Is(err, cpaext.ErrWriteModeObserve) {
		t.Fatalf("DoGuardedWrite on stale binary = %v, want ErrWriteModeObserve", err)
	}

	// 3. Running outbox worker dispatches 0 historical rows and issues 0 remote writes.
	repo := extquotarepo.New(db)
	outbox := providerquota.NewLeaseOutboxWorker(authority, repo, "cpamp-v35")
	if _, err := outbox.DispatchNow(t.Context(), "srv-stale-official", "boot-stale-1"); err != nil {
		t.Fatalf("DispatchNow(stale binary) error = %v", err)
	}
	if remoteWrites.Load() != 0 {
		t.Fatalf("stale persistent volume leaked %d remote extension writes / outbox replays", remoteWrites.Load())
	}
}

func TestV35_Scenario2_StandaloneUpgradeBlockedWith409ZeroOfficialIndexFetch(t *testing.T) {
	manifestPath := filepath.Join(t.TempDir(), "cpa-artifact.json")
	writeV35CustomManifest(t, manifestPath, v35CustomVersion, v35PinnedCustomDigest, v35CustomCommit)

	t.Setenv(cpaext.EnvBundleFlavor, cpaext.BundleFlavorFullCustom)
	t.Setenv(cpaext.EnvCPAArtifactManifest, manifestPath)

	mockRT := &v35MockRuntime{}
	mockRT.setStatus(model.RuntimeObservedStatus{
		Identity:                "embedded-default",
		Generation:              11,
		ProtocolVersion:         "v1",
		State:                   model.RuntimeStateReady,
		CPAObservedVersion:      v35CustomVersion,
		ActiveGatewayArtifact:   &model.ActiveGatewayArtifact{Engine: "cpa", ArtifactID: v35PinnedCustomDigest, Version: v35CustomVersion, SourceType: model.CPASourceTypeCustomPinned, SourceCommit: v35CustomCommit},
		PinnedGatewayArtifactID: v35PinnedCustomDigest,
		PinnedGatewayVersion:    v35CustomVersion,
		SourceType:              model.CPASourceTypeCustomPinned,
		SourceCommit:            v35CustomCommit,
		BundleFlavor:            model.BundleFlavorFullCustom,
		Capabilities:            model.RuntimeCapabilities{model.RuntimeCapabilityStart, model.RuntimeCapabilityStop, model.RuntimeCapabilityRestart},
	}, nil)

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	seededDiscovery, _ := json.Marshal(cpaupdateservice.DiscoveryState{
		SchemaVersion: 1,
		LastAttemptAt: now,
		LastSuccessAt: now,
		TargetVersion: "8.2.0",
	})
	updateSvc := cpaupdateservice.New(&v35MemoryUpdateStore{data: seededDiscovery}, mockRT, model.RuntimeModeEmbedded).
		WithClock(func() time.Time { return now }).
		WithProductCompleteProbe(func(context.Context) (bool, error) { return true, nil }).
		WithCustomBundleDetector(cpaext.IsCustomBundleFromEnv)

	const adminKey = "cpamp_v35_admin_secret_key_1234567890"
	adminStore, err := store.Open(filepath.Join(t.TempDir(), "v35-admin.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminStore.Close() })
	if _, err := adminauth.ResetAdminKey(t.Context(), adminStore, adminKey); err != nil {
		t.Fatalf("ResetAdminKey: %v", err)
	}
	authSvc := adminauth.New(config.Config{AdminKey: adminKey}, adminStore)
	handler := &cpaupdatectrl.Handler{
		App: &app.Context{
			AdminAuthService: authSvc,
			CPAUpdateService: updateSvc,
		},
	}

	callAdmin := func(method, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Authorization", "Bearer "+adminKey)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		handler.Handle(rec, req)
		return rec
	}

	// 1. Status & Check report StateUnsupported + custom_bundle_paired_upgrade_only (0 official index fetches).
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/usage-service/runtime/updates"},
		{http.MethodPost, "/usage-service/runtime/updates/check"},
	} {
		rec := callAdmin(tc.method, tc.path, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d (%s), want 200", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		var st cpaupdateservice.Status
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if st.State != cpaupdateservice.StateUnsupported ||
			st.Reason != cpaupdateservice.CodeCustomBundlePairedUpgradeOnly ||
			st.PrepareSupported || st.ActivateSupported || st.Actionable {
			t.Fatalf("%s %s status = %+v", tc.method, tc.path, st)
		}
	}

	// 2. Prepare, PrepareUpload, Activate, and AdoptBaseline all return HTTP 409 custom_bundle_paired_upgrade_only.
	validMutJSON := fmt.Sprintf(`{"request_id":"req-v35-1","target_version":"8.2.0","expected_active_artifact_id":%q}`, v35PinnedCustomDigest)
	for _, tc := range []struct {
		name        string
		path        string
		contentType string
		body        string
	}{
		{
			name:        "prepare",
			path:        "/usage-service/runtime/updates/prepare",
			contentType: "application/json",
			body:        validMutJSON,
		},
		{
			name:        "prepare-upload",
			path:        "/usage-service/runtime/updates/prepare-upload?request_id=req-v35-up&target_version=8.2.0&expected_active_artifact_id=" + v35PinnedCustomDigest,
			contentType: "application/gzip",
			body:        "fake-gzip-stream",
		},
		{
			name:        "activate",
			path:        "/usage-service/runtime/updates/activate",
			contentType: "application/json",
			body:        validMutJSON,
		},
		{
			name:        "adopt-baseline",
			path:        "/usage-service/runtime/updates/adopt-baseline",
			contentType: "application/json",
			body:        fmt.Sprintf(`{"expected_active_artifact_id":%q}`, v35PinnedCustomDigest),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := callAdmin(http.MethodPost, tc.path, tc.contentType, bytes.NewBufferString(tc.body))
			if rec.Code != http.StatusConflict {
				t.Fatalf("%s status = %d (%s), want 409", tc.name, rec.Code, rec.Body.String())
			}
			var errBody map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
				t.Fatal(err)
			}
			if errBody["code"] != cpaupdateservice.CodeCustomBundlePairedUpgradeOnly {
				t.Fatalf("%s code = %q, want %q", tc.name, errBody["code"], cpaupdateservice.CodeCustomBundlePairedUpgradeOnly)
			}
		})
	}

	if mockRT.prepareCalls.Load() != 0 || mockRT.uploadCalls.Load() != 0 || mockRT.activateCalls.Load() != 0 {
		t.Fatalf("blocked standalone upgrades reached Supervisor: prepare=%d upload=%d activate=%d",
			mockRT.prepareCalls.Load(), mockRT.uploadCalls.Load(), mockRT.activateCalls.Load())
	}
}

func TestV35_Scenario3_MissingRequiredCapabilityForcesObserveReadOnly(t *testing.T) {
	manifestPath := filepath.Join(t.TempDir(), "cpa-artifact.json")
	writeV35CustomManifest(t, manifestPath, v35CustomVersion, v35PinnedCustomDigest, v35CustomCommit)

	t.Setenv(cpaext.EnvBundleFlavor, cpaext.BundleFlavorFullCustom)
	t.Setenv(cpaext.EnvCPAArtifactManifest, manifestPath)
	t.Setenv(cpaext.EnvExtWriteMode, string(cpaext.WriteModeGuarded))
	t.Setenv(cpaext.EnvExtEnabledActions, "quota_auto,probe_auto,auto_recover,group_write")

	allRequired := []string{
		cpaext.CapLeaseGuardV1,
		cpaext.CapDiagnosticBindingV1,
		cpaext.CapGroupBindingGuardV1,
	}

	for _, omitted := range allRequired {
		t.Run("missing_"+omitted, func(t *testing.T) {
			caps := []string{cpaext.CapGroupRoutingV1, cpaext.CapRuntimeLeaseV1, cpaext.CapQuotaReadV1, cpaext.CapDiagnosticRunV1}
			for _, reqCap := range allRequired {
				if reqCap != omitted {
					caps = append(caps, reqCap)
				}
			}

			var writeCalls atomic.Int32
			cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(cpaext.HeaderServerID, "srv-custom-cap")
				if r.URL.Path == cpaext.CapabilitiesPath && r.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
						ServerID:          "srv-custom-cap",
						IdentityPersisted: true,
						BootID:            "boot-custom-cap",
						ContractVersion:   "v1",
						Capabilities:      caps,
					})
					return
				}
				writeCalls.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer cpaSrv.Close()

			mockRT := &v35MockRuntime{}
			mockRT.setStatus(model.RuntimeObservedStatus{
				Identity:                "embedded-default",
				Generation:              12,
				ProtocolVersion:         "v1",
				State:                   model.RuntimeStateReady,
				CPAObservedVersion:      v35CustomVersion,
				ActiveGatewayArtifact:   &model.ActiveGatewayArtifact{Engine: "cpa", ArtifactID: v35PinnedCustomDigest, Version: v35CustomVersion, SourceType: model.CPASourceTypeCustomPinned, SourceCommit: v35CustomCommit},
				PinnedGatewayArtifactID: v35PinnedCustomDigest,
				PinnedGatewayVersion:    v35CustomVersion,
				SourceType:              model.CPASourceTypeCustomPinned,
				SourceCommit:            v35CustomCommit,
				BundleFlavor:            model.BundleFlavorFullCustom,
			}, nil)

			db := openV35ExtSQLite(t)
			authority := cpaext.NewAuthority(cpaext.AuthorityConfig{
				WritePolicy:              resolveExtensionWritePolicy(config.Config{}),
				RequireConfirmedSnapshot: true,
				HTTPClient:               cpaSrv.Client(),
				SchemaReadyCheck:         func(ctx context.Context) (bool, error) { return checkAllExtCPASchemasReady(ctx, db) },
				BundleIntegrityCheck:     buildCustomBundleIntegrityChecker(mockRT.Status),
				ResolvePosture: func(context.Context) (cpaext.PostureState, error) {
					return cpaext.PostureState{
						Mode:                 cpaext.ModeManaged,
						InstallationID:       "inst-v35",
						ConnectionID:         "conn-v35",
						ConnectionEpoch:      2,
						ProductComplete:      true,
						ManagedBaseURL:       cpaSrv.URL,
						ManagedManagementKey: "mgmt-secret",
					}, nil
				},
			})

			snap, err := authority.Snapshot(t.Context())
			if err != nil {
				t.Fatalf("Snapshot() error = %v", err)
			}
			if snap.Writable || snap.WriteMode != cpaext.WriteModeObserve ||
				snap.ReadOnlyReason != cpaext.ReasonCustomBundleCapabilityMissing || len(snap.AllowedActions) != 0 {
				t.Fatalf("missing %s must force observe read-only, got %+v", omitted, snap)
			}
			if _, err := cpaext.DoGuardedWrite(t.Context(), authority, cpaext.WriteGuardSpec{
				Action:                  cpaext.ActionGroupWrite,
				ExpectedServerID:        "srv-custom-cap",
				ExpectedBootID:          "boot-custom-cap",
				ExpectedConnectionEpoch: cpaext.Uint64Ptr(2),
				RequirePersisted:        true,
				StrictGuard:             true,
			}, cpaext.ManagementRequest{Method: http.MethodPut, Path: "/v8/management/routing/group-policy", Body: []byte(`{}`)}); !errors.Is(err, cpaext.ErrWriteModeObserve) {
				t.Fatalf("DoGuardedWrite missing %s = %v, want ErrWriteModeObserve", omitted, err)
			}
			if writeCalls.Load() != 0 {
				t.Fatalf("missing %s leaked %d remote writes", omitted, writeCalls.Load())
			}
		})
	}
}

func TestV35_Scenario4_PairedRollbackRestoresIntegrityWithZeroStaleOutboxReplay(t *testing.T) {
	manifestPath := filepath.Join(t.TempDir(), "cpa-artifact.json")
	// Roll back to previous paired custom bundle manifest + binary digest.
	writeV35CustomManifest(t, manifestPath, v35PrevCustomVersion, v35PreviousPairedDigest, v35PrevCustomCommit)

	t.Setenv(cpaext.EnvBundleFlavor, cpaext.BundleFlavorFullCustom)
	t.Setenv(cpaext.EnvCPAArtifactManifest, manifestPath)
	t.Setenv(cpaext.EnvExtWriteMode, string(cpaext.WriteModeGuarded))
	t.Setenv(cpaext.EnvExtEnabledActions, "quota_auto,probe_auto,auto_recover,group_write")

	var overrideMutationCalls atomic.Int32
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(cpaext.HeaderServerID, "srv-paired-1")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-paired-1",
				IdentityPersisted: true,
				BootID:            "boot-paired-rollback-2",
				ContractVersion:   "v1",
				AppliedRev:        7,
				Capabilities: []string{
					cpaext.CapGroupRoutingV1,
					cpaext.CapGroupBindingGuardV1,
					cpaext.CapRuntimeLeaseV1,
					cpaext.CapLeaseGuardV1,
					cpaext.CapQuotaReadV1,
					cpaext.CapDiagnosticRunV1,
					cpaext.CapDiagnosticBindingV1,
				},
			})
		case strings.HasPrefix(r.URL.Path, "/v8/management/extensions/runtime-overrides") && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"slots": []any{}})
		case strings.HasPrefix(r.URL.Path, "/v8/management/extensions/runtime-overrides"):
			overrideMutationCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	mockRT := &v35MockRuntime{}
	mockRT.setStatus(model.RuntimeObservedStatus{
		Identity:                "embedded-default",
		Generation:              20,
		ProtocolVersion:         "v1",
		State:                   model.RuntimeStateReady,
		CPAObservedVersion:      v35PrevCustomVersion,
		ActiveGatewayArtifact:   &model.ActiveGatewayArtifact{Engine: "cpa", ArtifactID: v35PreviousPairedDigest, Version: v35PrevCustomVersion, SourceType: model.CPASourceTypeCustomPinned, SourceCommit: v35PrevCustomCommit},
		PinnedGatewayArtifactID: v35PreviousPairedDigest,
		PinnedGatewayVersion:    v35PrevCustomVersion,
		SourceType:              model.CPASourceTypeCustomPinned,
		SourceCommit:            v35PrevCustomCommit,
		BundleFlavor:            model.BundleFlavorFullCustom,
		Capabilities:            model.RuntimeCapabilities{model.RuntimeCapabilityStart, model.RuntimeCapabilityStop, model.RuntimeCapabilityRestart},
	}, nil)

	db := openV35ExtSQLite(t)
	// Seed historical pending outbox commands from old boot_id AND old connection_epoch.
	seedV35HistoricalOutboxRow(t, db, "srv-paired-1", "boot-old-1", "slot-old-boot", 5, 1)
	seedV35HistoricalOutboxRow(t, db, "srv-paired-1", "boot-paired-rollback-2", "slot-old-epoch", 4, 1)

	authority := cpaext.NewAuthority(cpaext.AuthorityConfig{
		WritePolicy:              resolveExtensionWritePolicy(config.Config{}),
		RequireConfirmedSnapshot: true,
		HTTPClient:               cpaSrv.Client(),
		SchemaReadyCheck:         func(ctx context.Context) (bool, error) { return checkAllExtCPASchemasReady(ctx, db) },
		BundleIntegrityCheck:     buildCustomBundleIntegrityChecker(mockRT.Status),
		ResolvePosture: func(context.Context) (cpaext.PostureState, error) {
			return cpaext.PostureState{
				Mode:                 cpaext.ModeManaged,
				InstallationID:       "inst-v35",
				ConnectionID:         "conn-v35",
				ConnectionEpoch:      5,
				ProductComplete:      true,
				ManagedBaseURL:       cpaSrv.URL,
				ManagedManagementKey: "mgmt-secret",
			}, nil
		},
	})

	// 1. Integrity check passes on the matched paired rollback combination.
	snap, err := authority.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot(paired rollback) error = %v", err)
	}
	if !snap.Writable || snap.WriteMode != cpaext.WriteModeGuarded || snap.ReadOnlyReason != "" ||
		snap.ServerID != "srv-paired-1" || snap.BootID != "boot-paired-rollback-2" ||
		!snap.HasAllowedAction(cpaext.ActionQuotaAuto) || !snap.HasAllowedAction(cpaext.ActionGroupWrite) {
		t.Fatalf("paired rollback snapshot = %+v", snap)
	}

	// 2. Historical outbox rows from old boot_id / prior connection_epoch must NOT auto-replay.
	repo := extquotarepo.New(db)
	outbox := providerquota.NewLeaseOutboxWorker(authority, repo, "cpamp-v35")
	if _, err := outbox.DispatchNow(t.Context(), "srv-paired-1", "boot-paired-rollback-2"); err != nil {
		t.Fatalf("DispatchNow(paired rollback) error = %v", err)
	}
	if overrideMutationCalls.Load() != 0 {
		t.Fatalf("paired rollback unexpectedly replayed %d historical outbox mutations", overrideMutationCalls.Load())
	}
}

func TestV35_Scenario5_LinuxUserExternalFailClosedReadOnlyCompatibility(t *testing.T) {
	t.Setenv(cpaext.EnvExtWriteMode, string(cpaext.WriteModeGuarded))
	t.Setenv(cpaext.EnvExtEnabledActions, "quota_auto,probe_auto,auto_recover,group_write")

	cfg := config.Config{
		DeploymentProfile: config.DeploymentProfileLinuxUserExternal,
		RuntimeURL:        "http://127.0.0.1:9081",
		RuntimeTokenFile:  "/tmp/unused-token",
	}
	if !cfg.IsLinuxUserExternal() {
		t.Fatal("expected IsLinuxUserExternal() == true")
	}
	if cfg.EmbeddedRuntimeConfigured() {
		t.Fatal("linux-user-external must never report EmbeddedRuntimeConfigured() == true")
	}

	// 1. Fresh entrypoint: managed strategy under linux-user-external stays fail-closed read-only
	// even when CPAMP_EXT_WRITE_MODE=guarded.
	app := newInstallationTestApplication(t)
	if app.extServices != nil {
		defer app.extServices.Stop()
	}
	markFreshProductComplete(t, app)
	app.cfg.DeploymentProfile = config.DeploymentProfileLinuxUserExternal
	// Re-init extensions with guarded env + linux-user-external profile.
	app.initExtensions(app.usageDB, app.cfg)
	if app.extServices != nil {
		defer app.extServices.Stop()
	}

	capReq := httptest.NewRequest(http.MethodGet, "/cpamp/api/v2/extensions/capabilities", nil)
	capRec := httptest.NewRecorder()
	app.serveExtensions(capRec, capReq, bootstrap.FreshOperation{ProductComplete: true}, "capabilities")
	if capRec.Code != http.StatusOK {
		t.Fatalf("fresh linux-user-external capabilities = %d (%s)", capRec.Code, capRec.Body.String())
	}
	var capBody map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &capBody); err != nil {
		t.Fatal(err)
	}
	if capBody["writable"] != false || capBody["mode"] != string(cpaext.ModeUnknown) ||
		capBody["read_only_reason"] != cpaext.ReasonAuthorityUnconfigured {
		t.Fatalf("fresh linux-user-external must fail closed read-only, got %v", capBody)
	}
	if actions, ok := capBody["allowed_actions"].([]any); !ok || len(actions) != 0 {
		t.Fatalf("fresh linux-user-external must expose empty allowed_actions, got %v", capBody["allowed_actions"])
	}

	// Artifact endpoint also fails closed with 409 in linux-user-external profile.
	artReq := httptest.NewRequest(http.MethodGet, "/cpamp/api/v2/runtime/artifact", nil)
	artRec := httptest.NewRecorder()
	app.runtimeArtifact(artRec, artReq, bootstrap.FreshOperation{ProductComplete: true}, "runtime/artifact")
	if artRec.Code != http.StatusConflict || !strings.Contains(artRec.Body.String(), "runtime_artifact_unsupported_in_deployment_profile") {
		t.Fatalf("linux-user-external runtimeArtifact = %d (%s), want 409 unsupported_in_deployment_profile", artRec.Code, artRec.Body.String())
	}

	// 2. Upgrade entrypoint: UpgradeTargetManaged under linux-user-external resolves to ModeUnknown and stays fail-closed read-only.
	db := openV35ExtSQLite(t)
	upgAuth := cpaext.NewAuthority(cpaext.AuthorityConfig{
		WritePolicy:              resolveExtensionWritePolicy(cfg),
		RequireConfirmedSnapshot: true,
		SchemaReadyCheck:         func(ctx context.Context) (bool, error) { return checkAllExtCPASchemasReady(ctx, db) },
		ResolvePosture: func(context.Context) (cpaext.PostureState, error) {
			state := cpaext.PostureState{
				InstallationID:  "fp-upg-user-ext",
				ConnectionID:    "upgrade-managed",
				ConnectionEpoch: 1,
				ProductComplete: true,
			}
			if cfg.IsLinuxUserExternal() {
				state.Mode = cpaext.ModeUnknown
			}
			return state, nil
		},
	})
	if _, err := upgAuth.Snapshot(t.Context()); !errors.Is(err, cpaext.ErrAuthorityNotConfigured) {
		t.Fatalf("upgrade managed under linux-user-external Snapshot() = %v, want ErrAuthorityNotConfigured", err)
	}
	if _, err := upgAuth.DoGuardedWrite(t.Context(), cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionQuotaAuto,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(1),
	}, cpaext.ManagementRequest{Method: http.MethodPut, Path: "/v8/management/extensions/runtime-overrides/slot-x", Body: []byte(`{}`)}); !errors.Is(err, cpaext.ErrAuthorityNotConfigured) {
		t.Fatalf("upgrade managed under linux-user-external DoGuardedWrite() = %v, want ErrAuthorityNotConfigured", err)
	}
}

func TestV35_Scenario6_FreshNewManagedQualificationForCustomBundle(t *testing.T) {
	manifestPath := filepath.Join(t.TempDir(), "cpa-artifact.json")
	writeV35CustomManifest(t, manifestPath, v35CustomVersion, v35PinnedCustomDigest, v35CustomCommit)

	mockRT := &v35MockRuntime{}
	mockRT.setStatus(model.RuntimeObservedStatus{
		Identity:                "embedded-custom",
		Generation:              7,
		ProtocolVersion:         "v1",
		State:                   model.RuntimeStateOffline,
		CPAObservedVersion:      v35CustomVersion,
		ActiveGatewayArtifact:   &model.ActiveGatewayArtifact{Engine: "cpa", ArtifactID: v35PinnedCustomDigest, Version: v35CustomVersion, SourceType: model.CPASourceTypeCustomPinned, SourceCommit: v35CustomCommit},
		PinnedGatewayArtifactID: v35PinnedCustomDigest,
		PinnedGatewayVersion:    v35CustomVersion,
		SourceType:              model.CPASourceTypeCustomPinned,
		SourceCommit:            v35CustomCommit,
		BundleFlavor:            model.BundleFlavorFullCustom,
		Capabilities:            model.RuntimeCapabilities{model.RuntimeCapabilityStageDestination, model.RuntimeCapabilityStart},
	}, nil)

	op := bootstrap.FreshOperation{
		Version: bootstrap.FreshContractVersion,
		Identity: bootstrap.FreshIdentity{
			AdmissionID:    "adm-custom-fresh",
			InstallationID: "inst-custom-fresh",
			Generation:     "gen-custom-fresh",
			DatabasePath:   "/private/manager.sqlite",
			OperationID:    "op-custom-fresh",
		},
		Revision:         1,
		AdminInitialized: true,
		GatewayPending:   true,
	}
	if err := op.Validate(); err != nil {
		t.Fatalf("invalid test FreshOperation fixture: %v", err)
	}
	req := freshstrategy.Request{
		Strategy:                  bootstrap.NewManaged,
		ExpectedRuntimeIdentity:   "embedded-custom",
		ExpectedRuntimeGeneration: 7,
		ExpectedArtifactID:        v35PinnedCustomDigest,
	}

	// 1. Official mode (no full-custom env/manifest) MUST fail closed against custom artifact.
	t.Setenv(cpaext.EnvBundleFlavor, "")
	t.Setenv(cpaext.EnvCPAArtifactManifest, "")
	officialSvc := newFreshProductionStrategy(freshstrategy.Options{Runtime: mockRT})
	_, err := officialSvc.Execute(t.Context(), op, req)
	var blocker *freshstrategy.Blocker
	if !errors.As(err, &blocker) || blocker.Code != "exact_v8_artifact_qualification_required" {
		t.Fatalf("official mode must reject custom artifact, got %v", err)
	}

	// 2. full-custom mode with missing/corrupt manifest MUST fail closed against custom artifact.
	t.Setenv(cpaext.EnvBundleFlavor, cpaext.BundleFlavorFullCustom)
	t.Setenv(cpaext.EnvCPAArtifactManifest, filepath.Join(t.TempDir(), "missing-cpa-artifact.json"))
	missingSvc := newFreshProductionStrategy(freshstrategy.Options{Runtime: mockRT})
	_, err = missingSvc.Execute(t.Context(), op, req)
	if !errors.As(err, &blocker) || blocker.Code != "exact_v8_artifact_qualification_required" {
		t.Fatalf("full-custom with missing manifest must fail closed, got %v", err)
	}

	// 3. full-custom mode with valid custom-pinned manifest passes qualification and proceeds
	// past exact_v8_artifact_qualification_required to managed destination staging checks.
	t.Setenv(cpaext.EnvBundleFlavor, cpaext.BundleFlavorFullCustom)
	t.Setenv(cpaext.EnvCPAArtifactManifest, manifestPath)
	customSvc := newFreshProductionStrategy(freshstrategy.Options{Runtime: mockRT})
	_, err = customSvc.Execute(t.Context(), op, req)
	if !errors.As(err, &blocker) || blocker.Code != "managed_destination_connection_unavailable" {
		t.Fatalf("full-custom with valid pinned manifest Execute() = %v, want managed_destination_connection_unavailable (past qualification check)", err)
	}

	// 4. full-custom mode with valid custom-pinned manifest MUST still reject a stale official artifact.
	mockRT.setStatus(model.RuntimeObservedStatus{
		Identity:                "embedded-custom",
		Generation:              7,
		ProtocolVersion:         "v1",
		State:                   model.RuntimeStateOffline,
		CPAObservedVersion:      "8.1.29",
		ActiveGatewayArtifact:   &model.ActiveGatewayArtifact{Engine: "cpa", ArtifactID: v35StaleOfficialDigest, Version: "8.1.29"},
		PinnedGatewayArtifactID: v35PinnedCustomDigest,
		PinnedGatewayVersion:    v35CustomVersion,
		SourceType:              model.CPASourceTypeCustomPinned,
		SourceCommit:            v35CustomCommit,
		BundleFlavor:            model.BundleFlavorFullCustom,
		Capabilities:            model.RuntimeCapabilities{model.RuntimeCapabilityStageDestination, model.RuntimeCapabilityStart},
	}, nil)
	staleReq := req
	staleReq.ExpectedArtifactID = v35StaleOfficialDigest
	_, err = customSvc.Execute(t.Context(), op, staleReq)
	if !errors.As(err, &blocker) || blocker.Code != "exact_v8_artifact_qualification_required" {
		t.Fatalf("full-custom with stale official artifact Execute() = %v, want exact_v8_artifact_qualification_required", err)
	}
}
