package cpaext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
)

const (
	// EnvBundleFlavor identifies the image bundle flavor (e.g. "full-custom").
	EnvBundleFlavor = "CPAMP_BUNDLE_FLAVOR"
	// EnvCPAArtifactManifest points to the image-pinned cpa-artifact.json manifest.
	EnvCPAArtifactManifest = "CPAMP_CPA_ARTIFACT_MANIFEST"
	// DefaultCPAArtifactManifestPath is the standard container path for cpa-artifact.json.
	DefaultCPAArtifactManifestPath = "/usr/local/share/cpamp/runtime/cpa-artifact.json"

	BundleFlavorFullCustom = model.BundleFlavorFullCustom
	SourceTypeOfficial     = model.CPASourceTypeOfficial
	SourceTypeCustomPinned = model.CPASourceTypeCustomPinned

	officialCPARepositoryURL = "https://github.com/router-for-me/CLIProxyAPI"
	maxPinnedManifestBytes   = 16 << 10

	// Custom-bundle integrity failure read-only reasons.
	ReasonCustomBundleBinaryMismatch      = "custom_bundle_binary_mismatch"
	ReasonCustomBundleCapabilityMissing   = "custom_bundle_capability_missing"
	ReasonCustomBundleIntegrityUnverified = "custom_bundle_integrity_unverified"
)

// CustomBundleRequiredCapabilities lists the mandatory Stage 3 extension
// contract capabilities required before any guarded write may open in a paired
// custom bundle deployment.
var CustomBundleRequiredCapabilities = []string{
	CapLeaseGuardV1,
	CapDiagnosticBindingV1,
	CapGroupBindingGuardV1,
}

// PinnedArtifactManifest mirrors the CPAMP-owned cpa-artifact.json schema
// produced by Dockerfile (both official 4-field and custom-pinned manifests).
type PinnedArtifactManifest struct {
	SchemaVersion        int      `json:"schemaVersion"`
	Engine               string   `json:"engine"`
	Version              string   `json:"version"`
	ArtifactID           string   `json:"artifactId"`
	SourceArchiveDigest  string   `json:"sourceArchiveDigest,omitempty"`
	SourceType           string   `json:"sourceType,omitempty"`
	SourceRepo           string   `json:"sourceRepo,omitempty"`
	SourceCommit         string   `json:"sourceCommit,omitempty"`
	RequiredCapabilities []string `json:"requiredCapabilities,omitempty"`
}

// IsCustomPinned reports whether the manifest declares sourceType=custom-pinned.
func (m PinnedArtifactManifest) IsCustomPinned() bool {
	return m.SourceType == SourceTypeCustomPinned
}

// Validate checks canonical schema and field invariants for cpa-artifact.json.
func (m PinnedArtifactManifest) Validate() error {
	if m.SchemaVersion != 1 || m.Engine != "cpa" ||
		strings.TrimSpace(m.Version) == "" || m.Version != strings.TrimSpace(m.Version) ||
		!model.RuntimeArtifactID(m.ArtifactID).IsValid() {
		return errors.New("cpaext: invalid pinned CPA artifact manifest fields")
	}
	switch m.SourceType {
	case "", SourceTypeOfficial, SourceTypeCustomPinned:
	default:
		return fmt.Errorf("cpaext: unsupported pinned CPA sourceType %q", m.SourceType)
	}
	if m.SourceCommit != "" && !isLowerHex40(m.SourceCommit) {
		return fmt.Errorf("cpaext: invalid pinned CPA sourceCommit %q", m.SourceCommit)
	}
	if m.SourceRepo != "" {
		if m.SourceRepo != strings.TrimSpace(m.SourceRepo) ||
			strings.ContainsAny(m.SourceRepo, " \t\r\n\x00") ||
			!strings.HasPrefix(m.SourceRepo, "https://") {
			return fmt.Errorf("cpaext: invalid pinned CPA sourceRepo %q", m.SourceRepo)
		}
		if m.IsCustomPinned() && strings.EqualFold(strings.TrimRight(m.SourceRepo, "/"), officialCPARepositoryURL) {
			return errors.New("cpaext: custom-pinned CPA manifest must not claim official CPA repository")
		}
	}
	for _, capName := range m.RequiredCapabilities {
		if capName == "" || capName != strings.TrimSpace(capName) || strings.ContainsAny(capName, " \t\r\n\x00") {
			return fmt.Errorf("cpaext: invalid pinned CPA requiredCapabilities entry %q", capName)
		}
	}
	return nil
}

func isLowerHex40(value string) bool {
	if len(value) != 40 {
		return false
	}
	for _, ch := range value {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

// ParsePinnedArtifactManifest strictly decodes cpa-artifact.json bytes.
func ParsePinnedArtifactManifest(encoded []byte) (PinnedArtifactManifest, error) {
	if len(encoded) > maxPinnedManifestBytes {
		return PinnedArtifactManifest{}, fmt.Errorf("cpaext: pinned CPA manifest exceeds %d bytes", maxPinnedManifestBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.DisallowUnknownFields()
	var parsed PinnedArtifactManifest
	if err := dec.Decode(&parsed); err != nil {
		return PinnedArtifactManifest{}, fmt.Errorf("cpaext: decode pinned CPA manifest: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return PinnedArtifactManifest{}, errors.New("cpaext: pinned CPA manifest must contain a single JSON value")
	}
	if err := parsed.Validate(); err != nil {
		return PinnedArtifactManifest{}, err
	}
	return parsed, nil
}

// LoadPinnedArtifactManifest reads and strictly validates cpa-artifact.json from path.
func LoadPinnedArtifactManifest(path string) (PinnedArtifactManifest, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return PinnedArtifactManifest{}, errors.New("cpaext: pinned CPA manifest path is empty")
	}
	file, err := os.Open(trimmed)
	if err != nil {
		return PinnedArtifactManifest{}, fmt.Errorf("cpaext: open pinned CPA manifest: %w", err)
	}
	encoded, readErr := io.ReadAll(io.LimitReader(file, maxPinnedManifestBytes+1))
	if err := errors.Join(readErr, file.Close()); err != nil {
		return PinnedArtifactManifest{}, fmt.Errorf("cpaext: read pinned CPA manifest: %w", err)
	}
	return ParsePinnedArtifactManifest(encoded)
}

// IsCustomBundleFlavor reports whether raw equals the full-custom bundle flavor.
func IsCustomBundleFlavor(raw string) bool {
	return strings.TrimSpace(raw) == BundleFlavorFullCustom
}

// IsCustomBundleEnvOrManifest detects custom bundle mode from environment
// configuration or the pinned cpa-artifact.json manifest.
func IsCustomBundleEnvOrManifest(bundleFlavor, manifestPath string) bool {
	if IsCustomBundleFlavor(bundleFlavor) {
		return true
	}
	if trimmed := strings.TrimSpace(manifestPath); trimmed != "" {
		if manifest, err := LoadPinnedArtifactManifest(trimmed); err == nil && manifest.IsCustomPinned() {
			return true
		}
	}
	return false
}

// IsCustomBundleFromEnv detects custom bundle mode using process environment variables.
func IsCustomBundleFromEnv() bool {
	return IsCustomBundleEnvOrManifest(os.Getenv(EnvBundleFlavor), os.Getenv(EnvCPAArtifactManifest))
}

// BundleIntegrityCheckResult summarizes custom-bundle startup and runtime
// integrity verification.
type BundleIntegrityCheckResult struct {
	CustomBundle        bool
	Verified            bool
	ReadOnlyReason      string
	PinnedArtifactID    string
	ActiveArtifactID    string
	SourceType          string
	SourceCommit        string
	BundleFlavor        string
	MissingCapabilities []string
}

// BundleIntegrityChecker is invoked by Authority on startup and every authority
// snapshot / guarded write verification. When CustomBundle is true and Verified
// is false, Authority forces effective write mode to observe read-only with
// empty AllowedActions regardless of CPAMP_EXT_WRITE_MODE.
type BundleIntegrityChecker func(ctx context.Context, posture PostureState, caps CapabilitiesDTO, supported bool) BundleIntegrityCheckResult

// BundleIntegrityInput supplies live Supervisor status, manifest/env settings,
// and observed CPA capabilities to EvaluateBundleIntegrity.
type BundleIntegrityInput struct {
	Mode            GatewayMode
	EnvBundleFlavor string
	ManifestPath    string
	RuntimeStatus   func(ctx context.Context) (model.RuntimeObservedStatus, error)
	Supported       bool
	Caps            CapabilitiesDTO
}

// EvaluateBundleIntegrity enforces V35 custom-bundle consistency in managed mode:
//  1. Active CPA binary digest (from Supervisor status) == pinned cpa-artifact.json digest.
//  2. Persisted CPA server_id and boot_id are present.
//  3. CPA advertises all required Stage 3 capabilities
//     (lease_guard_v1, diagnostic_binding_v1, group_binding_guard_v1).
//
// Any failure locks the effective write posture to observe read-only.
func EvaluateBundleIntegrity(ctx context.Context, input BundleIntegrityInput) BundleIntegrityCheckResult {
	if input.Mode != ModeManaged {
		return BundleIntegrityCheckResult{CustomBundle: false, Verified: true}
	}
	envCustom := IsCustomBundleFlavor(input.EnvBundleFlavor)
	manifestPath := strings.TrimSpace(input.ManifestPath)

	var (
		manifest       PinnedArtifactManifest
		manifestErr    error
		manifestLoaded bool
	)
	if manifestPath != "" {
		manifest, manifestErr = LoadPinnedArtifactManifest(manifestPath)
		manifestLoaded = manifestErr == nil
	} else if envCustom {
		// In container deployments where CPAMP_BUNDLE_FLAVOR=full-custom is set
		// without an explicit CPAMP_CPA_ARTIFACT_MANIFEST override, inspect the
		// standard image path if it exists.
		if info, statErr := os.Stat(DefaultCPAArtifactManifestPath); statErr == nil && !info.IsDir() {
			manifest, manifestErr = LoadPinnedArtifactManifest(DefaultCPAArtifactManifestPath)
			manifestLoaded = manifestErr == nil
			manifestPath = DefaultCPAArtifactManifestPath
		}
	}

	var (
		rtStatus model.RuntimeObservedStatus
		rtErr    error
	)
	if input.RuntimeStatus != nil {
		rtStatus, rtErr = input.RuntimeStatus(ctx)
	} else {
		rtErr = errors.New("runtime supervisor status source is unavailable")
	}

	manifestCustom := manifestLoaded && manifest.IsCustomPinned()
	rtCustom := rtErr == nil && rtStatus.IsCustomBundle()
	isCustomBundle := envCustom || manifestCustom || rtCustom
	if !isCustomBundle {
		return BundleIntegrityCheckResult{CustomBundle: false, Verified: true}
	}

	res := BundleIntegrityCheckResult{
		CustomBundle: true,
		BundleFlavor: strings.TrimSpace(input.EnvBundleFlavor),
	}
	if res.BundleFlavor == "" && rtErr == nil {
		res.BundleFlavor = strings.TrimSpace(rtStatus.BundleFlavor)
	}
	if manifestLoaded {
		res.PinnedArtifactID = manifest.ArtifactID
		res.SourceType = manifest.SourceType
		res.SourceCommit = manifest.SourceCommit
	}
	if rtErr == nil {
		if res.PinnedArtifactID == "" && rtStatus.PinnedGatewayArtifactID.IsValid() {
			res.PinnedArtifactID = string(rtStatus.PinnedGatewayArtifactID)
		}
		if res.SourceType == "" {
			res.SourceType = rtStatus.SourceType
		}
		if res.SourceCommit == "" {
			res.SourceCommit = rtStatus.SourceCommit
		}
		if rtStatus.ActiveGatewayArtifact != nil {
			res.ActiveArtifactID = string(rtStatus.ActiveGatewayArtifact.ArtifactID)
		}
	}

	// (a) Verify running CPA binary digest matches the pinned custom artifact digest.
	if rtErr != nil {
		res.ReadOnlyReason = ReasonCustomBundleIntegrityUnverified
		return res
	}
	if err := rtStatus.Validate(); err != nil {
		res.ReadOnlyReason = ReasonCustomBundleIntegrityUnverified
		return res
	}
	if rtStatus.ActiveGatewayArtifact == nil || !rtStatus.ActiveGatewayArtifact.ArtifactID.IsValid() {
		res.ReadOnlyReason = ReasonCustomBundleIntegrityUnverified
		return res
	}
	activeID := rtStatus.ActiveGatewayArtifact.ArtifactID

	var pinnedID model.RuntimeArtifactID
	if manifestPath != "" {
		if manifestErr != nil {
			res.ReadOnlyReason = ReasonCustomBundleIntegrityUnverified
			return res
		}
		if envCustom && manifest.SourceType != "" && !manifest.IsCustomPinned() {
			res.ReadOnlyReason = ReasonCustomBundleBinaryMismatch
			return res
		}
		pinnedID = model.RuntimeArtifactID(manifest.ArtifactID)
		if rtStatus.PinnedGatewayArtifactID != "" && rtStatus.PinnedGatewayArtifactID != pinnedID {
			res.ReadOnlyReason = ReasonCustomBundleBinaryMismatch
			return res
		}
	} else {
		pinnedID = rtStatus.PinnedGatewayArtifactID
		if !pinnedID.IsValid() {
			res.ReadOnlyReason = ReasonCustomBundleIntegrityUnverified
			return res
		}
	}
	res.PinnedArtifactID = string(pinnedID)
	res.ActiveArtifactID = string(activeID)

	if activeID != pinnedID {
		res.ReadOnlyReason = ReasonCustomBundleBinaryMismatch
		return res
	}
	if rtStatus.ActiveGatewayArtifact.SourceType != "" && rtStatus.ActiveGatewayArtifact.SourceType != SourceTypeCustomPinned {
		res.ReadOnlyReason = ReasonCustomBundleBinaryMismatch
		return res
	}

	// (b) Verify CPA extensions are reachable with persisted server_id and boot_id.
	if !input.Supported {
		res.ReadOnlyReason = ReasonCustomBundleCapabilityMissing
		return res
	}
	if !input.Caps.IdentityPersisted || strings.TrimSpace(input.Caps.ServerID) == "" || strings.TrimSpace(input.Caps.BootID) == "" {
		res.ReadOnlyReason = ReasonIdentityNotPersisted
		return res
	}

	// (c) Verify all mandatory Stage 3 extension capabilities are present.
	requiredCaps := make([]string, 0, len(CustomBundleRequiredCapabilities)+len(manifest.RequiredCapabilities))
	seen := make(map[string]bool, len(CustomBundleRequiredCapabilities)+len(manifest.RequiredCapabilities))
	for _, capName := range CustomBundleRequiredCapabilities {
		seen[capName] = true
		requiredCaps = append(requiredCaps, capName)
	}
	if manifestLoaded {
		for _, capName := range manifest.RequiredCapabilities {
			if !seen[capName] {
				seen[capName] = true
				requiredCaps = append(requiredCaps, capName)
			}
		}
	}
	var missing []string
	for _, capName := range requiredCaps {
		if !input.Caps.HasCapability(capName) {
			missing = append(missing, capName)
		}
	}
	if len(missing) > 0 {
		res.MissingCapabilities = missing
		res.ReadOnlyReason = ReasonCustomBundleCapabilityMissing
		return res
	}

	res.Verified = true
	return res
}
