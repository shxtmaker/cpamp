package cpaupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	runtimeservice "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/runtime"
)

type customBundleBaselineStub struct {
	adoptCalls int
}

func (b *customBundleBaselineStub) Status(context.Context) (runtimeservice.ArtifactStatus, error) {
	return runtimeservice.ArtifactStatus{
		SchemaVersion:            1,
		Pinned:                   runtimeservice.ArtifactPinned{Version: "8.1.29-custom.eee60bb774b6", ArtifactID: testArtifactID, SourceType: model.CPASourceTypeCustomPinned},
		Active:                   &runtimeservice.ArtifactActive{ArtifactID: testArtifactID, Origin: "bundled"},
		Required:                 false,
		BundledAvailable:         true,
		AdoptBaselineAvailable:   true, // Service must suppress this in custom bundle mode.
		BaselineUpgradeAvailable: true,
		BundleFlavor:             model.BundleFlavorFullCustom,
		PairedUpgradeOnly:        true,
	}, nil
}

func (b *customBundleBaselineStub) AdoptBundledBaseline(context.Context, string) (runtimeservice.ArtifactStatus, error) {
	b.adoptCalls++
	return runtimeservice.ArtifactStatus{}, nil
}

func TestCustomBundleDisablesStandaloneCPAUpdatesViaAllDetectionPaths(t *testing.T) {
	const customCommit = "eee60bb774b69958a2d3c0aa85ee7980350849fa"
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

	seedFreshDiscovery, err := json.Marshal(DiscoveryState{
		SchemaVersion: 1,
		LastAttemptAt: now,
		LastSuccessAt: now,
		TargetVersion: "8.3.7",
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name           string
		envFlavor      string
		writeManifest  bool
		statusCustom   bool
		seedDiscovery  []byte
		expectedReason string
	}{
		{
			name:           "CPAMP_BUNDLE_FLAVOR=full-custom",
			envFlavor:      model.BundleFlavorFullCustom,
			seedDiscovery:  seedFreshDiscovery,
			expectedReason: CodeCustomBundlePairedUpgradeOnly,
		},
		{
			name:           "pinned cpa-artifact.json sourceType=custom-pinned",
			writeManifest:  true,
			seedDiscovery:  seedFreshDiscovery,
			expectedReason: CodeCustomBundlePairedUpgradeOnly,
		},
		{
			name:           "supervisor status sourceType=custom-pinned with empty discovery",
			statusCustom:   true,
			seedDiscovery:  nil,
			expectedReason: CodeCustomBundlePairedUpgradeOnly,
		},
		{
			name:           "supervisor status sourceType=custom-pinned with seeded discovery",
			statusCustom:   true,
			seedDiscovery:  seedFreshDiscovery,
			expectedReason: CodeCustomBundlePairedUpgradeOnly,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(cpaext.EnvBundleFlavor, tc.envFlavor)
			if tc.writeManifest {
				manifestPath := filepath.Join(t.TempDir(), "cpa-artifact.json")
				raw := fmt.Sprintf(
					`{"schemaVersion":1,"engine":"cpa","version":"8.1.29-custom.eee60bb774b6","artifactId":%q,"sourceType":"custom-pinned","sourceRepo":"https://github.com/shxtmaker/CLIProxyAPI","sourceCommit":%q}`,
					testArtifactID, customCommit,
				)
				if err := os.WriteFile(manifestPath, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv(cpaext.EnvCPAArtifactManifest, manifestPath)
			} else {
				t.Setenv(cpaext.EnvCPAArtifactManifest, "")
			}

			rtStatus := mutationReadyStatus("8.1.29", testArtifactID, model.RuntimeCapabilityPrepareUpdate, model.RuntimeCapabilityActivateUpdate)
			if tc.statusCustom {
				rtStatus.SourceType = model.CPASourceTypeCustomPinned
				rtStatus.SourceCommit = customCommit
				rtStatus.PinnedGatewayArtifactID = testArtifactID
				rtStatus.BundleFlavor = model.BundleFlavorFullCustom
				rtStatus.Capabilities = model.RuntimeCapabilities{model.RuntimeCapabilityStart, model.RuntimeCapabilityStop, model.RuntimeCapabilityRestart}
			}

			client := &mutationRuntime{status: rtStatus}
			baseline := &customBundleBaselineStub{}
			source := &fakeSource{target: "8.9.9"}
			svc := New(&memoryStore{data: tc.seedDiscovery}, client, model.RuntimeModeEmbedded).
				WithArtifactClient(baseline).
				WithProductCompleteProbe(completedInstallProbe)
			svc.source = source
			svc.now = func() time.Time { return now }

			// 1. Check() never fetches official release index and reports StateUnsupported + reason.
			checked, err := svc.Check(t.Context())
			if err != nil {
				t.Fatalf("Check() error = %v", err)
			}
			if checked.State != StateUnsupported || checked.Reason != tc.expectedReason ||
				checked.PrepareSupported || checked.ActivateSupported || checked.Actionable {
				t.Fatalf("Check() status = %+v", checked)
			}
			if checked.Baseline == nil || checked.Baseline.AdoptBaselineAvailable || checked.Baseline.BaselineUpgradeAvailable {
				t.Fatalf("Check() baseline must disable standalone baseline actions: %+v", checked.Baseline)
			}
			if source.requests.Load() != 0 {
				t.Fatalf("Check() fetched official index %d times, want 0", source.requests.Load())
			}

			// 2. Status() reports StateUnsupported + custom_bundle_paired_upgrade_only.
			status, err := svc.Status(t.Context())
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			if status.State != StateUnsupported || status.Reason != tc.expectedReason ||
				status.PrepareSupported || status.ActivateSupported || status.Actionable {
				t.Fatalf("Status() = %+v", status)
			}

			// 3. Prepare, PrepareUpload, Activate, and AdoptBaseline all fail closed with Conflict custom_bundle_paired_upgrade_only.
			req := validMutationRequest()
			if _, err := svc.Prepare(t.Context(), req); err == nil {
				t.Fatal("Prepare() unexpectedly succeeded")
			} else if kind, code, ok := MutationErrorDetails(err); !ok || kind != MutationErrorConflict || code != CodeCustomBundlePairedUpgradeOnly {
				t.Fatalf("Prepare() error = (%q, %q, %v), want conflict/%s", kind, code, ok, CodeCustomBundlePairedUpgradeOnly)
			}
			if _, err := svc.PrepareUpload(t.Context(), req, strings.NewReader("archive"), 7); err == nil {
				t.Fatal("PrepareUpload() unexpectedly succeeded")
			} else if kind, code, ok := MutationErrorDetails(err); !ok || kind != MutationErrorConflict || code != CodeCustomBundlePairedUpgradeOnly {
				t.Fatalf("PrepareUpload() error = (%q, %q, %v), want conflict/%s", kind, code, ok, CodeCustomBundlePairedUpgradeOnly)
			}
			if _, err := svc.Activate(t.Context(), req); err == nil {
				t.Fatal("Activate() unexpectedly succeeded")
			} else if kind, code, ok := MutationErrorDetails(err); !ok || kind != MutationErrorConflict || code != CodeCustomBundlePairedUpgradeOnly {
				t.Fatalf("Activate() error = (%q, %q, %v), want conflict/%s", kind, code, ok, CodeCustomBundlePairedUpgradeOnly)
			}
			if _, err := svc.AdoptBaseline(t.Context(), testArtifactID); err == nil {
				t.Fatal("AdoptBaseline() unexpectedly succeeded")
			} else if kind, code, ok := MutationErrorDetails(err); !ok || kind != MutationErrorConflict || code != CodeCustomBundlePairedUpgradeOnly {
				t.Fatalf("AdoptBaseline() error = (%q, %q, %v), want conflict/%s", kind, code, ok, CodeCustomBundlePairedUpgradeOnly)
			}

			if client.prepareCalls.Load() != 0 || client.activateCalls.Load() != 0 || baseline.adoptCalls != 0 || source.requests.Load() != 0 {
				t.Fatalf("blocked mutations leaked calls: prepare=%d activate=%d adopt=%d source=%d",
					client.prepareCalls.Load(), client.activateCalls.Load(), baseline.adoptCalls, source.requests.Load())
			}
		})
	}
}
