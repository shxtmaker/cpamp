package cpaext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
)

func TestPinnedArtifactManifestValidation(t *testing.T) {
	const (
		validID     = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		validCommit = "eee60bb774b69958a2d3c0aa85ee7980350849fa"
	)

	// Official 4-field manifest remains valid.
	official, err := ParsePinnedArtifactManifest([]byte(fmt.Sprintf(
		`{"schemaVersion":1,"engine":"cpa","version":"8.1.29","artifactId":%q}`, validID,
	)))
	if err != nil || official.IsCustomPinned() || official.SourceType != "" {
		t.Fatalf("ParsePinnedArtifactManifest(official) = %+v, %v", official, err)
	}

	// Custom-pinned Dockerfile manifest parses cleanly.
	custom, err := ParsePinnedArtifactManifest([]byte(fmt.Sprintf(
		`{"schemaVersion":1,"engine":"cpa","version":"8.1.29-custom.eee60bb774b6","artifactId":%q,"sourceType":"custom-pinned","sourceRepo":"https://github.com/shxtmaker/CLIProxyAPI","sourceCommit":%q,"requiredCapabilities":["lease_guard_v1","diagnostic_binding_v1","group_binding_guard_v1"]}`,
		validID, validCommit,
	)))
	if err != nil || !custom.IsCustomPinned() || custom.SourceCommit != validCommit || len(custom.RequiredCapabilities) != 3 {
		t.Fatalf("ParsePinnedArtifactManifest(custom) = %+v, %v", custom, err)
	}

	// Invalid manifests fail closed.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "unknown field", raw: fmt.Sprintf(`{"schemaVersion":1,"engine":"cpa","version":"8.1.29","artifactId":%q,"extra":1}`, validID)},
		{name: "invalid sourceType", raw: fmt.Sprintf(`{"schemaVersion":1,"engine":"cpa","version":"8.1.29","artifactId":%q,"sourceType":"local-unpinned"}`, validID)},
		{name: "invalid sourceCommit", raw: fmt.Sprintf(`{"schemaVersion":1,"engine":"cpa","version":"8.1.29","artifactId":%q,"sourceType":"custom-pinned","sourceCommit":"short"}`, validID)},
		{name: "official repo impersonation", raw: fmt.Sprintf(`{"schemaVersion":1,"engine":"cpa","version":"8.1.29","artifactId":%q,"sourceType":"custom-pinned","sourceRepo":"https://github.com/router-for-me/CLIProxyAPI","sourceCommit":%q}`, validID, validCommit)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParsePinnedArtifactManifest([]byte(tc.raw)); err == nil {
				t.Fatalf("expected invalid manifest (%s) to fail", tc.name)
			}
		})
	}
}

func TestAuthorityBundleIntegritySelfCheckLocksObserveOnMismatchOrMissingCap(t *testing.T) {
	const (
		pinnedDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		staleDigest  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		commitSHA    = "eee60bb774b69958a2d3c0aa85ee7980350849fa"
	)

	manifestPath := filepath.Join(t.TempDir(), "cpa-artifact.json")
	if err := os.WriteFile(manifestPath, []byte(fmt.Sprintf(
		`{"schemaVersion":1,"engine":"cpa","version":"8.1.29-custom.eee60bb774b6","artifactId":%q,"sourceType":"custom-pinned","sourceRepo":"https://github.com/shxtmaker/CLIProxyAPI","sourceCommit":%q,"requiredCapabilities":["lease_guard_v1","diagnostic_binding_v1","group_binding_guard_v1"]}`,
		pinnedDigest, commitSHA,
	)), 0o600); err != nil {
		t.Fatal(err)
	}

	var writeCalls atomic.Int32
	currentCaps := CapabilitiesDTO{
		ServerID:          "srv-custom-1",
		IdentityPersisted: true,
		BootID:            "boot-custom-1",
		ContractVersion:   "v1",
		AppliedRev:        1,
		Capabilities: []string{
			CapGroupRoutingV1,
			CapGroupBindingGuardV1,
			CapRuntimeLeaseV1,
			CapLeaseGuardV1,
			CapQuotaReadV1,
			CapDiagnosticRunV1,
			CapDiagnosticBindingV1,
		},
	}
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(HeaderServerID, currentCaps.ServerID)
		if r.URL.Path == CapabilitiesPath && r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(currentCaps)
			return
		}
		writeCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer cpaSrv.Close()

	rtStatus := model.RuntimeObservedStatus{
		Identity:                "embedded-default",
		Generation:              1,
		ProtocolVersion:         "v1",
		State:                   model.RuntimeStateReady,
		CPAObservedVersion:      "8.1.29",
		ActiveGatewayArtifact:   &model.ActiveGatewayArtifact{Engine: "cpa", ArtifactID: staleDigest, Version: "8.1.29"},
		PinnedGatewayArtifactID: pinnedDigest,
		PinnedGatewayVersion:    "8.1.29-custom.eee60bb774b6",
		SourceType:              SourceTypeCustomPinned,
		SourceCommit:            commitSHA,
		BundleFlavor:            BundleFlavorFullCustom,
	}
	var rtErr error

	auth := NewAuthority(AuthorityConfig{
		WritePolicy:              AllGuardedWritePolicy(),
		RequireConfirmedSnapshot: true,
		HTTPClient:               cpaSrv.Client(),
		ResolvePosture: func(context.Context) (PostureState, error) {
			return PostureState{
				Mode:                 ModeManaged,
				InstallationID:       "inst-1",
				ConnectionID:         "conn-1",
				ConnectionEpoch:      1,
				ProductComplete:      true,
				ManagedBaseURL:       cpaSrv.URL,
				ManagedManagementKey: "mgmt-secret",
			}, nil
		},
		BundleIntegrityCheck: func(ctx context.Context, posture PostureState, caps CapabilitiesDTO, supported bool) BundleIntegrityCheckResult {
			return EvaluateBundleIntegrity(ctx, BundleIntegrityInput{
				Mode:            posture.Mode,
				EnvBundleFlavor: BundleFlavorFullCustom,
				ManifestPath:    manifestPath,
				RuntimeStatus:   func(context.Context) (model.RuntimeObservedStatus, error) { return rtStatus, rtErr },
				Supported:       supported,
				Caps:            caps,
			})
		},
	})

	// 1. Stale digest forces observe read-only + custom_bundle_binary_mismatch + zero writes.
	snap, err := auth.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot(stale digest) error = %v", err)
	}
	if snap.Writable || snap.WriteMode != WriteModeObserve || snap.ReadOnlyReason != ReasonCustomBundleBinaryMismatch || len(snap.AllowedActions) != 0 {
		t.Fatalf("stale digest snapshot = %+v", snap)
	}
	if _, err := auth.DoGuardedWrite(t.Context(), WriteGuardSpec{
		Action:                  ActionQuotaAuto,
		RequiredCapabilities:    []string{CapLeaseGuardV1},
		ExpectedServerID:        "srv-custom-1",
		ExpectedBootID:          "boot-custom-1",
		ExpectedConnectionEpoch: Uint64Ptr(1),
		RequirePersisted:        true,
		StrictGuard:             true,
	}, ManagementRequest{Method: http.MethodPut, Path: "/v8/management/extensions/runtime-overrides/slot-1", Body: []byte(`{}`)}); !errors.Is(err, ErrWriteModeObserve) {
		t.Fatalf("DoGuardedWrite(stale digest) error = %v, want ErrWriteModeObserve", err)
	}
	if writeCalls.Load() != 0 {
		t.Fatalf("stale digest leaked %d remote writes", writeCalls.Load())
	}

	// 2. Unreachable supervisor status fails closed with custom_bundle_integrity_unverified.
	rtErr = errors.New("supervisor unavailable")
	snapUnverified, err := auth.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot(supervisor err) error = %v", err)
	}
	if snapUnverified.Writable || snapUnverified.WriteMode != WriteModeObserve || snapUnverified.ReadOnlyReason != ReasonCustomBundleIntegrityUnverified || len(snapUnverified.AllowedActions) != 0 {
		t.Fatalf("unverified snapshot = %+v", snapUnverified)
	}

	// 3. Matching digest but missing diagnostic_binding_v1 forces custom_bundle_capability_missing.
	rtErr = nil
	rtStatus.ActiveGatewayArtifact = &model.ActiveGatewayArtifact{
		Engine:       "cpa",
		ArtifactID:   pinnedDigest,
		Version:      "8.1.29-custom.eee60bb774b6",
		SourceType:   SourceTypeCustomPinned,
		SourceCommit: commitSHA,
	}
	rtStatus.CPAObservedVersion = "8.1.29-custom.eee60bb774b6"
	currentCaps.Capabilities = []string{CapGroupRoutingV1, CapGroupBindingGuardV1, CapRuntimeLeaseV1, CapLeaseGuardV1, CapQuotaReadV1}
	snapMissingCap, err := auth.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot(missing cap) error = %v", err)
	}
	if snapMissingCap.Writable || snapMissingCap.WriteMode != WriteModeObserve || snapMissingCap.ReadOnlyReason != ReasonCustomBundleCapabilityMissing || len(snapMissingCap.AllowedActions) != 0 {
		t.Fatalf("missing cap snapshot = %+v", snapMissingCap)
	}

	// 4. Matching digest + persisted identity + all 3 required capabilities passes integrity check.
	currentCaps.Capabilities = append(currentCaps.Capabilities, CapDiagnosticRunV1, CapDiagnosticBindingV1)
	snapOK, err := auth.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot(verified) error = %v", err)
	}
	if !snapOK.Writable || snapOK.WriteMode != WriteModeGuarded || snapOK.ReadOnlyReason != "" || !snapOK.HasAllowedAction(ActionQuotaAuto) {
		t.Fatalf("verified snapshot = %+v", snapOK)
	}
}
