package freshstrategy

import (
	"slices"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

// NewProductionForCustomBundle constructs the production Fresh strategy service
// for a verified full-custom paired bundle deployment.
//
// Security and fail-closed invariants:
//   - Official builds MUST keep calling NewProduction directly; this constructor
//     is invoked only when full-custom bundle mode is explicitly active.
//   - It first invokes NewProduction(options) so the compiled consumer record
//     and consumerImplementationSHA256() are still validated completely; any
//     official evidence failure fails closed with nil consumers.
//   - It strictly validates the image-pinned custom manifest (sourceType ==
//     "custom-pinned", non-empty non-official HTTPS sourceRepo, 40-hex
//     sourceCommit, canonical sha256 artifactId, and all mandatory
//     cpaext.CustomBundleRequiredCapabilities); any violation fails closed with
//     nil consumers (granting zero strategy authority).
//   - Only accepted managed-destination consumers that already carry a bound
//     ArtifactID (NewManaged, AdoptNetworkExisting, AdoptLegacyManaged) are
//     re-bound to the validated pinned custom ArtifactID; ConnectExternal keeps
//     an empty ArtifactID and never gains destination authority.
func NewProductionForCustomBundle(options Options, pinned cpaext.PinnedArtifactManifest) *Service {
	svc := NewProduction(options)
	if svc == nil || len(svc.consumers) == 0 {
		return &Service{options: svcOptionsOrEmpty(svc), production: true, consumers: nil}
	}
	if !validateCustomBundlePinnedManifest(pinned) {
		svc.consumers = nil
		return svc
	}

	pinnedArtifactID := model.RuntimeArtifactID(pinned.ArtifactID)
	rebound := make(map[consumerKey]qualifiedConsumer, len(svc.consumers))
	for key, consumer := range svc.consumers {
		if consumer.ArtifactID != "" {
			consumer.ArtifactID = pinnedArtifactID
		}
		rebound[key] = consumer
	}
	svc.consumers = rebound
	return svc
}

func svcOptionsOrEmpty(svc *Service) Options {
	if svc == nil {
		return Options{}
	}
	return svc.options
}

func validateCustomBundlePinnedManifest(pinned cpaext.PinnedArtifactManifest) bool {
	if err := pinned.Validate(); err != nil {
		return false
	}
	if !pinned.IsCustomPinned() {
		return false
	}
	if strings.TrimSpace(pinned.SourceRepo) == "" || len(pinned.SourceCommit) != 40 {
		return false
	}
	if !model.RuntimeArtifactID(pinned.ArtifactID).IsValid() {
		return false
	}
	for _, requiredCap := range cpaext.CustomBundleRequiredCapabilities {
		if !slices.Contains(pinned.RequiredCapabilities, requiredCap) {
			return false
		}
	}
	return true
}
