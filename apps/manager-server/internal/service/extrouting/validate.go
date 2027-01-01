package extrouting

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

const (
	strategyRoundRobin         = "round-robin"
	strategyWeightedRoundRobin = "weighted-round-robin"
	strategyFillFirst          = "fill-first"

	unboundPolicyDefault = "default"
	unboundPolicyDeny    = "deny"

	targetKindProvider  = "provider"
	targetKindKey       = "key"
	targetKindOAuthPool = "oauth_pool"
	targetKindAuth      = "auth"
)

// ValidationResult aggregates static errors, warnings, and simulation outputs.
type ValidationResult struct {
	Valid           bool
	Errors          []string
	Warnings        []string
	AffectedClients []string
	ResolvedChain   []string
	HighRiskSwitch  bool
}

type targetCatalog struct {
	known             bool
	targets           []cpaext.RoutingTargetDTO
	byKindAndKey      map[string][]int
	byTargetID        map[string]int
	pendingBinding    map[string]cpaext.ProviderBindingUpsertDTO
	resolvedBinding   map[string]PreviewResolvedBinding
	resolvedTargetIdx map[string]int
}

func buildTargetCatalog(
	targets []cpaext.RoutingTargetDTO,
	known bool,
	bindings []cpaext.ProviderBindingUpsertDTO,
	resolved []PreviewResolvedBinding,
) targetCatalog {
	cat := targetCatalog{
		known:             known,
		targets:           targets,
		byKindAndKey:      make(map[string][]int, len(targets)*2),
		byTargetID:        make(map[string]int, len(targets)),
		pendingBinding:    make(map[string]cpaext.ProviderBindingUpsertDTO, len(bindings)),
		resolvedBinding:   make(map[string]PreviewResolvedBinding, len(resolved)),
		resolvedTargetIdx: make(map[string]int, len(resolved)),
	}
	appendUniqueIdx := func(key string, idx int) {
		for _, existing := range cat.byKindAndKey[key] {
			if existing == idx {
				return
			}
		}
		cat.byKindAndKey[key] = append(cat.byKindAndKey[key], idx)
	}
	for i, t := range targets {
		cat.byTargetID[t.TargetKind+"\x00"+t.TargetID] = i
		appendUniqueIdx(memberLookupKey(t.TargetKind, t.TargetID), i)
		if t.StaticID != "" {
			appendUniqueIdx(memberLookupKey(t.TargetKind, t.StaticID), i)
		}
		if t.AuthIndex != "" && (t.TargetKind == targetKindAuth || t.TargetKind == targetKindKey) {
			appendUniqueIdx(memberLookupKey(t.TargetKind, t.AuthIndex), i)
		}
	}
	for _, b := range bindings {
		kind := strings.ToLower(strings.TrimSpace(b.Kind))
		id := strings.TrimSpace(b.StaticID)
		if kind != "" && id != "" {
			cat.pendingBinding[memberLookupKey(kind, id)] = b
		}
	}
	for _, rb := range resolved {
		mk := memberLookupKey(rb.Kind, rb.StaticID)
		cat.resolvedBinding[mk] = rb
		if idx, ok := cat.byTargetID[rb.Kind+"\x00"+rb.TargetID]; ok {
			cat.resolvedTargetIdx[mk] = idx
		}
	}
	return cat
}

func isValidBindingKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case targetKindProvider, targetKindKey:
		return true
	default:
		return false
	}
}

// ResolveAndVerifyProviderBindings strictly resolves every provider_bindings
// element against live CPA targets without name fallback, enforcing unique
// target resolution, valid kind (provider|key), and expected_binding_rev.
func ResolveAndVerifyProviderBindings(
	bindings []cpaext.ProviderBindingUpsertDTO,
	targets []cpaext.RoutingTargetDTO,
	requireExpectedRev bool,
) ([]PreviewResolvedBinding, *ServiceError) {
	if len(bindings) == 0 {
		return nil, nil
	}

	providerByTargetID := make(map[string]cpaext.RoutingTargetDTO)
	for _, t := range targets {
		if strings.ToLower(strings.TrimSpace(t.TargetKind)) == targetKindProvider {
			providerByTargetID[t.TargetID] = t
			if t.StaticID != "" {
				providerByTargetID[t.StaticID] = t
			}
		}
	}

	seenBindingKey := make(map[string]int, len(bindings))
	seenResolvedIdx := make(map[int]int, len(bindings))
	resolved := make([]PreviewResolvedBinding, 0, len(bindings))

	for idx, b := range bindings {
		kind := strings.ToLower(strings.TrimSpace(b.Kind))
		if !isValidBindingKind(kind) {
			return nil, newServiceError(
				ErrValidationFailed,
				http.StatusUnprocessableEntity,
				"invalid_provider_binding",
				fmt.Sprintf("provider_bindings[%d].kind must be %q or %q, got %q", idx, targetKindProvider, targetKindKey, b.Kind),
			)
		}
		staticID := strings.TrimSpace(b.StaticID)
		if !isValidMemberID(staticID) {
			return nil, newServiceError(
				ErrValidationFailed,
				http.StatusUnprocessableEntity,
				"invalid_provider_binding",
				fmt.Sprintf("provider_bindings[%d].static_id %q is invalid", idx, b.StaticID),
			)
		}
		bk := memberLookupKey(kind, staticID)
		if prevIdx, dup := seenBindingKey[bk]; dup {
			return nil, newServiceError(
				ErrAmbiguousTarget,
				http.StatusConflict,
				"ambiguous_target",
				fmt.Sprintf("provider_bindings[%d]: duplicate binding (%s, %s) already declared at provider_bindings[%d]", idx, kind, staticID, prevIdx),
			)
		}
		seenBindingKey[bk] = idx

		expectedRev := strings.TrimSpace(b.ExpectedBindingRev)
		if requireExpectedRev && expectedRev == "" {
			field := fmt.Sprintf("provider_bindings[%d].expected_binding_rev", idx)
			return nil, &ServiceError{
				Cause:                ErrClientPreconditionRequired,
				HTTPStatus:           http.StatusPreconditionRequired,
				Code:                 "client_precondition_required",
				Message:              fmt.Sprintf("missing required precondition %s; refresh and retry", field),
				RefreshRequired:      true,
				MissingPreconditions: []string{field},
			}
		}
		if expectedRev != "" && strings.EqualFold(expectedRev, "default") {
			return nil, newServiceError(
				ErrBindingRevMismatch,
				http.StatusConflict,
				"binding_rev_mismatch",
				fmt.Sprintf("provider_bindings[%d]: expected_binding_rev %q is not valid", idx, expectedRev),
			)
		}

		name := strings.TrimSpace(b.Name)
		authIdx := strings.TrimSpace(b.AuthIndex)
		matchedIdx := -1

		switch kind {
		case targetKindProvider:
			var idMatches []int
			for ti, t := range targets {
				if strings.ToLower(strings.TrimSpace(t.TargetKind)) != targetKindProvider {
					continue
				}
				if (t.StaticID != "" && t.StaticID == staticID) || t.TargetID == staticID {
					idMatches = append(idMatches, ti)
				}
			}
			if len(idMatches) > 1 {
				return nil, newServiceError(
					ErrAmbiguousTarget,
					http.StatusConflict,
					"ambiguous_target",
					fmt.Sprintf("provider_bindings[%d]: ambiguous provider static_id %q matches %d targets", idx, staticID, len(idMatches)),
				)
			}
			if len(idMatches) == 0 {
				return nil, newServiceError(
					ErrBindingRevMismatch,
					http.StatusConflict,
					"binding_rev_mismatch",
					fmt.Sprintf("provider_bindings[%d]: strict provider binding requires an existing unique static_id %q (name fallback disabled)", idx, staticID),
				)
			}
			matchedIdx = idMatches[0]
			matched := targets[matchedIdx]
			if matched.StaticID != "" && matched.StaticID != staticID {
				return nil, newServiceError(
					ErrBindingRevMismatch,
					http.StatusConflict,
					"binding_rev_mismatch",
					fmt.Sprintf("provider_bindings[%d]: matched provider is already bound to static_id %q", idx, matched.StaticID),
				)
			}
			if name != "" && matched.DisplayName != "" && !strings.EqualFold(name, strings.TrimSpace(matched.DisplayName)) {
				return nil, newServiceError(
					ErrBindingRevMismatch,
					http.StatusConflict,
					"binding_rev_mismatch",
					fmt.Sprintf("provider_bindings[%d]: static_id %q belongs to provider %q, conflicting with name %q", idx, staticID, matched.DisplayName, name),
				)
			}

		case targetKindKey:
			var idMatches []int
			var authIdxMatches []int
			for ti, t := range targets {
				if strings.ToLower(strings.TrimSpace(t.TargetKind)) != targetKindKey {
					continue
				}
				if (t.StaticID != "" && t.StaticID == staticID) || t.TargetID == staticID {
					idMatches = append(idMatches, ti)
				}
				if authIdx != "" && t.AuthIndex != "" && t.AuthIndex == authIdx {
					authIdxMatches = append(authIdxMatches, ti)
				}
			}
			if len(idMatches) > 1 {
				return nil, newServiceError(
					ErrAmbiguousTarget,
					http.StatusConflict,
					"ambiguous_target",
					fmt.Sprintf("provider_bindings[%d]: ambiguous key static_id %q matches %d targets", idx, staticID, len(idMatches)),
				)
			}
			if len(authIdxMatches) > 1 {
				return nil, newServiceError(
					ErrAmbiguousTarget,
					http.StatusConflict,
					"ambiguous_target",
					fmt.Sprintf("provider_bindings[%d]: ambiguous key auth_index %q matches %d targets", idx, authIdx, len(authIdxMatches)),
				)
			}
			if authIdx != "" && len(authIdxMatches) == 0 {
				return nil, newServiceError(
					ErrBindingRevMismatch,
					http.StatusConflict,
					"binding_rev_mismatch",
					fmt.Sprintf("provider_bindings[%d]: key auth_index %q not found in live target catalog", idx, authIdx),
				)
			}
			exactSet := make(map[int]struct{}, len(idMatches)+len(authIdxMatches))
			exactList := make([]int, 0, len(idMatches)+len(authIdxMatches))
			for _, ti := range append(append([]int(nil), idMatches...), authIdxMatches...) {
				if _, seen := exactSet[ti]; !seen {
					exactSet[ti] = struct{}{}
					exactList = append(exactList, ti)
				}
			}
			if len(exactList) > 1 {
				return nil, newServiceError(
					ErrAmbiguousTarget,
					http.StatusConflict,
					"ambiguous_target",
					fmt.Sprintf("provider_bindings[%d]: conflicting static_id %q and auth_index %q point to distinct key targets", idx, staticID, authIdx),
				)
			}
			if len(exactList) == 0 {
				return nil, newServiceError(
					ErrBindingRevMismatch,
					http.StatusConflict,
					"binding_rev_mismatch",
					fmt.Sprintf("provider_bindings[%d]: strict key binding requires exact static_id or auth_index match (name fallback disabled)", idx),
				)
			}
			matchedIdx = exactList[0]
			matched := targets[matchedIdx]
			if matched.StaticID != "" && matched.StaticID != staticID {
				return nil, newServiceError(
					ErrBindingRevMismatch,
					http.StatusConflict,
					"binding_rev_mismatch",
					fmt.Sprintf("provider_bindings[%d]: matched key is already bound to static_id %q, conflicting with %q", idx, matched.StaticID, staticID),
				)
			}
			if name != "" && matched.ParentTargetID != "" {
				if parent, ok := providerByTargetID[matched.ParentTargetID]; ok && parent.DisplayName != "" && !strings.EqualFold(name, strings.TrimSpace(parent.DisplayName)) {
					return nil, newServiceError(
						ErrBindingRevMismatch,
						http.StatusConflict,
						"binding_rev_mismatch",
						fmt.Sprintf("provider_bindings[%d]: matched key belongs to provider %q, conflicting with name %q", idx, parent.DisplayName, name),
					)
				}
			}
		}

		if prevIdx, dupTarget := seenResolvedIdx[matchedIdx]; dupTarget {
			return nil, newServiceError(
				ErrAmbiguousTarget,
				http.StatusConflict,
				"ambiguous_target",
				fmt.Sprintf("provider_bindings[%d]: resolves to the same underlying target %q as provider_bindings[%d]", idx, targets[matchedIdx].TargetID, prevIdx),
			)
		}
		seenResolvedIdx[matchedIdx] = idx

		matched := targets[matchedIdx]
		actualRev := strings.TrimSpace(matched.BindingRev)
		if expectedRev != "" && (actualRev == "" || actualRev != expectedRev) {
			return nil, &ServiceError{
				Cause:             ErrBindingRevMismatch,
				HTTPStatus:        http.StatusConflict,
				Code:              "binding_rev_mismatch",
				Message:           fmt.Sprintf("provider_bindings[%d]: expected_binding_rev does not match current binding_rev", idx),
				CurrentBindingRev: actualRev,
			}
		}

		resolved = append(resolved, PreviewResolvedBinding{
			Kind:       kind,
			StaticID:   staticID,
			TargetID:   matched.TargetID,
			BindingRev: actualRev,
			AuthIndex:  authIdx,
			Name:       name,
		})
	}

	sort.Slice(resolved, func(i, j int) bool {
		if resolved[i].Kind != resolved[j].Kind {
			return resolved[i].Kind < resolved[j].Kind
		}
		if resolved[i].StaticID != resolved[j].StaticID {
			return resolved[i].StaticID < resolved[j].StaticID
		}
		return resolved[i].TargetID < resolved[j].TargetID
	})
	return resolved, nil
}

func memberLookupKey(kind, id string) string {
	return strings.ToLower(strings.TrimSpace(kind)) + "\x00" + strings.TrimSpace(id)
}

// ValidateAndAnalyze performs full static validation (dangling IDs, empty
// enabled groups, duplicate group IDs, directed cycles including self-loops and
// indirect cycles, >32 reachable groups, illegal wildcards, overlapping
// underlying credentials) and computes routing preview impact against current.
func ValidateAndAnalyze(
	current *cpaext.GroupPolicyDTO,
	groups []cpaext.ProviderGroupDTO,
	routing cpaext.GroupRoutingDTO,
	targets []cpaext.RoutingTargetDTO,
	targetsKnown bool,
	bindings []cpaext.ProviderBindingUpsertDTO,
	sampleModel string,
	sampleClientID string,
) ValidationResult {
	return validateAndAnalyzeInternal(current, groups, routing, targets, targetsKnown, bindings, nil, sampleModel, sampleClientID)
}

// ValidateAndAnalyzeWithResolvedBindings performs full static validation using
// already-verified unique provider_bindings resolutions (never trusting unbound
// pending IDs without a verified live target).
func ValidateAndAnalyzeWithResolvedBindings(
	current *cpaext.GroupPolicyDTO,
	groups []cpaext.ProviderGroupDTO,
	routing cpaext.GroupRoutingDTO,
	targets []cpaext.RoutingTargetDTO,
	targetsKnown bool,
	bindings []cpaext.ProviderBindingUpsertDTO,
	resolved []PreviewResolvedBinding,
	sampleModel string,
	sampleClientID string,
) ValidationResult {
	return validateAndAnalyzeInternal(current, groups, routing, targets, targetsKnown, bindings, resolved, sampleModel, sampleClientID)
}

func validateAndAnalyzeInternal(
	current *cpaext.GroupPolicyDTO,
	groups []cpaext.ProviderGroupDTO,
	routing cpaext.GroupRoutingDTO,
	targets []cpaext.RoutingTargetDTO,
	targetsKnown bool,
	bindings []cpaext.ProviderBindingUpsertDTO,
	resolvedBindings []PreviewResolvedBinding,
	sampleModel string,
	sampleClientID string,
) ValidationResult {
	res := ValidationResult{
		Errors:   []string{},
		Warnings: []string{},
	}
	addErr := func(format string, args ...any) {
		res.Errors = append(res.Errors, fmt.Sprintf(format, args...))
	}
	addWarn := func(format string, args ...any) {
		res.Warnings = append(res.Warnings, fmt.Sprintf(format, args...))
	}

	// Validate optional single-transaction provider_bindings.
	seenBindings := make(map[string]struct{}, len(bindings))
	for idx, b := range bindings {
		kind := strings.ToLower(strings.TrimSpace(b.Kind))
		staticID := strings.TrimSpace(b.StaticID)
		if !isValidBindingKind(kind) {
			addErr("provider_bindings[%d]: unsupported binding target kind %q (expected provider or key)", idx, b.Kind)
			continue
		}
		if !isValidMemberID(staticID) {
			addErr("provider_bindings[%d]: invalid static_id %q", idx, b.StaticID)
			continue
		}
		bk := memberLookupKey(kind, staticID)
		if _, dup := seenBindings[bk]; dup {
			addErr("provider_bindings[%d]: duplicate binding (%s, %s)", idx, kind, staticID)
			continue
		}
		seenBindings[bk] = struct{}{}
	}

	useStrictResolved := resolvedBindings != nil
	catalog := buildTargetCatalog(targets, targetsKnown, bindings, resolvedBindings)

	// 1. Validate group IDs, duplicates, strategies, and members.
	groupByID := make(map[string]cpaext.ProviderGroupDTO, len(groups))
	seenLowerID := make(map[string]string, len(groups))
	for idx, g := range groups {
		id := g.ID
		if !isValidGroupID(id) {
			addErr("provider-groups[%d]: invalid group id %q", idx, id)
			continue
		}
		lower := strings.ToLower(id)
		if prev, dup := seenLowerID[lower]; dup {
			addErr("provider-groups[%d]: duplicate group id %q (conflicts with %q)", idx, id, prev)
			continue
		}
		seenLowerID[lower] = id
		groupByID[id] = g

		if !isValidGroupStrategy(g.Strategy) {
			addErr("group %q: unsupported strategy %q", id, g.Strategy)
		}

		enabledMembers := 0
		availableMembers := 0
		seenMembers := make(map[string]struct{}, len(g.Members))
		resolvedTargetIDs := make(map[string]string, len(g.Members))
		providerTargetIDs := make(map[string]struct{})
		keyTargets := make([]cpaext.RoutingTargetDTO, 0)

		for mIdx, m := range g.Members {
			if !isValidTargetKind(m.Kind) {
				addErr("group %q member[%d]: unsupported kind %q", id, mIdx, m.Kind)
				continue
			}
			if !isValidMemberID(m.ID) {
				addErr("group %q member[%d]: invalid member id %q", id, mIdx, m.ID)
				continue
			}
			if m.Weight < 0 {
				addErr("group %q member[%d] (%s:%s): weight must be >= 0", id, mIdx, m.Kind, m.ID)
			}
			mk := memberLookupKey(m.Kind, m.ID)
			if _, dup := seenMembers[mk]; dup {
				addErr("group %q: duplicate member %s:%s", id, m.Kind, m.ID)
				continue
			}
			seenMembers[mk] = struct{}{}

			memberEnabled := m.Enabled == nil || *m.Enabled
			if memberEnabled {
				enabledMembers++
			}

			if catalog.known {
				matchedIdxs := catalog.byKindAndKey[mk]
				if len(matchedIdxs) > 1 {
					addErr("group %q: ambiguous member reference %s:%s matches %d targets", id, m.Kind, m.ID, len(matchedIdxs))
				} else if len(matchedIdxs) == 1 {
					target := catalog.targets[matchedIdxs[0]]
					if prevRef, dupUnderlying := resolvedTargetIDs[target.TargetID]; dupUnderlying {
						addErr("group %q: member %s:%s resolves to the same underlying target %q as %s", id, m.Kind, m.ID, target.TargetID, prevRef)
					} else {
						resolvedTargetIDs[target.TargetID] = m.Kind + ":" + m.ID
					}
					if target.TargetKind == targetKindProvider {
						providerTargetIDs[target.TargetID] = struct{}{}
					} else if target.TargetKind == targetKindKey {
						keyTargets = append(keyTargets, target)
					}
					if memberEnabled && !target.Disabled && target.Available {
						availableMembers++
					}
				} else if targetIdx, ok := catalog.resolvedTargetIdx[mk]; ok {
					target := catalog.targets[targetIdx]
					if prevRef, dupUnderlying := resolvedTargetIDs[target.TargetID]; dupUnderlying {
						addErr("group %q: member %s:%s resolves to the same underlying target %q as %s", id, m.Kind, m.ID, target.TargetID, prevRef)
					} else {
						resolvedTargetIDs[target.TargetID] = m.Kind + ":" + m.ID
					}
					if target.TargetKind == targetKindProvider {
						providerTargetIDs[target.TargetID] = struct{}{}
					} else if target.TargetKind == targetKindKey {
						keyTargets = append(keyTargets, target)
					}
					if memberEnabled && !target.Disabled && target.Available {
						availableMembers++
					}
				} else if !useStrictResolved {
					if _, pending := catalog.pendingBinding[mk]; pending {
						if memberEnabled {
							availableMembers++
						}
					} else {
						addErr("group %q: dangling member reference %s:%s", id, m.Kind, m.ID)
					}
				} else {
					addErr("group %q: dangling member reference %s:%s", id, m.Kind, m.ID)
				}
			}
		}

		// Check overlapping provider + child key within the same group.
		for _, kt := range keyTargets {
			if kt.ParentTargetID != "" {
				if _, parentIncluded := providerTargetIDs[kt.ParentTargetID]; parentIncluded {
					addErr("group %q: overlapping credentials (key %q belongs to provider %q already in group)", id, kt.TargetID, kt.ParentTargetID)
				}
			}
		}

		if g.Enabled && enabledMembers == 0 {
			addErr("group %q: enabled group must contain at least one enabled member", id)
		}
		if g.Enabled && catalog.known && enabledMembers > 0 && availableMembers == 0 {
			addWarn("group %q: all enabled members are currently disabled or unavailable", id)
		}
	}

	// 2. Validate fallback-groups references, duplicates, directed cycles, and >32 reachable groups.
	for _, g := range groups {
		if _, ok := groupByID[g.ID]; !ok {
			continue
		}
		seenFB := make(map[string]struct{}, len(g.FallbackGroups))
		for _, fb := range g.FallbackGroups {
			if fb == g.ID {
				addErr("group %q: self-loop detected in fallback-groups", g.ID)
				continue
			}
			if _, dup := seenFB[fb]; dup {
				addErr("group %q: duplicate fallback group %q", g.ID, fb)
				continue
			}
			seenFB[fb] = struct{}{}
			targetGroup, exists := groupByID[fb]
			if !exists {
				addErr("group %q: dangling fallback group %q", g.ID, fb)
				continue
			}
			if g.Enabled && !targetGroup.Enabled {
				addWarn("group %q: fallback group %q is disabled and will be skipped at runtime", g.ID, fb)
			}
		}
	}

	// 3-color DFS cycle detection across all groups (catches indirect cycles A->B->C->A).
	const (
		colorUnvisited = 0
		colorVisiting  = 1
		colorDone      = 2
	)
	color := make(map[string]int, len(groupByID))
	stack := make([]string, 0, len(groupByID))
	reportedCycles := make(map[string]struct{})
	var dfsCycle func(id string)
	dfsCycle = func(id string) {
		color[id] = colorVisiting
		stack = append(stack, id)
		g := groupByID[id]
		for _, fb := range g.FallbackGroups {
			if fb == id {
				continue // self-loop already reported explicitly
			}
			if _, exists := groupByID[fb]; !exists {
				continue
			}
			switch color[fb] {
			case colorUnvisited:
				dfsCycle(fb)
			case colorVisiting:
				start := 0
				for i := len(stack) - 1; i >= 0; i-- {
					if stack[i] == fb {
						start = i
						break
					}
				}
				cycle := append(append([]string(nil), stack[start:]...), fb)
				sig := strings.Join(cycle, " -> ")
				if _, seen := reportedCycles[sig]; !seen {
					reportedCycles[sig] = struct{}{}
					addErr("cyclic fallback-groups detected: %s", sig)
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[id] = colorDone
	}
	for _, g := range groups {
		if _, ok := groupByID[g.ID]; !ok {
			continue
		}
		if color[g.ID] == colorUnvisited {
			dfsCycle(g.ID)
		}
	}

	// Verify reachable group count <= 32 from every group.
	for _, g := range groups {
		if _, ok := groupByID[g.ID]; !ok {
			continue
		}
		reachable := expandReachableGroups(g.ID, groupByID, nil, false)
		if len(reachable) > maxReachableGroups {
			addErr("group %q: reaches %d groups (maximum allowed is %d)", g.ID, len(reachable), maxReachableGroups)
		}
	}

	// 3. Validate global group-routing configuration.
	if routing.MaxAttempts < 0 || routing.MaxAttempts > maxGroupAttempts {
		addErr("group-routing.max-attempts: %d out of allowed range [0, %d]", routing.MaxAttempts, maxGroupAttempts)
	}
	effUnbound := effectiveUnboundPolicy(routing.UnboundPolicy)
	if effUnbound != unboundPolicyDefault && effUnbound != unboundPolicyDeny {
		addErr("group-routing.unbound-policy: unsupported value %q (expected %q or %q)", routing.UnboundPolicy, unboundPolicyDefault, unboundPolicyDeny)
	}
	if routing.DefaultGroup != "" {
		dg, exists := groupByID[routing.DefaultGroup]
		if !exists {
			addErr("group-routing.default-group: dangling group reference %q", routing.DefaultGroup)
		} else if routing.Enabled && !dg.Enabled {
			addErr("group-routing.default-group: referenced group %q is disabled", routing.DefaultGroup)
		} else if !dg.Enabled {
			addWarn("group-routing.default-group: referenced group %q is currently disabled", routing.DefaultGroup)
		}
	}

	// Validate model-rules and wildcard syntax.
	for idx, rule := range routing.ModelRules {
		if err := validateModelPattern(rule.Match); err != nil {
			addErr("group-routing.model-rules[%d]: illegal wildcard pattern %q: %v", idx, rule.Match, err)
		}
		targetGroup, exists := groupByID[rule.Group]
		if !exists {
			addErr("group-routing.model-rules[%d]: dangling group reference %q", idx, rule.Group)
		} else if !targetGroup.Enabled {
			addWarn("group-routing.model-rules[%d] (%q): target group %q is disabled", idx, rule.Match, rule.Group)
		}
	}

	// Validate client-key-bindings.
	seenClients := make(map[string]struct{}, len(routing.ClientKeyBindings))
	for idx, binding := range routing.ClientKeyBindings {
		clientID := strings.TrimSpace(binding.ClientID)
		if clientID == "" || clientID != binding.ClientID {
			addErr("group-routing.client-key-bindings[%d]: client-id must be a non-empty trimmed string", idx)
			continue
		}
		if _, dup := seenClients[clientID]; dup {
			addErr("group-routing.client-key-bindings[%d]: duplicate client-id %q", idx, clientID)
			continue
		}
		seenClients[clientID] = struct{}{}

		startGroup, exists := groupByID[binding.Group]
		if !exists {
			addErr("group-routing.client-key-bindings[%d] (%s): dangling group reference %q", idx, clientID, binding.Group)
		} else if !startGroup.Enabled {
			addWarn("group-routing.client-key-bindings[%d] (%s): starting group %q is disabled", idx, clientID, binding.Group)
		}

		if len(binding.AllowedGroups) > 0 {
			allowedSet := make(map[string]struct{}, len(binding.AllowedGroups))
			for _, ag := range binding.AllowedGroups {
				if _, ok := groupByID[ag]; !ok {
					addErr("group-routing.client-key-bindings[%d] (%s): dangling allowed-group %q", idx, clientID, ag)
					continue
				}
				allowedSet[ag] = struct{}{}
			}
			if _, ok := allowedSet[binding.Group]; exists && !ok {
				addErr("group-routing.client-key-bindings[%d] (%s): starting group %q must be listed in allowed-groups", idx, clientID, binding.Group)
			}
		}
	}

	// 4. High-risk transition analysis (default -> deny or enabling deny isolation).
	res.HighRiskSwitch = IsHighRiskPolicyTransition(current, routing)
	if res.HighRiskSwitch {
		addWarn("HIGH_RISK: activating unbound-policy=deny will reject (HTTP 403) all unbound clients")
	}
	if routing.Enabled && effUnbound == unboundPolicyDeny && len(routing.ClientKeyBindings) == 0 {
		addWarn("HIGH_RISK: unbound-policy is deny while client-key-bindings is empty; all clients will receive HTTP 403")
	}

	// 5. Compute resolved chain for sample_model / sample_client_id.
	if len(res.Errors) == 0 {
		chain, denied, reason := ResolveGroupChain(groups, routing, sampleModel, sampleClientID)
		res.ResolvedChain = chain
		if denied && reason != "" {
			addWarn("%s", reason)
		}
		res.AffectedClients = computeAffectedClients(current, groups, routing, sampleModel, sampleClientID, res.HighRiskSwitch)
	}

	res.Valid = len(res.Errors) == 0
	return res
}

// IsHighRiskPolicyTransition reports whether transitioning from current to next
// activates strong-isolation unbound rejection (e.g. default/disabled -> deny).
func IsHighRiskPolicyTransition(current *cpaext.GroupPolicyDTO, next cpaext.GroupRoutingDTO) bool {
	if !next.Enabled || effectiveUnboundPolicy(next.UnboundPolicy) != unboundPolicyDeny {
		return false
	}
	if current == nil {
		return true
	}
	if !current.GroupRouting.Enabled {
		return true
	}
	return effectiveUnboundPolicy(current.GroupRouting.UnboundPolicy) != unboundPolicyDeny
}

// ResolveGroupChain simulates CPA §3.2 group selection priority and DFS
// fallback-group expansion for one (sampleModel, sampleClientID) pair.
func ResolveGroupChain(
	groups []cpaext.ProviderGroupDTO,
	routing cpaext.GroupRoutingDTO,
	sampleModel string,
	sampleClientID string,
) (chain []string, denied bool, denyReason string) {
	if !routing.Enabled {
		return []string{}, false, ""
	}
	groupByID := make(map[string]cpaext.ProviderGroupDTO, len(groups))
	for _, g := range groups {
		groupByID[g.ID] = g
	}

	allowPrefix := routing.AllowGroupPrefix == nil || *routing.AllowGroupPrefix
	explicitGroup, cleanModel := "", strings.TrimSpace(sampleModel)
	if allowPrefix {
		explicitGroup, cleanModel = parseExplicitGroupPrefix(cleanModel)
	}

	trimmedClient := strings.TrimSpace(sampleClientID)
	if trimmedClient != "" {
		for _, binding := range routing.ClientKeyBindings {
			if binding.ClientID != trimmedClient {
				continue
			}
			var allowedSet map[string]struct{}
			if len(binding.AllowedGroups) > 0 {
				allowedSet = make(map[string]struct{}, len(binding.AllowedGroups))
				for _, ag := range binding.AllowedGroups {
					allowedSet[ag] = struct{}{}
				}
			}
			startGroup := binding.Group
			if explicitGroup != "" {
				if allowedSet != nil {
					if _, ok := allowedSet[explicitGroup]; !ok {
						return []string{}, true, fmt.Sprintf("sample client %q requesting explicit group %q would be denied (HTTP 403): outside allowed-groups", trimmedClient, explicitGroup)
					}
				}
				startGroup = explicitGroup
			}
			if _, exists := groupByID[startGroup]; !exists {
				return []string{}, true, fmt.Sprintf("sample client %q target group %q does not exist", trimmedClient, startGroup)
			}
			return expandReachableGroups(startGroup, groupByID, allowedSet, true), false, ""
		}
	}

	// Unbound client path.
	if effectiveUnboundPolicy(routing.UnboundPolicy) == unboundPolicyDeny {
		label := "unbound client"
		if trimmedClient != "" {
			label = fmt.Sprintf("unbound sample client %q", trimmedClient)
		}
		return []string{}, true, fmt.Sprintf("%s would be rejected with HTTP 403 under unbound-policy=deny", label)
	}

	startGroup := ""
	if explicitGroup != "" {
		if _, exists := groupByID[explicitGroup]; !exists {
			return []string{}, true, fmt.Sprintf("explicit group prefix %q does not exist", explicitGroup)
		}
		startGroup = explicitGroup
	}
	if startGroup == "" && cleanModel != "" {
		for _, rule := range routing.ModelRules {
			if matchModelPattern(rule.Match, cleanModel) {
				startGroup = rule.Group
				break
			}
		}
	}
	if startGroup == "" {
		startGroup = routing.DefaultGroup
	}
	if startGroup == "" {
		return []string{}, false, ""
	}
	if _, exists := groupByID[startGroup]; !exists {
		return []string{}, false, ""
	}
	return expandReachableGroups(startGroup, groupByID, nil, true), false, ""
}

// parseExplicitGroupPrefix strips a single leading "@group/<id>/<model>" or
// "group:<id>/<model>" prefix without touching embedded slashes or suffixes.
func parseExplicitGroupPrefix(model string) (groupID string, remaining string) {
	if strings.HasPrefix(model, "@group/") {
		rest := strings.TrimPrefix(model, "@group/")
		if idx := strings.IndexByte(rest, '/'); idx > 0 && idx < len(rest)-1 {
			return rest[:idx], rest[idx+1:]
		}
	}
	if strings.HasPrefix(model, "group:") {
		rest := strings.TrimPrefix(model, "group:")
		if idx := strings.IndexByte(rest, '/'); idx > 0 && idx < len(rest)-1 {
			return rest[:idx], rest[idx+1:]
		}
	}
	return "", model
}

func expandReachableGroups(
	start string,
	groupByID map[string]cpaext.ProviderGroupDTO,
	allowed map[string]struct{},
	enabledOnly bool,
) []string {
	visited := make(map[string]struct{})
	out := make([]string, 0, 4)
	var dfs func(id string)
	dfs = func(id string) {
		if _, seen := visited[id]; seen {
			return
		}
		g, exists := groupByID[id]
		if !exists {
			return
		}
		if allowed != nil {
			if _, ok := allowed[id]; !ok {
				return
			}
		}
		visited[id] = struct{}{}
		if !enabledOnly || g.Enabled {
			out = append(out, id)
		}
		for _, fb := range g.FallbackGroups {
			dfs(fb)
		}
	}
	dfs(start)
	return out
}

func computeAffectedClients(
	current *cpaext.GroupPolicyDTO,
	nextGroups []cpaext.ProviderGroupDTO,
	nextRouting cpaext.GroupRoutingDTO,
	sampleModel string,
	sampleClientID string,
	highRiskSwitch bool,
) []string {
	affected := make(map[string]struct{})
	if highRiskSwitch {
		affected["unbound:*"] = struct{}{}
	} else if current != nil {
		prevEnabled := current.GroupRouting.Enabled
		prevUnbound := effectiveUnboundPolicy(current.GroupRouting.UnboundPolicy)
		nextUnbound := effectiveUnboundPolicy(nextRouting.UnboundPolicy)
		if prevEnabled != nextRouting.Enabled || prevUnbound != nextUnbound || current.GroupRouting.DefaultGroup != nextRouting.DefaultGroup {
			affected["unbound:*"] = struct{}{}
		}
	}

	curBindings := make(map[string]cpaext.ClientKeyBindingDTO)
	if current != nil {
		for _, b := range current.GroupRouting.ClientKeyBindings {
			curBindings[b.ClientID] = b
		}
	}
	nextBindings := make(map[string]cpaext.ClientKeyBindingDTO, len(nextRouting.ClientKeyBindings))
	for _, b := range nextRouting.ClientKeyBindings {
		nextBindings[b.ClientID] = b
	}

	allClients := make(map[string]struct{}, len(curBindings)+len(nextBindings))
	for id := range curBindings {
		allClients[id] = struct{}{}
	}
	for id := range nextBindings {
		allClients[id] = struct{}{}
	}

	for id := range allClients {
		oldB, hadOld := curBindings[id]
		newB, hasNew := nextBindings[id]
		if hadOld != hasNew {
			affected[id] = struct{}{}
			continue
		}
		if oldB.Group != newB.Group || !equalStringSlices(oldB.AllowedGroups, newB.AllowedGroups) {
			affected[id] = struct{}{}
			continue
		}
		if current != nil {
			oldChain, oldDenied, _ := ResolveGroupChain(current.ProviderGroups, current.GroupRouting, "", id)
			newChain, newDenied, _ := ResolveGroupChain(nextGroups, nextRouting, "", id)
			if oldDenied != newDenied || !equalStringSlices(oldChain, newChain) {
				affected[id] = struct{}{}
			}
		}
	}

	trimmedSample := strings.TrimSpace(sampleClientID)
	if trimmedSample != "" && current != nil {
		oldChain, oldDenied, _ := ResolveGroupChain(current.ProviderGroups, current.GroupRouting, sampleModel, trimmedSample)
		newChain, newDenied, _ := ResolveGroupChain(nextGroups, nextRouting, sampleModel, trimmedSample)
		if oldDenied != newDenied || !equalStringSlices(oldChain, newChain) {
			affected[trimmedSample] = struct{}{}
		}
	}

	if len(affected) == 0 {
		return nil
	}
	list := make([]string, 0, len(affected))
	for id := range affected {
		list = append(list, id)
	}
	sort.Strings(list)
	return list
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func effectiveUnboundPolicy(policy string) string {
	trimmed := strings.TrimSpace(policy)
	if trimmed == "" {
		return unboundPolicyDefault
	}
	return trimmed
}

func isValidGroupID(id string) bool {
	if id == "" || len(id) > maxGroupIDLength || strings.TrimSpace(id) != id {
		return false
	}
	for i, r := range id {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 && !isAlnum {
			return false
		}
		if !isAlnum && r != '-' && r != '_' && r != '.' {
			return false
		}
	}
	return true
}

func isValidMemberID(id string) bool {
	if id == "" || len(id) > 128 || strings.TrimSpace(id) != id {
		return false
	}
	for _, r := range id {
		if r <= 0x20 || r >= 0x7f {
			return false
		}
	}
	return true
}

func isValidTargetKind(kind string) bool {
	switch kind {
	case targetKindProvider, targetKindKey, targetKindOAuthPool, targetKindAuth:
		return true
	default:
		return false
	}
}

func isValidGroupStrategy(strategy string) bool {
	switch strategy {
	case "", strategyRoundRobin, strategyWeightedRoundRobin, strategyFillFirst:
		return true
	default:
		return false
	}
}

// validateModelPattern enforces bounded '*' wildcard patterns and rejects
// unbounded backtracking patterns or unsupported metacharacters.
func validateModelPattern(pattern string) error {
	if pattern == "" || strings.TrimSpace(pattern) != pattern {
		return fmt.Errorf("pattern must be non-empty and trimmed")
	}
	if len(pattern) > maxPatternLength {
		return fmt.Errorf("pattern length exceeds %d", maxPatternLength)
	}
	if strings.Contains(pattern, "**") {
		return fmt.Errorf("consecutive wildcards '**' are not allowed")
	}
	wildcards := 0
	for _, r := range pattern {
		if r <= 0x20 || r >= 0x7f {
			return fmt.Errorf("whitespace and control characters are not allowed")
		}
		if strings.ContainsRune("?[](){}\\^$+|,", r) {
			return fmt.Errorf("unsupported metacharacter %q", r)
		}
		if r == '*' {
			wildcards++
			if wildcards > maxWildcardsPerPat {
				return fmt.Errorf("too many '*' wildcards (max %d)", maxWildcardsPerPat)
			}
		}
	}
	return nil
}

// matchModelPattern matches a model name against a bounded '*' glob pattern in
// linear O(n) time without regex backtracking.
func matchModelPattern(pattern, value string) bool {
	if pattern == "*" {
		return value != ""
	}
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == value
	}
	pos := 0
	if parts[0] != "" {
		if !strings.HasPrefix(value, parts[0]) {
			return false
		}
		pos = len(parts[0])
	}
	last := parts[len(parts)-1]
	end := len(value)
	if last != "" {
		if !strings.HasSuffix(value[pos:], last) {
			return false
		}
		end -= len(last)
	}
	for _, mid := range parts[1 : len(parts)-1] {
		if mid == "" {
			continue
		}
		idx := strings.Index(value[pos:end], mid)
		if idx < 0 {
			return false
		}
		pos += idx + len(mid)
	}
	return true
}

// CanonicalPolicyDigest computes a deterministic SHA-256 hex digest over the
// normalized policy document so preview_id bindings reject any policy mutation.
func CanonicalPolicyDigest(groups []cpaext.ProviderGroupDTO, routing cpaext.GroupRoutingDTO) (string, error) {
	normGroups := make([]cpaext.ProviderGroupDTO, len(groups))
	for i, g := range groups {
		cg := g
		if cg.Strategy == "" {
			cg.Strategy = strategyRoundRobin
		}
		if cg.FallbackGroups == nil {
			cg.FallbackGroups = []string{}
		} else {
			cg.FallbackGroups = append([]string(nil), cg.FallbackGroups...)
		}
		members := make([]cpaext.GroupMemberDTO, len(cg.Members))
		for j, m := range cg.Members {
			cm := m
			if cm.Weight == 0 {
				cm.Weight = 1
			}
			en := cm.Enabled == nil || *cm.Enabled
			cm.Enabled = &en
			members[j] = cm
		}
		cg.Members = members
		normGroups[i] = cg
	}

	normRouting := routing
	if normRouting.MaxAttempts == 0 {
		normRouting.MaxAttempts = 3
	}
	rba := normRouting.ReserveBackupAttempt == nil || *normRouting.ReserveBackupAttempt
	normRouting.ReserveBackupAttempt = &rba
	agp := normRouting.AllowGroupPrefix == nil || *normRouting.AllowGroupPrefix
	normRouting.AllowGroupPrefix = &agp
	normRouting.UnboundPolicy = effectiveUnboundPolicy(normRouting.UnboundPolicy)
	if normRouting.ModelRules == nil {
		normRouting.ModelRules = []cpaext.GroupModelRuleDTO{}
	} else {
		normRouting.ModelRules = append([]cpaext.GroupModelRuleDTO(nil), normRouting.ModelRules...)
	}
	normBindings := make([]cpaext.ClientKeyBindingDTO, len(normRouting.ClientKeyBindings))
	for i, b := range normRouting.ClientKeyBindings {
		cb := b
		if cb.AllowedGroups == nil {
			cb.AllowedGroups = []string{}
		} else {
			cb.AllowedGroups = append([]string(nil), cb.AllowedGroups...)
		}
		normBindings[i] = cb
	}
	normRouting.ClientKeyBindings = normBindings

	payload := struct {
		ProviderGroups []cpaext.ProviderGroupDTO `json:"provider-groups"`
		GroupRouting   cpaext.GroupRoutingDTO    `json:"group-routing"`
	}{
		ProviderGroups: normGroups,
		GroupRouting:   normRouting,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// ComputeNormalizedMemberDiff computes deterministic per-group added and removed
// members annotated with their live target binding_rev.
func ComputeNormalizedMemberDiff(
	current *cpaext.GroupPolicyDTO,
	nextGroups []cpaext.ProviderGroupDTO,
	targets []cpaext.RoutingTargetDTO,
	resolvedBindings []PreviewResolvedBinding,
) []PreviewGroupMemberDiff {
	catalog := buildTargetCatalog(targets, true, nil, resolvedBindings)
	lookupRev := func(kind, id string) string {
		mk := memberLookupKey(kind, id)
		if idxs := catalog.byKindAndKey[mk]; len(idxs) == 1 {
			return strings.TrimSpace(catalog.targets[idxs[0]].BindingRev)
		}
		if rb, ok := catalog.resolvedBinding[mk]; ok {
			return strings.TrimSpace(rb.BindingRev)
		}
		return ""
	}

	curByGroup := make(map[string]map[string]PreviewMemberRef)
	if current != nil {
		for _, g := range current.ProviderGroups {
			mset := make(map[string]PreviewMemberRef, len(g.Members))
			for _, m := range g.Members {
				kind := strings.ToLower(strings.TrimSpace(m.Kind))
				id := strings.TrimSpace(m.ID)
				mk := memberLookupKey(kind, id)
				mset[mk] = PreviewMemberRef{Kind: kind, ID: id, BindingRev: lookupRev(kind, id)}
			}
			curByGroup[g.ID] = mset
		}
	}

	nextByGroup := make(map[string]map[string]PreviewMemberRef, len(nextGroups))
	for _, g := range nextGroups {
		mset := make(map[string]PreviewMemberRef, len(g.Members))
		for _, m := range g.Members {
			kind := strings.ToLower(strings.TrimSpace(m.Kind))
			id := strings.TrimSpace(m.ID)
			mk := memberLookupKey(kind, id)
			mset[mk] = PreviewMemberRef{Kind: kind, ID: id, BindingRev: lookupRev(kind, id)}
		}
		nextByGroup[g.ID] = mset
	}

	groupIDs := make([]string, 0, len(curByGroup)+len(nextByGroup))
	seenGroup := make(map[string]struct{}, len(curByGroup)+len(nextByGroup))
	for id := range curByGroup {
		seenGroup[id] = struct{}{}
		groupIDs = append(groupIDs, id)
	}
	for id := range nextByGroup {
		if _, ok := seenGroup[id]; !ok {
			seenGroup[id] = struct{}{}
			groupIDs = append(groupIDs, id)
		}
	}
	sort.Strings(groupIDs)

	sortMembers := func(items []PreviewMemberRef) {
		sort.Slice(items, func(i, j int) bool {
			if items[i].Kind != items[j].Kind {
				return items[i].Kind < items[j].Kind
			}
			return items[i].ID < items[j].ID
		})
	}

	diffs := make([]PreviewGroupMemberDiff, 0)
	for _, gid := range groupIDs {
		curSet := curByGroup[gid]
		nextSet := nextByGroup[gid]
		var added, removed []PreviewMemberRef
		for mk, ref := range nextSet {
			if _, existed := curSet[mk]; !existed {
				added = append(added, ref)
			}
		}
		for mk, ref := range curSet {
			if _, exists := nextSet[mk]; !exists {
				removed = append(removed, ref)
			}
		}
		if len(added) == 0 && len(removed) == 0 {
			continue
		}
		sortMembers(added)
		sortMembers(removed)
		diffs = append(diffs, PreviewGroupMemberDiff{
			GroupID: gid,
			Added:   added,
			Removed: removed,
		})
	}
	return diffs
}

type referencedTargetRev struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	TargetID   string `json:"target_id"`
	BindingRev string `json:"binding_rev"`
}

func collectReferencedTargetRevs(
	groups []cpaext.ProviderGroupDTO,
	targets []cpaext.RoutingTargetDTO,
	resolvedBindings []PreviewResolvedBinding,
) []referencedTargetRev {
	catalog := buildTargetCatalog(targets, true, nil, resolvedBindings)
	seen := make(map[string]referencedTargetRev)
	for _, g := range groups {
		for _, m := range g.Members {
			kind := strings.ToLower(strings.TrimSpace(m.Kind))
			id := strings.TrimSpace(m.ID)
			mk := memberLookupKey(kind, id)
			if _, exists := seen[mk]; exists {
				continue
			}
			if idxs := catalog.byKindAndKey[mk]; len(idxs) == 1 {
				t := catalog.targets[idxs[0]]
				seen[mk] = referencedTargetRev{
					Kind:       kind,
					ID:         id,
					TargetID:   t.TargetID,
					BindingRev: strings.TrimSpace(t.BindingRev),
				}
			} else if rb, ok := catalog.resolvedBinding[mk]; ok {
				seen[mk] = referencedTargetRev{
					Kind:       kind,
					ID:         id,
					TargetID:   rb.TargetID,
					BindingRev: strings.TrimSpace(rb.BindingRev),
				}
			}
		}
	}
	out := make([]referencedTargetRev, 0, len(seen))
	for _, item := range seen {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].TargetID < out[j].TargetID
	})
	return out
}

// CanonicalPreviewDigest computes a deterministic SHA-256 hex digest binding
// the policy document, resolved provider_bindings, live target binding_revs,
// normalized member diff, and base policy revision/ETag to prevent post-preview
// target or binding swaps.
func CanonicalPreviewDigest(
	groups []cpaext.ProviderGroupDTO,
	routing cpaext.GroupRoutingDTO,
	resolvedBindings []PreviewResolvedBinding,
	memberDiff []PreviewGroupMemberDiff,
	targets []cpaext.RoutingTargetDTO,
	baseAppliedRev uint64,
	baseETag string,
) (string, error) {
	policyDigest, err := CanonicalPolicyDigest(groups, routing)
	if err != nil {
		return "", err
	}
	bindingsCopy := append([]PreviewResolvedBinding(nil), resolvedBindings...)
	sort.Slice(bindingsCopy, func(i, j int) bool {
		if bindingsCopy[i].Kind != bindingsCopy[j].Kind {
			return bindingsCopy[i].Kind < bindingsCopy[j].Kind
		}
		if bindingsCopy[i].StaticID != bindingsCopy[j].StaticID {
			return bindingsCopy[i].StaticID < bindingsCopy[j].StaticID
		}
		return bindingsCopy[i].TargetID < bindingsCopy[j].TargetID
	})
	targetRevs := collectReferencedTargetRevs(groups, targets, bindingsCopy)
	envelope := struct {
		PolicyDigest   string                   `json:"policy_digest"`
		Bindings       []PreviewResolvedBinding `json:"bindings"`
		TargetRevs     []referencedTargetRev    `json:"target_revs"`
		MemberDiff     []PreviewGroupMemberDiff `json:"member_diff"`
		BaseAppliedRev uint64                   `json:"base_applied_rev"`
		BaseETag       string                   `json:"base_etag"`
	}{
		PolicyDigest:   policyDigest,
		Bindings:       bindingsCopy,
		TargetRevs:     targetRevs,
		MemberDiff:     memberDiff,
		BaseAppliedRev: baseAppliedRev,
		BaseETag:       strings.Trim(strings.TrimSpace(baseETag), `"`),
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
