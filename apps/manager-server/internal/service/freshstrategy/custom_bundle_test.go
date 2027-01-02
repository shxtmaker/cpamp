package freshstrategy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/domain/bootstrap"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/security"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpa"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

func validCustomPinnedManifest(artifactID string) cpaext.PinnedArtifactManifest {
	return cpaext.PinnedArtifactManifest{
		SchemaVersion:        1,
		Engine:               "cpa",
		Version:              "8.1.29-custom.5a5d6963cafe",
		ArtifactID:           artifactID,
		SourceType:           cpaext.SourceTypeCustomPinned,
		SourceRepo:           "https://github.com/shxtmaker/CLIProxyAPI",
		SourceCommit:         "5a5d6963cafe3cca4caf1e606c85e5130a54b9a4",
		RequiredCapabilities: append([]string(nil), cpaext.CustomBundleRequiredCapabilities...),
	}
}

func TestNewProductionForCustomBundleRebindsManagedConsumersAndPreservesExternal(t *testing.T) {
	customArtifact := model.RuntimeArtifactID("sha256:" + strings.Repeat("6", 64))
	manifest := validCustomPinnedManifest(string(customArtifact))

	svc := NewProductionForCustomBundle(Options{
		Qualification: bootstrap.CPAQualification{
			ManagementGeneration:         "v8",
			ArtifactQualified:            true,
			RequiredProfileQualified:     true,
			StagingV8TransitionQualified: true,
		},
		QualifiedArtifactID: model.RuntimeArtifactID("sha256:" + strings.Repeat("f", 64)),
	}, manifest)

	// Injected options must still be discarded just like NewProduction.
	if svc.options.Qualification.ArtifactQualified || svc.options.QualifiedArtifactID != "" {
		t.Fatalf("injected options were not discarded: %+v", svc.options)
	}

	officialSvc := NewProduction(Options{})
	if len(svc.consumers) != len(officialSvc.consumers) || len(svc.consumers) == 0 {
		t.Fatalf("consumer count mismatch: custom=%d official=%d", len(svc.consumers), len(officialSvc.consumers))
	}

	for key, official := range officialSvc.consumers {
		got, ok := svc.consumers[key]
		if !ok {
			t.Fatalf("missing consumer %+v in custom bundle service", key)
		}
		if got.Qualification != official.Qualification {
			t.Fatalf("qualification changed for %+v: got %+v want %+v", key, got.Qualification, official.Qualification)
		}
		if key.Strategy == bootstrap.ConnectExternal {
			if got.ArtifactID != "" {
				t.Fatalf("ConnectExternal must keep empty ArtifactID, got %q", got.ArtifactID)
			}
			continue
		}
		if official.ArtifactID != "" && got.ArtifactID != customArtifact {
			t.Fatalf("consumer %+v ArtifactID = %q, want %q", key, got.ArtifactID, customArtifact)
		}
	}

	// Verify official Linux platforms keep all 3 managed-destination consumers rebound.
	if runtime.GOOS == "linux" {
		for _, key := range []consumerKey{
			{bootstrap.NewManaged, bootstrap.AdoptSourceNone},
			{bootstrap.AdoptExisting, bootstrap.AdoptNetworkExisting},
			{bootstrap.AdoptExisting, bootstrap.AdoptLegacyManaged},
		} {
			if svc.consumers[key].ArtifactID != customArtifact {
				t.Fatalf("linux consumer %+v ArtifactID = %q, want %q", key, svc.consumers[key].ArtifactID, customArtifact)
			}
		}
	}
}

func TestNewProductionForCustomBundleExecutesNewManagedAndRejectsOfficialDigest(t *testing.T) {
	customArtifact := model.RuntimeArtifactID("sha256:" + strings.Repeat("6", 64))
	manifest := validCustomPinnedManifest(string(customArtifact))

	officialSHA, ok := cpa.AcceptedBundledCPABinarySHA256(runtime.GOOS + "/" + runtime.GOARCH)
	if !ok {
		t.Skipf("unsupported test platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	officialArtifact := model.RuntimeArtifactID("sha256:" + officialSHA)

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"config-version":8,"server":{"port":8317},"oauth":{"auth-dir":"auth"},"access":{"api-keys":[]}}`))
	}))
	defer cpaSrv.Close()

	protector, err := security.NewProtector([]byte("custom-bundle-test-data-key-32by"))
	if err != nil {
		t.Fatal(err)
	}

	rt := &managedDestinationRuntime{
		status: model.RuntimeObservedStatus{
			Identity:           "embedded-custom",
			Generation:         3,
			ProtocolVersion:    "v1",
			State:              model.RuntimeStateReady,
			CPAObservedVersion: model.CPAObservedVersion(manifest.Version),
			Capabilities:       model.RuntimeCapabilities{model.RuntimeCapabilityStageDestination, model.RuntimeCapabilityStart},
			ActiveGatewayArtifact: &model.ActiveGatewayArtifact{
				Engine:       "cpa",
				ArtifactID:   customArtifact,
				Version:      manifest.Version,
				SourceType:   model.CPASourceTypeCustomPinned,
				SourceCommit: manifest.SourceCommit,
			},
			PinnedGatewayArtifactID: customArtifact,
			PinnedGatewayVersion:    manifest.Version,
			SourceType:              model.CPASourceTypeCustomPinned,
			SourceCommit:            manifest.SourceCommit,
			BundleFlavor:            model.BundleFlavorFullCustom,
		},
	}

	svc := NewProductionForCustomBundle(Options{
		Runtime:            rt,
		Protector:          protector,
		DestinationBaseURL: cpaSrv.URL,
		InitialClientKey:   installInitialClientKey(),
	}, manifest)

	op := operation()
	req := Request{
		Strategy:                  bootstrap.NewManaged,
		ExpectedRuntimeIdentity:   rt.status.Identity,
		ExpectedRuntimeGeneration: rt.status.Generation,
		ExpectedArtifactID:        customArtifact,
	}

	// Stage succeeds against the custom pinned artifact.
	staged, err := svc.Execute(context.Background(), op, req)
	if err != nil {
		t.Fatalf("NewManaged stage on custom artifact failed: %v", err)
	}
	if staged.Checkpoint.Stage != "staged" || staged.Checkpoint.TargetArtifactID != string(customArtifact) {
		t.Fatalf("unexpected staged checkpoint: %+v", staged.Checkpoint)
	}

	// Commit succeeds against the custom pinned artifact.
	op.Strategy = staged.Checkpoint
	req.AdoptionCiphertext = staged.AdoptionCiphertext
	committed, err := svc.Execute(context.Background(), op, req)
	if err != nil {
		t.Fatalf("NewManaged commit on custom artifact failed: %v", err)
	}
	if committed.Checkpoint.Stage != "committed" || committed.Connection == nil || committed.InitialClientKey == "" {
		t.Fatalf("unexpected committed result: %+v", committed)
	}

	// Stale official artifact MUST be rejected on the custom-pinned service.
	rt.status.ActiveGatewayArtifact.ArtifactID = officialArtifact
	_, err = svc.Execute(context.Background(), operation(), Request{
		Strategy:                  bootstrap.NewManaged,
		ExpectedRuntimeIdentity:   rt.status.Identity,
		ExpectedRuntimeGeneration: rt.status.Generation,
		ExpectedArtifactID:        officialArtifact,
	})
	var blocker *Blocker
	if !errors.As(err, &blocker) || blocker.Code != "exact_v8_artifact_qualification_required" {
		t.Fatalf("expected exact_v8_artifact_qualification_required for official digest on custom service, got %v", err)
	}

	// Official NewProduction service MUST continue rejecting the custom artifact fail-closed.
	rt.status.ActiveGatewayArtifact.ArtifactID = customArtifact
	officialSvc := NewProduction(Options{
		Runtime:            rt,
		Protector:          protector,
		DestinationBaseURL: cpaSrv.URL,
		InitialClientKey:   installInitialClientKey(),
	})
	_, err = officialSvc.Execute(context.Background(), operation(), Request{
		Strategy:                  bootstrap.NewManaged,
		ExpectedRuntimeIdentity:   rt.status.Identity,
		ExpectedRuntimeGeneration: rt.status.Generation,
		ExpectedArtifactID:        customArtifact,
	})
	if !errors.As(err, &blocker) || blocker.Code != "exact_v8_artifact_qualification_required" {
		t.Fatalf("official NewProduction must reject custom artifact fail-closed, got %v", err)
	}
}

func TestNewProductionForCustomBundleFailsClosedOnInvalidManifest(t *testing.T) {
	customArtifact := "sha256:" + strings.Repeat("6", 64)
	cases := []struct {
		name   string
		mutate func(*cpaext.PinnedArtifactManifest)
	}{
		{
			name: "sourceType official",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.SourceType = cpaext.SourceTypeOfficial
			},
		},
		{
			name: "sourceType empty",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.SourceType = ""
			},
		},
		{
			name: "missing sourceRepo",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.SourceRepo = ""
			},
		},
		{
			name: "official sourceRepo rejected",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.SourceRepo = "https://github.com/router-for-me/CLIProxyAPI"
			},
		},
		{
			name: "non-https sourceRepo",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.SourceRepo = "http://github.com/shxtmaker/CLIProxyAPI"
			},
		},
		{
			name: "missing sourceCommit",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.SourceCommit = ""
			},
		},
		{
			name: "short sourceCommit",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.SourceCommit = "5a5d6963cafe"
			},
		},
		{
			name: "invalid artifactId",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.ArtifactID = "sha256:not-a-valid-digest"
			},
		},
		{
			name: "missing required capability lease_guard_v1",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.RequiredCapabilities = []string{cpaext.CapDiagnosticBindingV1, cpaext.CapGroupBindingGuardV1}
			},
		},
		{
			name: "missing required capability diagnostic_binding_v1",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.RequiredCapabilities = []string{cpaext.CapLeaseGuardV1, cpaext.CapGroupBindingGuardV1}
			},
		},
		{
			name: "missing required capability group_binding_guard_v1",
			mutate: func(m *cpaext.PinnedArtifactManifest) {
				m.RequiredCapabilities = []string{cpaext.CapLeaseGuardV1, cpaext.CapDiagnosticBindingV1}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := validCustomPinnedManifest(customArtifact)
			tc.mutate(&manifest)
			svc := NewProductionForCustomBundle(Options{}, manifest)
			if len(svc.consumers) != 0 {
				t.Fatalf("invalid manifest %q must fail closed with nil consumers, got %d", tc.name, len(svc.consumers))
			}
			_, err := svc.Execute(context.Background(), operation(), Request{
				Strategy:           bootstrap.NewManaged,
				ExpectedArtifactID: model.RuntimeArtifactID(customArtifact),
			})
			var blocker *Blocker
			if !errors.As(err, &blocker) || blocker.Code != "exact_v8_artifact_qualification_required" {
				t.Fatalf("invalid manifest %q Execute() = %v, want exact_v8_artifact_qualification_required", tc.name, err)
			}
		})
	}
}
