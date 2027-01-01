package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/runtime-supervisor/internal/artifact"
	"github.com/seakee/cpa-manager-plus/apps/runtime-supervisor/internal/lifecycle"
	"github.com/seakee/cpa-manager-plus/apps/runtime-supervisor/internal/protocol"
	"github.com/seakee/cpa-manager-plus/apps/runtime-supervisor/internal/selection"
	runtimeupdate "github.com/seakee/cpa-manager-plus/apps/runtime-supervisor/internal/update"
)

const (
	testCustomSourceCommit = "eee60bb774b69958a2d3c0aa85ee7980350849fa"
	testCustomSourceRepo   = "https://github.com/shxtmaker/CLIProxyAPI"
	testCustomVersion      = "8.1.29-custom.eee60bb774b6"
)

type countingOfficialAcquisitionSource struct {
	probeCalls    atomic.Int32
	downloadCalls atomic.Int32
}

func (s *countingOfficialAcquisitionSource) Probe(_ context.Context, _ string) error {
	s.probeCalls.Add(1)
	return errors.New("unexpected official GitHub probe in custom bundle mode")
}

func (s *countingOfficialAcquisitionSource) DownloadArchive(_ context.Context, _ string, _ io.Writer, _ runtimeupdate.ProgressFunc) error {
	s.downloadCalls.Add(1)
	return errors.New("unexpected official GitHub download in custom bundle mode")
}

type countingCDNAcquisitionSource struct {
	downloadCalls *atomic.Int32
}

func (s *countingCDNAcquisitionSource) DownloadArchive(_ context.Context, _ string, _ io.Writer, _ runtimeupdate.ProgressFunc) error {
	s.downloadCalls.Add(1)
	return errors.New("unexpected CDN download in custom bundle mode")
}

type extendedStatusPayload struct {
	ProtocolVersion         string                `json:"protocolVersion"`
	RuntimeIdentity         string                `json:"runtimeIdentity"`
	RuntimeGeneration       uint64                `json:"runtimeGeneration"`
	State                   string                `json:"state"`
	CPAObservedVersion      string                `json:"cpaObservedVersion"`
	ActiveGatewayArtifact   *artifact.Observation `json:"activeGatewayArtifact,omitempty"`
	PinnedGatewayArtifactID artifact.ID           `json:"pinnedGatewayArtifactId,omitempty"`
	PinnedGatewayVersion    string                `json:"pinnedGatewayVersion,omitempty"`
	SourceType              string                `json:"sourceType,omitempty"`
	SourceCommit            string                `json:"sourceCommit,omitempty"`
	BundleFlavor            string                `json:"bundleFlavor,omitempty"`
	Capabilities            []string              `json:"capabilities"`
}

func requestExtendedRuntime(t *testing.T, handler http.Handler, path string, includeArtifactFeature bool) (int, []byte, extendedStatusPayload) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer runtime-token")
	if includeArtifactFeature {
		req.Header.Set(protocol.ArtifactObservationHeader, protocol.ArtifactObservationFeature)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	raw := rec.Body.Bytes()
	var parsed extendedStatusPayload
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("decode %s: %v (body=%s)", path, err, string(raw))
		}
	}
	return rec.Code, raw, parsed
}

func writeCustomPinnedManifest(t *testing.T, path, version string, id artifact.ID) {
	t.Helper()
	content := fmt.Sprintf(
		`{"schemaVersion":1,"engine":"cpa","version":%q,"artifactId":%q,"sourceType":"custom-pinned","sourceRepo":%q,"sourceCommit":%q,"requiredCapabilities":["lease_guard_v1","diagnostic_binding_v1","group_binding_guard_v1"]}`,
		version, id, testCustomSourceRepo, testCustomSourceCommit,
	)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeOfficialFourFieldManifest(t *testing.T, path, version string, id artifact.ID) {
	t.Helper()
	content := fmt.Sprintf(`{"schemaVersion":1,"engine":"cpa","version":%q,"artifactId":%q}`, version, id)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertProtocolCustomBundleConflict(t *testing.T, rec *httptest.ResponseRecorder, label string) {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Fatalf("%s status = %d, want 409 (body=%s)", label, rec.Code, rec.Body.String())
	}
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("%s decode error JSON: %v (body=%s)", label, err, rec.Body.String())
	}
	if payload.Error.Code != protocol.ErrorCodeCustomBundlePairedUpgradeOnly {
		t.Fatalf("%s error.code = %q, want %q", label, payload.Error.Code, protocol.ErrorCodeCustomBundlePairedUpgradeOnly)
	}
	if strings.TrimSpace(payload.Error.Message) == "" {
		t.Fatalf("%s error.message is empty", label)
	}
}

func assertArtifactCustomBundleConflict(t *testing.T, rec *httptest.ResponseRecorder, label string) {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Fatalf("%s status = %d, want 409 (body=%s)", label, rec.Code, rec.Body.String())
	}
	var payload artifactErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("%s decode artifact error JSON: %v (body=%s)", label, err, rec.Body.String())
	}
	if payload.Code != lifecycle.ArtifactCodeCustomBundlePairedUpgradeOnly {
		t.Fatalf("%s code = %q, want %q", label, payload.Code, lifecycle.ArtifactCodeCustomBundlePairedUpgradeOnly)
	}
	if strings.TrimSpace(payload.Reason) == "" {
		t.Fatalf("%s reason is empty", label)
	}
}

func TestOfficialFourFieldManifestRemainsBackwardCompatible(t *testing.T) {
	dir := t.TempDir()
	supervisorRoot := filepath.Join(dir, "supervisor")
	cpaExe := filepath.Join(dir, "cli-proxy-api")
	manifestPath := filepath.Join(dir, "cpa-artifact.json")
	binary := []byte("#!/bin/sh\necho official-cpa\n")
	if err := os.WriteFile(cpaExe, binary, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(binary)
	officialID := artifact.ID("sha256:" + hex.EncodeToString(sum[:]))
	writeOfficialFourFieldManifest(t, manifestPath, "8.1.29", officialID)

	cfg := loadTestConfig(t, fixedGeneration(41))
	cfg.journalPath = filepath.Join(supervisorRoot, "operations.sqlite")
	cfg.cpaExecutable = cpaExe
	cfg.cpaArtifactManifest = manifestPath
	cfg.cpaAddr = unreadyCPAAddr(t)

	rh, err := newRuntimeHandler(t.Context(), cfg)
	if err != nil {
		t.Fatalf("newRuntimeHandler(official) error = %v", err)
	}
	t.Cleanup(func() { _ = rh.Close() })
	if err := enableArtifactRoutes(cfg, rh, lifecycle.WithAcquisitionPlatform("linux", "amd64")); err != nil {
		t.Fatalf("enableArtifactRoutes(official) error = %v", err)
	}

	code, raw, status := requestExtendedRuntime(t, rh, "/v1/runtime/status", true)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/runtime/status = %d (%s)", code, string(raw))
	}
	if status.ActiveGatewayArtifact == nil || status.ActiveGatewayArtifact.ArtifactID != officialID ||
		status.ActiveGatewayArtifact.Version != "8.1.29" ||
		status.ActiveGatewayArtifact.SourceType != "" || status.ActiveGatewayArtifact.SourceCommit != "" {
		t.Fatalf("official activeGatewayArtifact = %+v", status.ActiveGatewayArtifact)
	}
	if status.PinnedGatewayArtifactID != "" || status.PinnedGatewayVersion != "" ||
		status.SourceType != "" || status.SourceCommit != "" || status.BundleFlavor != "" {
		t.Fatalf("official 4-field status leaked custom fields: %s", string(raw))
	}
	if runtimeupdate.SupportedPlatform(runtime.GOOS, runtime.GOARCH) {
		if !slices.Contains(status.Capabilities, protocol.CapabilityPrepareUpdate) ||
			!slices.Contains(status.Capabilities, protocol.CapabilityActivateUpdate) {
			t.Fatalf("official capabilities missing update bits: %v", status.Capabilities)
		}
	}

	// Official GET /v1/runtime/artifact remains compatible without custom fields.
	artReq := httptest.NewRequest(http.MethodGet, artifactStatusPath, nil)
	artReq.Header.Set("Authorization", "Bearer runtime-token")
	artRec := httptest.NewRecorder()
	rh.ServeHTTP(artRec, artReq)
	if runtimeupdate.SupportedPlatform(runtime.GOOS, runtime.GOARCH) {
		if artRec.Code != http.StatusOK {
			t.Fatalf("official GET /v1/runtime/artifact = %d (%s)", artRec.Code, artRec.Body.String())
		}
		var rawMap map[string]any
		if err := json.Unmarshal(artRec.Body.Bytes(), &rawMap); err != nil {
			t.Fatal(err)
		}
		if _, hasPaired := rawMap["pairedUpgradeOnly"]; hasPaired {
			t.Fatalf("official artifact status leaked pairedUpgradeOnly: %s", artRec.Body.String())
		}
		if _, hasFlavor := rawMap["bundleFlavor"]; hasFlavor {
			t.Fatalf("official artifact status leaked bundleFlavor: %s", artRec.Body.String())
		}

		// Official idempotent POST /v1/runtime/artifact/acquire still returns 200.
		acqReq := httptest.NewRequest(http.MethodPost, artifactAcquirePath, strings.NewReader(`{"source":"github"}`))
		acqReq.Header.Set("Authorization", "Bearer runtime-token")
		acqRec := httptest.NewRecorder()
		rh.ServeHTTP(acqRec, acqReq)
		if acqRec.Code != http.StatusOK {
			t.Fatalf("official idempotent POST acquire = %d (%s), want 200", acqRec.Code, acqRec.Body.String())
		}
	}
}

func TestCustomBundleGuardRejectsStandaloneUpdatesWith409AndZeroNetwork(t *testing.T) {
	for _, tc := range []struct {
		name             string
		bundleFlavor     string
		customManifest   bool
		wantStatusSource string
		wantStatusCommit string
		wantStatusFlavor string
		wantActiveSource string
		wantActiveCommit string
	}{
		{
			name:             "detected via custom-pinned manifest without bundle flavor env",
			bundleFlavor:     "",
			customManifest:   true,
			wantStatusSource: artifact.SourceTypeCustomPinned,
			wantStatusCommit: testCustomSourceCommit,
			wantStatusFlavor: "",
			wantActiveSource: artifact.SourceTypeCustomPinned,
			wantActiveCommit: testCustomSourceCommit,
		},
		{
			name:             "detected via CPAMP_BUNDLE_FLAVOR=full-custom with custom-pinned manifest",
			bundleFlavor:     artifact.BundleFlavorFullCustom,
			customManifest:   true,
			wantStatusSource: artifact.SourceTypeCustomPinned,
			wantStatusCommit: testCustomSourceCommit,
			wantStatusFlavor: artifact.BundleFlavorFullCustom,
			wantActiveSource: artifact.SourceTypeCustomPinned,
			wantActiveCommit: testCustomSourceCommit,
		},
		{
			name:             "detected via CPAMP_BUNDLE_FLAVOR=full-custom even with 4-field manifest",
			bundleFlavor:     artifact.BundleFlavorFullCustom,
			customManifest:   false,
			wantStatusSource: "",
			wantStatusCommit: "",
			wantStatusFlavor: artifact.BundleFlavorFullCustom,
			wantActiveSource: "",
			wantActiveCommit: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			supervisorRoot := filepath.Join(dir, "supervisor")
			cpaExe := filepath.Join(dir, "cli-proxy-api")
			manifestPath := filepath.Join(dir, "cpa-artifact.json")
			binary := []byte("#!/bin/sh\necho custom-cpa-binary\n")
			if err := os.WriteFile(cpaExe, binary, 0o755); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(binary)
			pinnedID := artifact.ID("sha256:" + hex.EncodeToString(sum[:]))
			pinnedVersion := "8.1.29"
			if tc.customManifest {
				pinnedVersion = testCustomVersion
				writeCustomPinnedManifest(t, manifestPath, pinnedVersion, pinnedID)
			} else {
				writeOfficialFourFieldManifest(t, manifestPath, pinnedVersion, pinnedID)
			}

			officialSource := &countingOfficialAcquisitionSource{}
			var cdnCalls atomic.Int32
			archiveBytes := buildRouteTarGzip(t, binary, []byte("MIT License\n"))

			values := validConfigValues()
			values["CPAMP_RUNTIME_CPA_ADDR"] = unreadyCPAAddr(t)
			values["CPAMP_RUNTIME_JOURNAL_PATH"] = filepath.Join(supervisorRoot, "operations.sqlite")
			values["CPAMP_CPA_EXECUTABLE"] = cpaExe
			values["CPAMP_CPA_ARTIFACT_MANIFEST"] = manifestPath
			if tc.bundleFlavor != "" {
				values[artifact.BundleFlavorEnv] = tc.bundleFlavor
			}
			cfg, err := loadConfig(func(k string) string { return values[k] }, fixedGeneration(41))
			if err != nil {
				t.Fatalf("loadConfig() error = %v", err)
			}

			rh, err := newRuntimeHandler(t.Context(), cfg)
			if err != nil {
				t.Fatalf("newRuntimeHandler() error = %v", err)
			}
			t.Cleanup(func() { _ = rh.Close() })
			if err := enableArtifactRoutes(
				cfg,
				rh,
				lifecycle.WithAcquisitionPlatform("linux", "amd64"),
				lifecycle.WithOfficialAcquisitionSource(officialSource),
				lifecycle.WithCDNAcquisitionSourceFactory(func(_ string) (lifecycle.CDNAcquisitionSource, error) {
					return &countingCDNAcquisitionSource{downloadCalls: &cdnCalls}, nil
				}),
			); err != nil {
				t.Fatalf("enableArtifactRoutes() error = %v", err)
			}

			// 1. Handshake & status omit prepare_update and activate_update capability bits.
			for _, path := range []string{"/v1/runtime/handshake", "/v1/runtime/status"} {
				code, raw, got := requestExtendedRuntime(t, rh, path, true)
				if code != http.StatusOK {
					t.Fatalf("GET %s = %d (%s)", path, code, string(raw))
				}
				if slices.Contains(got.Capabilities, protocol.CapabilityPrepareUpdate) ||
					slices.Contains(got.Capabilities, protocol.CapabilityActivateUpdate) {
					t.Fatalf("GET %s exposed standalone update capabilities in custom mode: %v", path, got.Capabilities)
				}
				for _, requiredCap := range []string{"start", "stop", "restart"} {
					if !slices.Contains(got.Capabilities, requiredCap) {
						t.Fatalf("GET %s missing core lifecycle capability %q: %v", path, requiredCap, got.Capabilities)
					}
				}
				if path == "/v1/runtime/status" {
					if got.ActiveGatewayArtifact == nil || got.ActiveGatewayArtifact.ArtifactID != pinnedID ||
						got.ActiveGatewayArtifact.Version != pinnedVersion ||
						got.ActiveGatewayArtifact.SourceType != tc.wantActiveSource ||
						got.ActiveGatewayArtifact.SourceCommit != tc.wantActiveCommit {
						t.Fatalf("status activeGatewayArtifact = %+v", got.ActiveGatewayArtifact)
					}
					if got.PinnedGatewayArtifactID != pinnedID || got.PinnedGatewayVersion != pinnedVersion ||
						got.SourceType != tc.wantStatusSource || got.SourceCommit != tc.wantStatusCommit ||
						got.BundleFlavor != tc.wantStatusFlavor {
						t.Fatalf("status custom metadata = %+v", got)
					}
				}
			}

			// Legacy status without feature header remains strictly Runtime14-compatible.
			code, legacyRaw, _ := requestExtendedRuntime(t, rh, "/v1/runtime/status", false)
			if code != http.StatusOK {
				t.Fatalf("legacy GET /v1/runtime/status = %d", code)
			}
			var legacyMap map[string]any
			if err := json.Unmarshal(legacyRaw, &legacyMap); err != nil {
				t.Fatal(err)
			}
			for _, omitted := range []string{"activeGatewayArtifact", "pinnedGatewayArtifactId", "sourceType", "sourceCommit", "bundleFlavor"} {
				if _, exists := legacyMap[omitted]; exists {
					t.Fatalf("legacy status without feature header leaked %q: %s", omitted, string(legacyRaw))
				}
			}

			// 2. Unauthenticated mutation requests still fail closed with 401 before custom guard.
			for _, route := range []struct {
				method string
				path   string
				body   string
			}{
				{http.MethodPost, "/v1/runtime/operations/prepare-update", `{}`},
				{http.MethodPost, protocol.PrepareUpdateUploadPath + "?" + testPrepareUploadQuery("unauth-up"), "x"},
				{http.MethodPost, "/v1/runtime/operations/activate-update", `{}`},
				{http.MethodPost, artifactAcquirePath, `{"source":"github"}`},
				{http.MethodPut, artifactUploadPath, "x"},
				{http.MethodPost, artifactProbePath, `{}`},
				{http.MethodPost, artifactAdoptBaselinePath, `{}`},
			} {
				unauthReq := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
				unauthRec := httptest.NewRecorder()
				rh.ServeHTTP(unauthRec, unauthReq)
				if unauthRec.Code != http.StatusUnauthorized {
					t.Fatalf("unauthenticated %s %s = %d, want 401", route.method, route.path, unauthRec.Code)
				}
			}

			// 3. Authenticated standalone update endpoints ALL return 409 custom_bundle_paired_upgrade_only.
			prepBody := fmt.Sprintf(
				`{"operationId":"custom-prep-1","expectedRuntimeIdentity":"runtime-01","expectedRuntimeGeneration":41,"expectedActiveArtifactId":%q,"targetVersion":"8.1.30"}`,
				pinnedID,
			)
			prepReq := httptest.NewRequest(http.MethodPost, "/v1/runtime/operations/prepare-update", strings.NewReader(prepBody))
			prepReq.Header.Set("Authorization", "Bearer runtime-token")
			prepReq.Header.Set("Content-Type", "application/json")
			prepRec := httptest.NewRecorder()
			rh.ServeHTTP(prepRec, prepReq)
			assertProtocolCustomBundleConflict(t, prepRec, "POST prepare-update")

			uploadQuery := fmt.Sprintf(
				"?operationId=custom-upload-1&expectedRuntimeIdentity=runtime-01&expectedRuntimeGeneration=41&expectedActiveArtifactId=%s&targetVersion=8.1.30",
				pinnedID,
			)
			prepUpReq := httptest.NewRequest(http.MethodPost, protocol.PrepareUpdateUploadPath+uploadQuery, bytes.NewReader(archiveBytes))
			prepUpReq.Header.Set("Authorization", "Bearer runtime-token")
			prepUpReq.Header.Set("Content-Type", "application/gzip")
			prepUpRec := httptest.NewRecorder()
			rh.ServeHTTP(prepUpRec, prepUpReq)
			assertProtocolCustomBundleConflict(t, prepUpRec, "POST prepare-update/upload")

			actBody := fmt.Sprintf(
				`{"operationId":"custom-act-1","expectedRuntimeIdentity":"runtime-01","expectedRuntimeGeneration":41,"expectedActiveArtifactId":%q,"targetVersion":"8.1.30"}`,
				pinnedID,
			)
			actReq := httptest.NewRequest(http.MethodPost, "/v1/runtime/operations/activate-update", strings.NewReader(actBody))
			actReq.Header.Set("Authorization", "Bearer runtime-token")
			actReq.Header.Set("Content-Type", "application/json")
			actRec := httptest.NewRecorder()
			rh.ServeHTTP(actRec, actReq)
			assertProtocolCustomBundleConflict(t, actRec, "POST activate-update")

			// 4. Artifact acquisition/upload/probe/adopt-baseline endpoints ALL return 409 custom_bundle_paired_upgrade_only.
			for _, acquireBody := range []string{
				`{"source":"github"}`,
				`{"source":"cdn","cdnPrefix":"https://cdn.example.com/mirror"}`,
			} {
				acqReq := httptest.NewRequest(http.MethodPost, artifactAcquirePath, strings.NewReader(acquireBody))
				acqReq.Header.Set("Authorization", "Bearer runtime-token")
				acqRec := httptest.NewRecorder()
				rh.ServeHTTP(acqRec, acqReq)
				assertArtifactCustomBundleConflict(t, acqRec, "POST artifact/acquire "+acquireBody)
			}

			upReq := httptest.NewRequest(http.MethodPut, artifactUploadPath, bytes.NewReader(archiveBytes))
			upReq.Header.Set("Authorization", "Bearer runtime-token")
			upReq.Header.Set("Content-Type", "application/gzip")
			upRec := httptest.NewRecorder()
			rh.ServeHTTP(upRec, upReq)
			assertArtifactCustomBundleConflict(t, upRec, "PUT artifact/upload")

			probeReq := httptest.NewRequest(http.MethodPost, artifactProbePath, strings.NewReader(`{}`))
			probeReq.Header.Set("Authorization", "Bearer runtime-token")
			probeRec := httptest.NewRecorder()
			rh.ServeHTTP(probeRec, probeReq)
			assertArtifactCustomBundleConflict(t, probeRec, "POST artifact/probe")

			adoptReq := httptest.NewRequest(http.MethodPost, artifactAdoptBaselinePath, strings.NewReader(fmt.Sprintf(`{"expectedActiveArtifactId":%q}`, pinnedID)))
			adoptReq.Header.Set("Authorization", "Bearer runtime-token")
			adoptRec := httptest.NewRecorder()
			rh.ServeHTTP(adoptRec, adoptReq)
			assertArtifactCustomBundleConflict(t, adoptRec, "POST artifact/adopt-baseline")

			// 5. Defense-in-depth: direct lifecycle.Executor calls ALSO fail closed.
			if _, err := rh.executor.PrepareUpdate(t.Context(), lifecycle.PrepareUpdateRequest{
				OperationID:               "direct-prep",
				ExpectedRuntimeIdentity:   "runtime-01",
				ExpectedRuntimeGeneration: 41,
				ExpectedActiveArtifactID:  pinnedID,
				TargetVersion:             "8.1.30",
			}); !errors.Is(err, lifecycle.ErrCustomBundlePairedUpgradeOnly) {
				t.Fatalf("direct PrepareUpdate error = %v, want ErrCustomBundlePairedUpgradeOnly", err)
			}
			if _, err := rh.executor.PrepareUpdateUpload(t.Context(), lifecycle.PrepareUpdateUploadRequest{
				OperationID:               "direct-prep-up",
				ExpectedRuntimeIdentity:   "runtime-01",
				ExpectedRuntimeGeneration: 41,
				ExpectedActiveArtifactID:  pinnedID,
				TargetVersion:             "8.1.30",
				Archive:                   bytes.NewReader(archiveBytes),
				ContentLength:             int64(len(archiveBytes)),
			}); !errors.Is(err, lifecycle.ErrCustomBundlePairedUpgradeOnly) {
				t.Fatalf("direct PrepareUpdateUpload error = %v, want ErrCustomBundlePairedUpgradeOnly", err)
			}
			if _, err := rh.executor.ActivateUpdate(t.Context(), lifecycle.ActivateUpdateRequest{
				OperationID:               "direct-act",
				ExpectedRuntimeIdentity:   "runtime-01",
				ExpectedRuntimeGeneration: 41,
				ExpectedActiveArtifactID:  pinnedID,
				TargetVersion:             "8.1.30",
			}); !errors.Is(err, lifecycle.ErrCustomBundlePairedUpgradeOnly) {
				t.Fatalf("direct ActivateUpdate error = %v, want ErrCustomBundlePairedUpgradeOnly", err)
			}
			if _, _, err := rh.executor.AcquireArtifact(t.Context(), lifecycle.ArtifactAcquireRequest{Source: lifecycle.ArtifactSourceGitHub}); !errors.Is(err, lifecycle.ErrCustomBundlePairedUpgradeOnly) {
				t.Fatalf("direct AcquireArtifact error = %v, want ErrCustomBundlePairedUpgradeOnly", err)
			}
			if _, err := rh.executor.UploadArtifact(t.Context(), bytes.NewReader(archiveBytes), int64(len(archiveBytes))); !errors.Is(err, lifecycle.ErrCustomBundlePairedUpgradeOnly) {
				t.Fatalf("direct UploadArtifact error = %v, want ErrCustomBundlePairedUpgradeOnly", err)
			}
			if _, err := rh.executor.ProbeArtifactSource(t.Context()); !errors.Is(err, lifecycle.ErrCustomBundlePairedUpgradeOnly) {
				t.Fatalf("direct ProbeArtifactSource error = %v, want ErrCustomBundlePairedUpgradeOnly", err)
			}
			if _, err := rh.executor.AdoptBaseline(t.Context(), pinnedID); !errors.Is(err, lifecycle.ErrCustomBundlePairedUpgradeOnly) {
				t.Fatalf("direct AdoptBaseline error = %v, want ErrCustomBundlePairedUpgradeOnly", err)
			}

			// 6. Zero network/index calls and zero binary/selection mutation.
			if officialSource.probeCalls.Load() != 0 || officialSource.downloadCalls.Load() != 0 || cdnCalls.Load() != 0 {
				t.Fatalf("custom bundle guard leaked network calls: probe=%d download=%d cdn=%d",
					officialSource.probeCalls.Load(), officialSource.downloadCalls.Load(), cdnCalls.Load())
			}
			afterBytes, err := os.ReadFile(cpaExe)
			if err != nil || !bytes.Equal(afterBytes, binary) {
				t.Fatalf("CPA executable mutated during blocked updates: err=%v", err)
			}
			if _, err := os.Stat(filepath.Join(supervisorRoot, "active", "cpa", "selection.json")); !os.IsNotExist(err) {
				t.Fatalf("blocked updates unexpectedly created selection.json: %v", err)
			}
		})
	}
}

func TestCustomBundleStalePersistentVolumeSelectionReportsTruthfulDigestMismatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("persisted selection.Store file permissions are Unix-enforced")
	}

	for _, tc := range []struct {
		name         string
		bundleFlavor string
	}{
		{name: "full-custom flavor env + custom-pinned manifest", bundleFlavor: artifact.BundleFlavorFullCustom},
		{name: "custom-pinned manifest alone (env unset)", bundleFlavor: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			supervisorRoot := filepath.Join(dir, "supervisor")
			stageRoot := filepath.Join(supervisorRoot, "artifacts", "cpa")
			selectionRoot := filepath.Join(supervisorRoot, "active", "cpa")

			// Image ships the new custom-pinned CPA binary and manifest.
			bundledCustomExe := filepath.Join(dir, "bundled-custom-cpa")
			customBytes := []byte("#!/bin/sh\necho custom-pinned-cpa-v8\n")
			if err := os.WriteFile(bundledCustomExe, customBytes, 0o755); err != nil {
				t.Fatal(err)
			}
			customSum := sha256.Sum256(customBytes)
			customPinnedID := artifact.ID("sha256:" + hex.EncodeToString(customSum[:]))
			bundledManifest := filepath.Join(dir, "cpa-artifact.json")
			writeCustomPinnedManifest(t, bundledManifest, testCustomVersion, customPinnedID)

			// Persistent volume still has an older official CPA finalized stage + selection.json.
			staleStageDir := filepath.Join(stageRoot, "8.1.29")
			if err := os.MkdirAll(staleStageDir, 0o700); err != nil {
				t.Fatal(err)
			}
			staleExe := filepath.Join(staleStageDir, "cli-proxy-api")
			staleBytes := []byte("#!/bin/sh\necho stale-official-cpa-8.1.29\n")
			if err := os.WriteFile(staleExe, staleBytes, 0o755); err != nil {
				t.Fatal(err)
			}
			staleSum := sha256.Sum256(staleBytes)
			staleOfficialID := artifact.ID("sha256:" + hex.EncodeToString(staleSum[:]))
			if staleOfficialID == customPinnedID {
				t.Fatal("test fixture digests unexpectedly collided")
			}
			staleMeta := fmt.Sprintf(
				`{"schemaVersion":1,"engine":"cpa","version":"8.1.29","artifactId":%q,"sourceArchiveDigest":"sha256:%s"}`,
				staleOfficialID, strings.Repeat("d", 64),
			)
			if err := os.WriteFile(filepath.Join(staleStageDir, "artifact.json"), []byte(staleMeta), 0o444); err != nil {
				t.Fatal(err)
			}
			stages, err := runtimeupdate.NewStore(stageRoot)
			if err != nil {
				t.Fatal(err)
			}
			selections, err := selection.NewStore(selectionRoot, stages)
			if err != nil {
				t.Fatal(err)
			}
			staleCandidate, err := selections.ResolveFinalized("8.1.29")
			if err != nil {
				t.Fatal(err)
			}
			if err := selections.Commit(staleCandidate); err != nil {
				t.Fatal(err)
			}
			selectionBefore, err := os.ReadFile(filepath.Join(selectionRoot, "selection.json"))
			if err != nil {
				t.Fatal(err)
			}

			officialSource := &countingOfficialAcquisitionSource{}
			cfg := loadTestConfig(t, fixedGeneration(41))
			cfg.journalPath = filepath.Join(supervisorRoot, "operations.sqlite")
			cfg.cpaExecutable = bundledCustomExe
			cfg.cpaArtifactManifest = bundledManifest
			cfg.bundleFlavor = tc.bundleFlavor
			cfg.cpaAddr = unreadyCPAAddr(t)

			rh, err := newRuntimeHandler(t.Context(), cfg)
			if err != nil {
				t.Fatalf("newRuntimeHandler(stale volume) error = %v", err)
			}
			t.Cleanup(func() { _ = rh.Close() })
			if err := enableArtifactRoutes(
				cfg,
				rh,
				lifecycle.WithAcquisitionPlatform("linux", "amd64"),
				lifecycle.WithOfficialAcquisitionSource(officialSource),
			); err != nil {
				t.Fatalf("enableArtifactRoutes(stale volume) error = %v", err)
			}

			// 1. /v1/runtime/status truthfully reports stale official active digest vs custom pinned digest.
			code, raw, status := requestExtendedRuntime(t, rh, "/v1/runtime/status", true)
			if code != http.StatusOK {
				t.Fatalf("GET /v1/runtime/status = %d (%s)", code, string(raw))
			}
			if status.ActiveGatewayArtifact == nil {
				t.Fatalf("activeGatewayArtifact is nil: %s", string(raw))
			}
			if status.ActiveGatewayArtifact.ArtifactID != staleOfficialID ||
				status.ActiveGatewayArtifact.Version != "8.1.29" ||
				status.ActiveGatewayArtifact.SourceType != "" {
				t.Fatalf("stale activeGatewayArtifact = %+v, want stale official ID %q", status.ActiveGatewayArtifact, staleOfficialID)
			}
			if status.PinnedGatewayArtifactID != customPinnedID ||
				status.PinnedGatewayVersion != testCustomVersion ||
				status.SourceType != artifact.SourceTypeCustomPinned ||
				status.SourceCommit != testCustomSourceCommit ||
				status.BundleFlavor != tc.bundleFlavor {
				t.Fatalf("pinned metadata = %+v, want pinned %q (%s)", status, customPinnedID, testCustomVersion)
			}
			if status.ActiveGatewayArtifact.ArtifactID == status.PinnedGatewayArtifactID {
				t.Fatal("expected active and pinned artifact IDs to differ on stale persistent volume")
			}
			if slices.Contains(status.Capabilities, protocol.CapabilityPrepareUpdate) ||
				slices.Contains(status.Capabilities, protocol.CapabilityActivateUpdate) {
				t.Fatalf("stale volume custom bundle must still omit update capabilities: %v", status.Capabilities)
			}

			// 2. GET /v1/runtime/artifact truthfully exposes active acquired official digest vs custom pinned digest.
			artReq := httptest.NewRequest(http.MethodGet, artifactStatusPath, nil)
			artReq.Header.Set("Authorization", "Bearer runtime-token")
			artRec := httptest.NewRecorder()
			rh.ServeHTTP(artRec, artReq)
			if artRec.Code != http.StatusOK {
				t.Fatalf("GET /v1/runtime/artifact = %d (%s)", artRec.Code, artRec.Body.String())
			}
			var artStatus lifecycle.ArtifactStatusResponse
			if err := json.Unmarshal(artRec.Body.Bytes(), &artStatus); err != nil {
				t.Fatalf("decode artifact status: %v", err)
			}
			if artStatus.Active == nil || artStatus.Active.ArtifactID != staleOfficialID || artStatus.Active.Origin != lifecycle.ArtifactOriginAcquired {
				t.Fatalf("artifact active = %+v, want stale acquired %q", artStatus.Active, staleOfficialID)
			}
			if artStatus.Pinned.ArtifactID != customPinnedID || artStatus.Pinned.Version != testCustomVersion ||
				artStatus.Pinned.SourceType != artifact.SourceTypeCustomPinned || artStatus.Pinned.SourceCommit != testCustomSourceCommit {
				t.Fatalf("artifact pinned = %+v, want custom %q", artStatus.Pinned, customPinnedID)
			}
			if artStatus.Required || !artStatus.PairedUpgradeOnly || artStatus.AdoptBaselineAvailable || artStatus.BaselineUpgradeAvailable {
				t.Fatalf("unexpected artifact status flags in custom mode: %+v", artStatus)
			}

			// 3. Attempting official acquisition, upload, adopt-baseline, prepare, or activate fails closed with 409.
			acqReq := httptest.NewRequest(http.MethodPost, artifactAcquirePath, strings.NewReader(`{"source":"github"}`))
			acqReq.Header.Set("Authorization", "Bearer runtime-token")
			acqRec := httptest.NewRecorder()
			rh.ServeHTTP(acqRec, acqReq)
			assertArtifactCustomBundleConflict(t, acqRec, "stale volume acquire")

			adoptReq := httptest.NewRequest(http.MethodPost, artifactAdoptBaselinePath, strings.NewReader(fmt.Sprintf(`{"expectedActiveArtifactId":%q}`, staleOfficialID)))
			adoptReq.Header.Set("Authorization", "Bearer runtime-token")
			adoptRec := httptest.NewRecorder()
			rh.ServeHTTP(adoptRec, adoptReq)
			assertArtifactCustomBundleConflict(t, adoptRec, "stale volume adopt-baseline")

			prepReq := httptest.NewRequest(http.MethodPost, "/v1/runtime/operations/prepare-update", strings.NewReader(fmt.Sprintf(
				`{"operationId":"stale-prep","expectedRuntimeIdentity":"runtime-01","expectedRuntimeGeneration":41,"expectedActiveArtifactId":%q,"targetVersion":"8.1.30"}`,
				staleOfficialID,
			)))
			prepReq.Header.Set("Authorization", "Bearer runtime-token")
			prepRec := httptest.NewRecorder()
			rh.ServeHTTP(prepRec, prepReq)
			assertProtocolCustomBundleConflict(t, prepRec, "stale volume prepare-update")

			// 4. Persistent volume selection.json is untouched and zero official index calls occurred.
			selectionAfter, err := os.ReadFile(filepath.Join(selectionRoot, "selection.json"))
			if err != nil || !bytes.Equal(selectionBefore, selectionAfter) {
				t.Fatalf("selection.json was mutated during custom bundle stale detection: err=%v", err)
			}
			if officialSource.probeCalls.Load() != 0 || officialSource.downloadCalls.Load() != 0 {
				t.Fatalf("stale volume leaked official network calls: probe=%d download=%d",
					officialSource.probeCalls.Load(), officialSource.downloadCalls.Load())
			}
		})
	}
}

func TestCustomBundleTamperedBundledBinaryReportsTruthfulMismatch(t *testing.T) {
	dir := t.TempDir()
	supervisorRoot := filepath.Join(dir, "supervisor")
	cpaExe := filepath.Join(dir, "cli-proxy-api")
	manifestPath := filepath.Join(dir, "cpa-artifact.json")

	actualBytes := []byte("#!/bin/sh\necho tampered-or-stale-binary\n")
	if err := os.WriteFile(cpaExe, actualBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	actualSum := sha256.Sum256(actualBytes)
	actualID := artifact.ID("sha256:" + hex.EncodeToString(actualSum[:]))
	pinnedID := artifact.ID("sha256:" + strings.Repeat("e", 64))
	writeCustomPinnedManifest(t, manifestPath, testCustomVersion, pinnedID)

	cfg := loadTestConfig(t, fixedGeneration(41))
	cfg.journalPath = filepath.Join(supervisorRoot, "operations.sqlite")
	cfg.cpaExecutable = cpaExe
	cfg.cpaArtifactManifest = manifestPath
	cfg.bundleFlavor = artifact.BundleFlavorFullCustom
	cfg.cpaAddr = unreadyCPAAddr(t)

	rh, err := newRuntimeHandler(t.Context(), cfg)
	if err != nil {
		t.Fatalf("newRuntimeHandler(tampered bundled) error = %v", err)
	}
	t.Cleanup(func() { _ = rh.Close() })
	if err := enableArtifactRoutes(cfg, rh, lifecycle.WithAcquisitionPlatform("linux", "amd64")); err != nil {
		t.Fatalf("enableArtifactRoutes(tampered bundled) error = %v", err)
	}

	code, raw, status := requestExtendedRuntime(t, rh, "/v1/runtime/status", true)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/runtime/status = %d (%s)", code, string(raw))
	}
	if status.ActiveGatewayArtifact == nil || status.ActiveGatewayArtifact.ArtifactID != actualID ||
		status.ActiveGatewayArtifact.Version != "" || status.ActiveGatewayArtifact.SourceType != "" {
		t.Fatalf("tampered activeGatewayArtifact = %+v, want actual digest %q with withheld metadata", status.ActiveGatewayArtifact, actualID)
	}
	if status.PinnedGatewayArtifactID != pinnedID || status.SourceType != artifact.SourceTypeCustomPinned ||
		status.BundleFlavor != artifact.BundleFlavorFullCustom {
		t.Fatalf("tampered status pinned fields = %+v", status)
	}

	artReq := httptest.NewRequest(http.MethodGet, artifactStatusPath, nil)
	artReq.Header.Set("Authorization", "Bearer runtime-token")
	artRec := httptest.NewRecorder()
	rh.ServeHTTP(artRec, artReq)
	if artRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/runtime/artifact = %d (%s)", artRec.Code, artRec.Body.String())
	}
	var artStatus lifecycle.ArtifactStatusResponse
	if err := json.Unmarshal(artRec.Body.Bytes(), &artStatus); err != nil {
		t.Fatal(err)
	}
	if artStatus.Active == nil || artStatus.Active.ArtifactID != actualID || artStatus.Active.Origin != lifecycle.ArtifactOriginBundled ||
		artStatus.Pinned.ArtifactID != pinnedID || !artStatus.PairedUpgradeOnly || artStatus.BundledAvailable {
		t.Fatalf("tampered artifact status = %+v", artStatus)
	}
}
