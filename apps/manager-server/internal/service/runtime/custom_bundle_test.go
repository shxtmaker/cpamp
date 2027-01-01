package runtime

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
)

func TestEmbeddedAndArtifactClientsDecodeCustomBundleMetadataAnd409(t *testing.T) {
	const (
		activeDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		pinnedDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		commitSHA    = "eee60bb774b69958a2d3c0aa85ee7980350849fa"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case embeddedRuntimeStatusPath:
			_, _ = w.Write([]byte(`{
				"protocolVersion":"v1",
				"runtimeIdentity":"embedded-default",
				"runtimeGeneration":41,
				"state":"ready",
				"cpaObservedVersion":"8.1.29",
				"activeGatewayArtifact":{"engine":"cpa","artifactId":"` + activeDigest + `","version":"8.1.29"},
				"pinnedGatewayArtifactId":"` + pinnedDigest + `",
				"pinnedGatewayVersion":"8.1.29-custom.eee60bb774b6",
				"sourceType":"custom-pinned",
				"sourceCommit":"` + commitSHA + `",
				"bundleFlavor":"full-custom",
				"capabilities":["start","stop","restart","observe_update_operation","stage_destination"]
			}`))
		case embeddedRuntimePrepareUpdatePath, embeddedRuntimePrepareUpdateUploadPath, embeddedRuntimeActivateUpdatePath:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"custom_bundle_paired_upgrade_only","message":"standalone official CPA updates are disabled in custom bundle mode"}}`))
		case artifactStatusPath:
			_, _ = w.Write([]byte(`{
				"schemaVersion":1,
				"pinned":{"version":"8.1.29-custom.eee60bb774b6","artifactId":"` + pinnedDigest + `","sourceType":"custom-pinned","sourceCommit":"` + commitSHA + `"},
				"active":{"artifactId":"` + activeDigest + `","origin":"acquired"},
				"required":false,
				"operation":null,
				"bundledAvailable":true,
				"bundleFlavor":"full-custom",
				"pairedUpgradeOnly":true
			}`))
		case artifactAcquirePath, artifactUploadPath, artifactProbePath, artifactAdoptBaselinePath:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"custom_bundle_paired_upgrade_only","reason":"standalone official CPA updates are disabled in custom bundle mode"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rtClient := NewEmbeddedClient(srv.URL, "runtime-token")
	status, err := rtClient.Status(t.Context())
	if err != nil {
		t.Fatalf("EmbeddedClient.Status() error = %v", err)
	}
	if !status.IsCustomBundle() ||
		status.ActiveGatewayArtifact == nil || status.ActiveGatewayArtifact.ArtifactID != activeDigest ||
		status.PinnedGatewayArtifactID != pinnedDigest ||
		status.PinnedGatewayVersion != "8.1.29-custom.eee60bb774b6" ||
		status.SourceType != model.CPASourceTypeCustomPinned ||
		status.SourceCommit != commitSHA ||
		status.BundleFlavor != model.BundleFlavorFullCustom {
		t.Fatalf("decoded status = %+v", status)
	}

	prepReq := model.RuntimePrepareUpdateRequest{
		RuntimeMutationRequest: model.RuntimeMutationRequest{
			OperationID:               "op-1",
			ExpectedRuntimeIdentity:   "embedded-default",
			ExpectedRuntimeGeneration: 41,
		},
		ExpectedActiveArtifactID: activeDigest,
		TargetVersion:            "8.1.30",
	}
	if _, err := rtClient.PrepareUpdate(t.Context(), prepReq); err == nil {
		t.Fatal("PrepareUpdate() unexpectedly succeeded")
	} else if code, ok := ErrorCode(err); !ok || code != ProtocolErrorCustomBundlePairedUpgradeOnly {
		t.Fatalf("PrepareUpdate() error = %v, want %q", err, ProtocolErrorCustomBundlePairedUpgradeOnly)
	}
	if _, err := rtClient.PrepareUpdateUpload(t.Context(), prepReq, bytes.NewReader([]byte("gz")), 2); err == nil {
		t.Fatal("PrepareUpdateUpload() unexpectedly succeeded")
	} else if code, ok := ErrorCode(err); !ok || code != ProtocolErrorCustomBundlePairedUpgradeOnly {
		t.Fatalf("PrepareUpdateUpload() error = %v, want %q", err, ProtocolErrorCustomBundlePairedUpgradeOnly)
	}
	if _, err := rtClient.ActivateUpdate(t.Context(), model.RuntimeActivateUpdateRequest{
		RuntimeMutationRequest:   prepReq.RuntimeMutationRequest,
		ExpectedActiveArtifactID: activeDigest,
		TargetVersion:            "8.1.30",
	}); err == nil {
		t.Fatal("ActivateUpdate() unexpectedly succeeded")
	} else if code, ok := ErrorCode(err); !ok || code != ProtocolErrorCustomBundlePairedUpgradeOnly {
		t.Fatalf("ActivateUpdate() error = %v, want %q", err, ProtocolErrorCustomBundlePairedUpgradeOnly)
	}

	artClient := NewArtifactClient(srv.URL, "runtime-token")
	artStatus, err := artClient.Status(t.Context())
	if err != nil {
		t.Fatalf("ArtifactClient.Status() error = %v", err)
	}
	if !artStatus.PairedUpgradeOnly || artStatus.BundleFlavor != model.BundleFlavorFullCustom ||
		artStatus.Pinned.ArtifactID != pinnedDigest || artStatus.Pinned.SourceType != model.CPASourceTypeCustomPinned ||
		artStatus.Pinned.SourceCommit != commitSHA || artStatus.Active == nil || artStatus.Active.ArtifactID != activeDigest {
		t.Fatalf("decoded artifact status = %+v", artStatus)
	}

	if _, err := artClient.Acquire(t.Context(), "github", ""); err == nil {
		t.Fatal("ArtifactClient.Acquire() unexpectedly succeeded")
	} else if code, httpStatus, ok := ArtifactErrorCode(err); !ok || code != ArtifactCodeCustomBundlePairedUpgradeOnly || httpStatus != http.StatusConflict {
		t.Fatalf("Acquire error = (%q, %d, %v), want 409 %q", code, httpStatus, ok, ArtifactCodeCustomBundlePairedUpgradeOnly)
	}
	if _, err := artClient.Upload(t.Context(), bytes.NewReader([]byte("gz")), 2); err == nil {
		t.Fatal("ArtifactClient.Upload() unexpectedly succeeded")
	} else if code, httpStatus, ok := ArtifactErrorCode(err); !ok || code != ArtifactCodeCustomBundlePairedUpgradeOnly || httpStatus != http.StatusConflict {
		t.Fatalf("Upload error = (%q, %d, %v), want 409 %q", code, httpStatus, ok, ArtifactCodeCustomBundlePairedUpgradeOnly)
	}
	if _, err := artClient.Probe(t.Context()); err == nil {
		t.Fatal("ArtifactClient.Probe() unexpectedly succeeded")
	} else if code, httpStatus, ok := ArtifactErrorCode(err); !ok || code != ArtifactCodeCustomBundlePairedUpgradeOnly || httpStatus != http.StatusConflict {
		t.Fatalf("Probe error = (%q, %d, %v), want 409 %q", code, httpStatus, ok, ArtifactCodeCustomBundlePairedUpgradeOnly)
	}
	if _, err := artClient.AdoptBundledBaseline(t.Context(), activeDigest); err == nil {
		t.Fatal("ArtifactClient.AdoptBundledBaseline() unexpectedly succeeded")
	} else if code, httpStatus, ok := ArtifactErrorCode(err); !ok || code != ArtifactCodeCustomBundlePairedUpgradeOnly || httpStatus != http.StatusConflict {
		t.Fatalf("AdoptBundledBaseline error = (%q, %d, %v), want 409 %q", code, httpStatus, ok, ArtifactCodeCustomBundlePairedUpgradeOnly)
	}
}
