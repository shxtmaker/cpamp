package protocol

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/runtime-supervisor/internal/artifact"
	"github.com/seakee/cpa-manager-plus/apps/runtime-supervisor/internal/journal"
	"github.com/seakee/cpa-manager-plus/apps/runtime-supervisor/internal/lifecycle"
	"github.com/seakee/cpa-manager-plus/apps/runtime-supervisor/internal/readiness"
)

func TestCustomBundleProtocolOmitsUpdateCapabilitiesAndReturns409(t *testing.T) {
	const (
		activeID   = artifact.ID("sha256:1111111111111111111111111111111111111111111111111111111111111111")
		pinnedID   = artifact.ID("sha256:2222222222222222222222222222222222222222222222222222222222222222")
		commitSHA  = "eee60bb774b69958a2d3c0aa85ee7980350849fa"
		pinnedVer  = "8.1.29-custom.eee60bb774b6"
		bundleFlav = artifact.BundleFlavorFullCustom
	)
	var called int
	executor := lifecycleFunc{}
	h, err := NewHandler(Config{
		RuntimeIdentity:   "runtime-01",
		RuntimeGeneration: 7,
		Token:             testRuntimeToken,
		Start:             executor,
		Stop:              executor,
		Restart:           executor,
		PrepareUpdate: prepareUpdateFunc(func(context.Context, lifecycle.PrepareUpdateRequest) (journal.Operation, error) {
			called++
			return journal.Operation{}, nil
		}),
		PrepareUpdateUpload: prepareUploadFunc(func(context.Context, lifecycle.PrepareUpdateUploadRequest) (journal.Operation, error) {
			called++
			return journal.Operation{}, nil
		}),
		ActivateUpdate: activateUpdateFunc(func(context.Context, lifecycle.ActivateUpdateRequest) (journal.Operation, error) {
			called++
			return journal.Operation{}, nil
		}),
		Status: statusObserverFunc(func(context.Context) readiness.State { return readiness.Ready }),
		Artifact: artifactStatusObserverFunc(func() *artifact.Observation {
			return &artifact.Observation{
				Engine:     artifact.EngineCPA,
				ArtifactID: activeID,
				Version:    "8.1.29",
			}
		}),
		CustomBundlePairedUpgradeOnly: true,
		BundleFlavor:                  bundleFlav,
		PinnedArtifact: &artifact.Manifest{
			SchemaVersion: artifact.ManifestSchemaVersion,
			Engine:        artifact.EngineCPA,
			Version:       pinnedVer,
			ArtifactID:    pinnedID,
			SourceType:    artifact.SourceTypeCustomPinned,
			SourceCommit:  commitSHA,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Capabilities omit prepare_update and activate_update on both handshake and status.
	for _, path := range []string{handshakePath, statusPath} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+testRuntimeToken)
		req.Header.Set(ArtifactObservationHeader, ArtifactObservationFeature)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d (%s)", path, rec.Code, rec.Body.String())
		}
		var got statusResponse
		decodeResponse(t, rec, &got)
		if slices.Contains(got.Capabilities, CapabilityPrepareUpdate) || slices.Contains(got.Capabilities, CapabilityActivateUpdate) {
			t.Fatalf("GET %s leaked update capabilities: %v", path, got.Capabilities)
		}
		if path == statusPath {
			if got.ActiveGatewayArtifact == nil || got.ActiveGatewayArtifact.ArtifactID != activeID ||
				got.PinnedGatewayArtifactID != pinnedID || got.PinnedGatewayVersion != pinnedVer ||
				got.SourceType != artifact.SourceTypeCustomPinned || got.SourceCommit != commitSHA ||
				got.BundleFlavor != bundleFlav {
				t.Fatalf("custom status response = %+v", got)
			}
		}
	}

	// Legacy status without active-gateway-artifact-v1 header stays strict Runtime14-compatible.
	legacyRec := request(t, h, http.MethodGet, statusPath, testRuntimeToken)
	var legacyMap map[string]any
	if err := json.Unmarshal(legacyRec.Body.Bytes(), &legacyMap); err != nil {
		t.Fatal(err)
	}
	if len(legacyMap) != 6 {
		t.Fatalf("legacy status without feature header leaked extra fields: %+v", legacyMap)
	}

	// All three standalone update endpoints fail closed with 409 custom_bundle_paired_upgrade_only.
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{name: "prepare-update", path: prepareUpdatePath, body: validPrepareUpdateBody},
		{name: "prepare-update/upload", path: PrepareUpdateUploadPath + prepareUploadQuery + string(activeID), body: "archive-bytes"},
		{name: "activate-update", path: activateUpdatePath, body: validActivateUpdateBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+testRuntimeToken)
			rec := &uploadDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict {
				t.Fatalf("%s status = %d, want 409 (%s)", tc.name, rec.Code, rec.Body.String())
			}
			assertErrorCode(t, rec.ResponseRecorder, ErrorCodeCustomBundlePairedUpgradeOnly)
			if len(rec.writeDeadlines) != 0 {
				t.Fatalf("%s extended write deadline despite custom bundle rejection: %v", tc.name, rec.writeDeadlines)
			}
		})
	}
	if called != 0 {
		t.Fatalf("blocked update endpoints invoked underlying executors %d times", called)
	}
}
