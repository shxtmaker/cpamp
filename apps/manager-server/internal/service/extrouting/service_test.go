package extrouting

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

type fakeAuthority struct {
	mu           sync.Mutex
	snap         cpaext.AuthoritySnapshot
	writeAllowed bool
	writeReason  string

	targets     []cpaext.RoutingTargetDTO
	policy      cpaext.GroupPolicyDTO
	targets404  bool
	policy404   bool
	putDelay    chan struct{}
	onSnapshot  func(call int, a *fakeAuthority)
	onDo        func(req cpaext.ManagementRequest, a *fakeAuthority) (*cpaext.ManagementResponse, error)
	snapCalls   int
	recordedReq []cpaext.ManagementRequest
}

func newHealthyAuthority() *fakeAuthority {
	return &fakeAuthority{
		snap: cpaext.AuthoritySnapshot{
			Mode:              cpaext.ModeManaged,
			InstallationID:    "inst-001",
			ConnectionID:      "conn-001",
			ConnectionEpoch:   1,
			ServerID:          "srv-alpha",
			IdentityPersisted: true,
			BootID:            "boot-001",
			Supported:         true,
			Writable:          true,
			Capabilities: cpaext.CapabilitiesDTO{
				ServerID:          "srv-alpha",
				IdentityPersisted: true,
				BootID:            "boot-001",
				ContractVersion:   "v1",
				AppliedRev:        1,
				Capabilities:      []string{cpaext.CapGroupRoutingV1, cpaext.CapGroupBindingGuardV1, cpaext.CapKeyHeadersV1},
			},
		},
		writeAllowed: true,
		targets: []cpaext.RoutingTargetDTO{
			{TargetID: "p_primary", TargetKind: "provider", Provider: "openai", DisplayName: "Primary", StaticID: "p_primary", BindingRev: "b1", Available: true},
			{TargetID: "k_primary_1", TargetKind: "key", Provider: "openai", DisplayName: "Primary Key 1", StaticID: "k_primary_1", ParentTargetID: "p_primary", BindingRev: "b1", Available: true},
			{TargetID: "p_backup", TargetKind: "provider", Provider: "openrouter", DisplayName: "Backup", StaticID: "p_backup", BindingRev: "b2", Available: true},
			{TargetID: "pool_qoder_cn", TargetKind: "oauth_pool", Provider: "qoder-cn", DisplayName: "Qoder CN", BindingRev: "b3", Available: true},
		},
		policy: cpaext.GroupPolicyDTO{
			ServerID:   "srv-alpha",
			BootID:     "boot-001",
			AppliedRev: 1,
			ETag:       `"rev-1"`,
			ProviderGroups: []cpaext.ProviderGroupDTO{
				{
					ID:             "coding-primary",
					Name:           "Coding Primary",
					Enabled:        true,
					Strategy:       strategyWeightedRoundRobin,
					FallbackGroups: []string{"coding-backup"},
					Members: []cpaext.GroupMemberDTO{
						{Kind: "provider", ID: "p_primary", Weight: 3},
					},
				},
				{
					ID:       "coding-backup",
					Name:     "Coding Backup",
					Enabled:  true,
					Strategy: strategyRoundRobin,
					Members: []cpaext.GroupMemberDTO{
						{Kind: "provider", ID: "p_backup", Weight: 1},
					},
				},
			},
			GroupRouting: cpaext.GroupRoutingDTO{
				Enabled:       true,
				MaxAttempts:   3,
				DefaultGroup:  "coding-primary",
				UnboundPolicy: unboundPolicyDefault,
				ModelRules: []cpaext.GroupModelRuleDTO{
					{Match: "deepseek-*", Group: "coding-primary"},
				},
			},
		},
	}
}

func (f *fakeAuthority) Snapshot(_ context.Context) (cpaext.AuthoritySnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapCalls++
	if f.onSnapshot != nil {
		f.onSnapshot(f.snapCalls, f)
	}
	return f.snap, nil
}

func (f *fakeAuthority) Capabilities(_ context.Context) (cpaext.CapabilitiesDTO, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.snap.Supported {
		return cpaext.CapabilitiesDTO{}, false, nil
	}
	return f.snap.Capabilities, true, nil
}

func (f *fakeAuthority) WriteAllowed(_ context.Context) (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writeAllowed, f.writeReason
}

func (f *fakeAuthority) Do(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
	f.mu.Lock()
	f.recordedReq = append(f.recordedReq, req)
	hook := f.onDo
	delay := f.putDelay
	f.mu.Unlock()

	if req.Method == http.MethodPut && delay != nil {
		<-delay
	}

	if hook != nil {
		f.mu.Lock()
		resp, err := hook(req, f)
		f.mu.Unlock()
		if resp != nil || err != nil {
			if resp == nil {
				return cpaext.ManagementResponse{}, err
			}
			return *resp, err
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	headers := http.Header{}
	headers.Set(headerCPAServerID, f.snap.ServerID)
	headers.Set(headerCPABootID, f.snap.BootID)

	switch {
	case req.Method == http.MethodGet && req.Path == cpaPathRoutingTargets:
		if f.targets404 {
			return cpaext.ManagementResponse{StatusCode: http.StatusNotFound, Headers: headers, ServerID: f.snap.ServerID, ConnectionEpoch: f.snap.ConnectionEpoch}, nil
		}
		payload, _ := json.Marshal(cpaext.RoutingTargetsDTO{
			ServerID:   f.snap.ServerID,
			BootID:     f.snap.BootID,
			AppliedRev: f.policy.AppliedRev,
			Targets:    f.targets,
		})
		return cpaext.ManagementResponse{StatusCode: http.StatusOK, Headers: headers, Body: payload, ServerID: f.snap.ServerID, ConnectionEpoch: f.snap.ConnectionEpoch}, nil

	case req.Method == http.MethodGet && req.Path == cpaPathRoutingGroupPolicy:
		if f.policy404 {
			return cpaext.ManagementResponse{StatusCode: http.StatusNotFound, Headers: headers, ServerID: f.snap.ServerID, ConnectionEpoch: f.snap.ConnectionEpoch}, nil
		}
		headers.Set("ETag", f.policy.ETag)
		p := f.policy
		p.ServerID = f.snap.ServerID
		p.BootID = f.snap.BootID
		payload, _ := json.Marshal(p)
		return cpaext.ManagementResponse{StatusCode: http.StatusOK, Headers: headers, Body: payload, ServerID: f.snap.ServerID, ConnectionEpoch: f.snap.ConnectionEpoch}, nil

	case req.Method == http.MethodPut && req.Path == cpaPathRoutingGroupPolicy:
		if f.policy404 {
			return cpaext.ManagementResponse{StatusCode: http.StatusNotFound, Headers: headers, ServerID: f.snap.ServerID, ConnectionEpoch: f.snap.ConnectionEpoch}, nil
		}
		ifMatch := strings.TrimSpace(req.Headers.Get("If-Match"))
		if ifMatch == "" {
			return cpaext.ManagementResponse{StatusCode: http.StatusPreconditionRequired, Headers: headers, Body: []byte(`{"error":"precondition_required"}`), ServerID: f.snap.ServerID, ConnectionEpoch: f.snap.ConnectionEpoch}, nil
		}
		var putReq cpaext.GroupPolicyPutRequestDTO
		if err := json.Unmarshal(req.Body, &putReq); err != nil {
			return cpaext.ManagementResponse{StatusCode: http.StatusBadRequest, Headers: headers, Body: []byte(`{"error":"bad_json"}`), ServerID: f.snap.ServerID, ConnectionEpoch: f.snap.ConnectionEpoch}, nil
		}
		if !etagsEquivalent(ifMatch, f.policy.ETag) {
			return cpaext.ManagementResponse{StatusCode: http.StatusPreconditionFailed, Headers: headers, Body: []byte(`{"error":"precondition_failed","message":"etag mismatch"}`), ServerID: f.snap.ServerID, ConnectionEpoch: f.snap.ConnectionEpoch}, nil
		}
		if putReq.ExpectedAppliedRev != nil && *putReq.ExpectedAppliedRev != f.policy.AppliedRev {
			return cpaext.ManagementResponse{StatusCode: http.StatusPreconditionFailed, Headers: headers, Body: []byte(`{"error":"precondition_failed","message":"applied_rev mismatch"}`), ServerID: f.snap.ServerID, ConnectionEpoch: f.snap.ConnectionEpoch}, nil
		}
		f.policy.AppliedRev++
		f.policy.ETag = fmt.Sprintf(`"rev-%d"`, f.policy.AppliedRev)
		f.policy.ProviderGroups = putReq.ProviderGroups
		f.policy.GroupRouting = putReq.GroupRouting
		f.policy.ServerID = f.snap.ServerID
		f.policy.BootID = f.snap.BootID
		headers.Set("ETag", f.policy.ETag)
		payload, _ := json.Marshal(f.policy)
		return cpaext.ManagementResponse{StatusCode: http.StatusOK, Headers: headers, Body: payload, ServerID: f.snap.ServerID, ConnectionEpoch: f.snap.ConnectionEpoch}, nil
	default:
		return cpaext.ManagementResponse{StatusCode: http.StatusNotFound, Headers: headers}, nil
	}
}

func boolPtr(v bool) *bool { return &v }

func TestStaticValidationCyclesDanglingEmptyAndWildcards(t *testing.T) {
	targets := []cpaext.RoutingTargetDTO{
		{TargetID: "p1", TargetKind: "provider", StaticID: "p1", Available: true},
		{TargetID: "k1", TargetKind: "key", StaticID: "k1", ParentTargetID: "p1", Available: true},
		{TargetID: "p2", TargetKind: "provider", StaticID: "p2", Available: true},
	}

	t.Run("detects self-loop and indirect cycles in fallback-groups", func(t *testing.T) {
		selfLoop := []cpaext.ProviderGroupDTO{
			{ID: "g-self", Enabled: true, FallbackGroups: []string{"g-self"}, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1"}}},
		}
		res := ValidateAndAnalyze(nil, selfLoop, cpaext.GroupRoutingDTO{Enabled: true}, targets, true, nil, "", "")
		if res.Valid || !containsSubstr(res.Errors, "self-loop") {
			t.Fatalf("expected self-loop error, got %+v", res)
		}

		indirect := []cpaext.ProviderGroupDTO{
			{ID: "ga", Enabled: true, FallbackGroups: []string{"gb"}, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1"}}},
			{ID: "gb", Enabled: true, FallbackGroups: []string{"gc"}, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p2"}}},
			{ID: "gc", Enabled: true, FallbackGroups: []string{"ga"}, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1"}}},
		}
		res2 := ValidateAndAnalyze(nil, indirect, cpaext.GroupRoutingDTO{Enabled: true}, targets, true, nil, "", "")
		if res2.Valid || !containsSubstr(res2.Errors, "cyclic fallback-groups") {
			t.Fatalf("expected indirect cycle error, got %+v", res2)
		}
	})

	t.Run("rejects dangling IDs, overlapping credentials, empty enabled group, duplicate group IDs, and illegal wildcards", func(t *testing.T) {
		groups := []cpaext.ProviderGroupDTO{
			{ID: "dup", Enabled: true, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "missing-provider"}}},
			{ID: "DUP", Enabled: true, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1"}}},
			{ID: "empty-on", Enabled: true, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1", Enabled: boolPtr(false)}}},
			{ID: "overlap", Enabled: true, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1"}, {Kind: "key", ID: "k1"}}},
		}
		routing := cpaext.GroupRoutingDTO{
			Enabled:       true,
			DefaultGroup:  "missing-default",
			UnboundPolicy: "invalid-policy",
			ModelRules: []cpaext.GroupModelRuleDTO{
				{Match: "gpt-**", Group: "dup"},
				{Match: "claude-[0-9]", Group: "missing-rule-group"},
				{Match: "*a*b*c*d*e*", Group: "dup"},
			},
			ClientKeyBindings: []cpaext.ClientKeyBindingDTO{
				{ClientID: "c1", Group: "dup", AllowedGroups: []string{"overlap"}},
			},
		}
		res := ValidateAndAnalyze(nil, groups, routing, targets, true, nil, "", "")
		if res.Valid {
			t.Fatalf("expected invalid policy, got %+v", res)
		}
		for _, want := range []string{
			"dangling member reference",
			"duplicate group id",
			"enabled group must contain at least one enabled member",
			"overlapping credentials",
			"dangling group reference",
			"illegal wildcard pattern",
			"must be listed in allowed-groups",
		} {
			if !containsSubstr(res.Errors, want) {
				t.Fatalf("missing expected error containing %q in %v", want, res.Errors)
			}
		}
	})

	t.Run("enforces maximum 32 reachable groups limit", func(t *testing.T) {
		buildChain := func(n int) []cpaext.ProviderGroupDTO {
			gs := make([]cpaext.ProviderGroupDTO, n)
			for i := 0; i < n; i++ {
				var fb []string
				if i+1 < n {
					fb = []string{fmt.Sprintf("g-%02d", i+1)}
				}
				gs[i] = cpaext.ProviderGroupDTO{
					ID:             fmt.Sprintf("g-%02d", i),
					Enabled:        true,
					FallbackGroups: fb,
					Members:        []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1"}},
				}
			}
			return gs
		}
		if res := ValidateAndAnalyze(nil, buildChain(32), cpaext.GroupRoutingDTO{Enabled: true}, targets, true, nil, "", ""); !res.Valid {
			t.Fatalf("32 reachable groups should pass, got errors=%v", res.Errors)
		}
		res33 := ValidateAndAnalyze(nil, buildChain(33), cpaext.GroupRoutingDTO{Enabled: true}, targets, true, nil, "", "")
		if res33.Valid || !containsSubstr(res33.Errors, "maximum allowed is 32") {
			t.Fatalf("33 reachable groups should fail, got %+v", res33)
		}
	})

	t.Run("accepts brand-new static IDs declared via single-transaction provider_bindings", func(t *testing.T) {
		groups := []cpaext.ProviderGroupDTO{
			{ID: "new-group", Enabled: true, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p_new_static"}}},
		}
		bindings := []cpaext.ProviderBindingUpsertDTO{
			{Kind: "provider", StaticID: "p_new_static", Name: "New Provider"},
		}
		res := ValidateAndAnalyze(nil, groups, cpaext.GroupRoutingDTO{Enabled: true, DefaultGroup: "new-group"}, targets, true, bindings, "gpt-5", "")
		if !res.Valid {
			t.Fatalf("expected provider_bindings static_id to resolve cleanly, got errors=%v", res.Errors)
		}
	})
}

func TestPreviewChainResolutionAndHighRiskPreviewIDConfirmation(t *testing.T) {
	ctx := context.Background()
	auth := newHealthyAuthority()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	svc := New(auth, Options{
		Clock:      func() time.Time { return now },
		PreviewTTL: 2 * time.Minute,
	})

	candidateGroups := []cpaext.ProviderGroupDTO{
		{
			ID:             "coding-primary",
			Enabled:        true,
			Strategy:       strategyWeightedRoundRobin,
			FallbackGroups: []string{"coding-backup"},
			Members:        []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p_primary", Weight: 3}},
		},
		{
			ID:       "coding-backup",
			Enabled:  true,
			Strategy: strategyRoundRobin,
			Members:  []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p_backup", Weight: 1}},
		},
	}
	denyRouting := cpaext.GroupRoutingDTO{
		Enabled:       true,
		MaxAttempts:   3,
		DefaultGroup:  "coding-primary",
		UnboundPolicy: unboundPolicyDeny,
		ModelRules:    []cpaext.GroupModelRuleDTO{{Match: "deepseek-*", Group: "coding-primary"}},
		ClientKeyBindings: []cpaext.ClientKeyBindingDTO{
			{ClientID: "c_ide", Group: "coding-primary", AllowedGroups: []string{"coding-primary", "coding-backup"}},
		},
	}

	// 1. Preview bound client with explicit group prefix preserving embedded slash and suffix.
	prevBound, err := svc.Preview(ctx, "tab-session-A", RoutingPreviewRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		ProviderGroups:          candidateGroups,
		GroupRouting:            denyRouting,
		SampleModel:             "@group/coding-backup/openrouter/claude-3.7-sonnet(high)",
		SampleClientID:          "c_ide",
	})
	if err != nil {
		t.Fatalf("Preview bound client: %v", err)
	}
	if !prevBound.Valid || prevBound.PreviewID == "" {
		t.Fatalf("expected valid preview with preview_id, got %+v", prevBound)
	}
	if !equalStringSlices(prevBound.ResolvedChain, []string{"coding-backup"}) {
		t.Fatalf("resolved_chain = %v, want [coding-backup]", prevBound.ResolvedChain)
	}
	if !containsSubstr(prevBound.Warnings, "HIGH_RISK") {
		t.Fatalf("expected HIGH_RISK warning for default->deny, got %v", prevBound.Warnings)
	}
	if !containsSubstr(prevBound.AffectedClients, "unbound:*") || !containsSubstr(prevBound.AffectedClients, "c_ide") {
		t.Fatalf("expected affected_clients to include unbound:* and c_ide, got %v", prevBound.AffectedClients)
	}

	// 2. Saving high-risk default->deny without preview_id is rejected (428).
	_, err = svc.SaveGroupPolicy(ctx, "tab-session-A", `"rev-1"`, GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		ProviderGroups:          candidateGroups,
		GroupRouting:            denyRouting,
	})
	if !errors.Is(err, ErrPreviewRequired) || HTTPStatusOf(err) != http.StatusPreconditionRequired {
		t.Fatalf("expected 428 ErrPreviewRequired without preview_id, got %v", err)
	}

	// 3. Missing client session header is rejected (400).
	_, err = svc.SaveGroupPolicy(ctx, "", `"rev-1"`, GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		PreviewID:               prevBound.PreviewID,
		ProviderGroups:          candidateGroups,
		GroupRouting:            denyRouting,
	})
	if !errors.Is(err, ErrClientSessionRequired) || HTTPStatusOf(err) != http.StatusBadRequest {
		t.Fatalf("expected 400 ErrClientSessionRequired, got %v", err)
	}

	// 4. Different browser tab session is rejected (409 ErrPreviewSessionMismatch).
	_, err = svc.SaveGroupPolicy(ctx, "tab-session-B", `"rev-1"`, GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		PreviewID:               prevBound.PreviewID,
		ProviderGroups:          candidateGroups,
		GroupRouting:            denyRouting,
	})
	if !errors.Is(err, ErrPreviewSessionMismatch) || HTTPStatusOf(err) != http.StatusConflict {
		t.Fatalf("expected 409 ErrPreviewSessionMismatch, got %v", err)
	}

	// 5. Mutating policy after preview is rejected (409 ErrPreviewDigestMismatch).
	mutatedRouting := denyRouting
	mutatedRouting.MaxAttempts = 5
	_, err = svc.SaveGroupPolicy(ctx, "tab-session-A", `"rev-1"`, GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		PreviewID:               prevBound.PreviewID,
		ProviderGroups:          candidateGroups,
		GroupRouting:            mutatedRouting,
	})
	if !errors.Is(err, ErrPreviewDigestMismatch) || HTTPStatusOf(err) != http.StatusConflict {
		t.Fatalf("expected 409 ErrPreviewDigestMismatch, got %v", err)
	}

	// 6. Expired preview_id is rejected using virtual clock (no time.Sleep).
	now = now.Add(3 * time.Minute)
	_, err = svc.SaveGroupPolicy(ctx, "tab-session-A", `"rev-1"`, GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		PreviewID:               prevBound.PreviewID,
		ProviderGroups:          candidateGroups,
		GroupRouting:            denyRouting,
	})
	if !errors.Is(err, ErrPreviewExpired) || HTTPStatusOf(err) != http.StatusConflict {
		t.Fatalf("expected 409 ErrPreviewExpired, got %v", err)
	}

	// 7. Re-previewing and saving with exact session + policy succeeds, and preview_id is single-use.
	prevFresh, err := svc.Preview(ctx, "tab-session-A", RoutingPreviewRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		ProviderGroups:          candidateGroups,
		GroupRouting:            denyRouting,
		SampleModel:             "deepseek-r1",
	})
	if err != nil || !prevFresh.Valid {
		t.Fatalf("fresh preview failed: %+v %v", prevFresh, err)
	}
	saved, err := svc.SaveGroupPolicy(ctx, "tab-session-A", `"rev-1"`, GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		PreviewID:               prevFresh.PreviewID,
		ProviderGroups:          candidateGroups,
		GroupRouting:            denyRouting,
	})
	if err != nil {
		t.Fatalf("SaveGroupPolicy with valid preview_id failed: %v", err)
	}
	if saved.AppliedRev != 2 || saved.ETag != `"rev-2"` {
		t.Fatalf("unexpected saved response: %+v", saved)
	}
	// Replaying consumed preview_id must be rejected.
	_, err = svc.SaveGroupPolicy(ctx, "tab-session-A", `"rev-2"`, GroupPolicySaveRequest{
		ETag:                    `"rev-2"`,
		ExpectedAppliedRev:      SafeUint64Ptr(2),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		PreviewID:               prevFresh.PreviewID,
		ProviderGroups:          candidateGroups,
		GroupRouting:            denyRouting,
	})
	if !errors.Is(err, ErrPreviewInvalid) {
		t.Fatalf("replaying consumed preview_id = %v, want ErrPreviewInvalid", err)
	}
}

func TestConcurrentSameETagSaveReturns412ToLoser(t *testing.T) {
	ctx := context.Background()
	auth := newHealthyAuthority()
	gate := make(chan struct{})
	auth.putDelay = gate
	svc := New(auth, Options{})

	saveReq := GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		ProviderGroups:          auth.policy.ProviderGroups,
		GroupRouting: cpaext.GroupRoutingDTO{
			Enabled:       true,
			MaxAttempts:   4,
			DefaultGroup:  "coding-primary",
			UnboundPolicy: unboundPolicyDefault,
		},
	}

	const workers = 4
	results := make(chan error, workers)
	var ready sync.WaitGroup
	ready.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			ready.Done()
			_, err := svc.SaveGroupPolicy(ctx, "tab-race", `"rev-1"`, saveReq)
			results <- err
		}()
	}
	ready.Wait()
	close(gate)

	successes := 0
	preconditionFailed := 0
	for i := 0; i < workers; i++ {
		err := <-results
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrPreconditionFailed) && HTTPStatusOf(err) == http.StatusPreconditionFailed:
			preconditionFailed++
		default:
			t.Fatalf("unexpected concurrent save error: %v", err)
		}
	}
	if successes != 1 || preconditionFailed != workers-1 {
		t.Fatalf("concurrent same-ETag results: successes=%d, 412=%d (want 1 and %d)", successes, preconditionFailed, workers-1)
	}
}

func TestABAGenerationValidationAndIdentityPersistence(t *testing.T) {
	ctx := context.Background()

	t.Run("blocks writes when identity_persisted is false while keeping reads working", func(t *testing.T) {
		auth := newHealthyAuthority()
		auth.snap.IdentityPersisted = false
		auth.snap.Capabilities.IdentityPersisted = false
		svc := New(auth, Options{})

		if res, err := svc.GetGroupPolicy(ctx); err != nil || res.Status != StatusOK {
			t.Fatalf("expected read-only GetGroupPolicy to succeed, got (%+v, %v)", res, err)
		}
		_, err := svc.SaveGroupPolicy(ctx, "sess", `"rev-1"`, GroupPolicySaveRequest{
			ETag:           `"rev-1"`,
			ProviderGroups: auth.policy.ProviderGroups,
			GroupRouting:   auth.policy.GroupRouting,
		})
		if !errors.Is(err, ErrIdentityNotPersisted) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("expected 409 ErrIdentityNotPersisted, got %v", err)
		}
	})

	t.Run("detects A->B->A epoch advance between Preview and SaveGroupPolicy even when server_id returns to A", func(t *testing.T) {
		auth := newHealthyAuthority()
		svc := New(auth, Options{})

		denyRouting := auth.policy.GroupRouting
		denyRouting.UnboundPolicy = unboundPolicyDeny

		prev, err := svc.Preview(ctx, "sess-aba", RoutingPreviewRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            denyRouting,
		})
		if err != nil || !prev.Valid {
			t.Fatalf("Preview failed: %+v %v", prev, err)
		}

		// Simulate gateway switch A (epoch 1) -> B (epoch 2) -> A (epoch 3).
		auth.mu.Lock()
		auth.snap.ConnectionEpoch = 2
		auth.snap.ServerID = "srv-beta"
		auth.snap.Capabilities.ServerID = "srv-beta"
		auth.mu.Unlock()
		if _, err := svc.GetTargets(ctx); err != nil {
			t.Fatalf("GetTargets on B (epoch 2): %v", err)
		}

		auth.mu.Lock()
		auth.snap.ConnectionEpoch = 3
		auth.snap.ServerID = "srv-alpha"
		auth.snap.Capabilities.ServerID = "srv-alpha"
		auth.mu.Unlock()

		_, err = svc.SaveGroupPolicy(ctx, "sess-aba", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(3),
			PreviewID:               prev.PreviewID,
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            denyRouting,
		})
		if !errors.Is(err, ErrGenerationMismatch) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("expected 409 ErrGenerationMismatch on A->B->A preview replay, got %v", err)
		}
	})

	t.Run("detects mid-flight A->B->A epoch jump during GetTargets", func(t *testing.T) {
		auth := newHealthyAuthority()
		auth.onSnapshot = func(call int, a *fakeAuthority) {
			if call == 2 {
				// Same ServerID & BootID, but epoch jumped 1 -> 3 (A->B->A).
				a.snap.ConnectionEpoch = 3
			}
		}
		svc := New(auth, Options{})
		_, err := svc.GetTargets(ctx)
		if !errors.Is(err, ErrGenerationMismatch) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("expected 409 ErrGenerationMismatch on mid-flight A->B->A, got %v", err)
		}
	})

	t.Run("detects silent server_id swap under same connection_epoch and boot_id mismatch", func(t *testing.T) {
		auth := newHealthyAuthority()
		svc := New(auth, Options{})
		if _, err := svc.GetTargets(ctx); err != nil {
			t.Fatalf("initial GetTargets: %v", err)
		}

		// Silent swap to srv-beta without incrementing connection_epoch.
		auth.mu.Lock()
		auth.snap.ServerID = "srv-beta"
		auth.snap.Capabilities.ServerID = "srv-beta"
		auth.mu.Unlock()
		if _, err := svc.GetTargets(ctx); !errors.Is(err, ErrGenerationMismatch) {
			t.Fatalf("expected ErrGenerationMismatch on silent server swap, got %v", err)
		}

		// Restore srv-alpha at epoch 2, but inject mismatched X-CPA-Boot-ID in response.
		auth.mu.Lock()
		auth.snap.ConnectionEpoch = 2
		auth.snap.ServerID = "srv-alpha"
		auth.snap.Capabilities.ServerID = "srv-alpha"
		auth.onDo = func(req cpaext.ManagementRequest, a *fakeAuthority) (*cpaext.ManagementResponse, error) {
			h := http.Header{}
			h.Set(headerCPAServerID, "srv-alpha")
			h.Set(headerCPABootID, "boot-restarted")
			return &cpaext.ManagementResponse{
				StatusCode:      http.StatusOK,
				Headers:         h,
				Body:            []byte(`{"server_id":"srv-alpha","boot_id":"boot-restarted","applied_rev":1,"targets":[]}`),
				ServerID:        "srv-alpha",
				ConnectionEpoch: 2,
			}, nil
		}
		auth.mu.Unlock()
		if _, err := svc.GetTargets(ctx); !errors.Is(err, ErrGenerationMismatch) {
			t.Fatalf("expected ErrGenerationMismatch on boot_id mismatch, got %v", err)
		}
	})
}

func TestUnsupportedCPA404NeverFallsBackToV0(t *testing.T) {
	ctx := context.Background()
	auth := newHealthyAuthority()
	auth.targets404 = true
	auth.policy404 = true
	svc := New(auth, Options{})

	targetsResp, err := svc.GetTargets(ctx)
	if err != nil || targetsResp.Status != StatusUnsupported || len(targetsResp.Targets) != 0 {
		t.Fatalf("GetTargets on 404 CPA = (%+v, %v), want status=%s", targetsResp, err, StatusUnsupported)
	}
	policyResp, err := svc.GetGroupPolicy(ctx)
	if err != nil || policyResp.Status != StatusUnsupported || len(policyResp.ProviderGroups) != 0 {
		t.Fatalf("GetGroupPolicy on 404 CPA = (%+v, %v), want status=%s", policyResp, err, StatusUnsupported)
	}
	_, err = svc.SaveGroupPolicy(ctx, "sess", `"rev-1"`, GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		ProviderGroups:          auth.policy.ProviderGroups,
		GroupRouting:            auth.policy.GroupRouting,
	})
	if !errors.Is(err, ErrUnsupported) || HTTPStatusOf(err) != http.StatusNotImplemented {
		t.Fatalf("SaveGroupPolicy on 404 CPA = %v, want 501 ErrUnsupported", err)
	}

	for _, req := range auth.recordedReq {
		if strings.HasPrefix(req.Path, "/v0") {
			t.Fatalf("must never fall back to /v0 management endpoint, saw %s", req.Path)
		}
	}
}

func TestTrialHoldSafeReadAndWriteFreezeWithRealSQLite(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "extrouting_trial.sqlite")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	auth := newHealthyAuthority()
	trialActive := true
	svc := New(auth, Options{
		DB:              rawDB,
		TrialHoldActive: func() bool { return trialActive },
	})

	// 1. Before Wave 1 migrations (ext_cpa_* tables missing during 60s Trial Hold):
	// Reads return HTTP 200 status="trial_hold_uninitialized" without SQL errors;
	// writes are strictly blocked with 503 ErrTrialHold.
	targetsResp, err := svc.GetTargets(ctx)
	if err != nil || targetsResp.Status != StatusTrialHoldUninitialized {
		t.Fatalf("uninitialized GetTargets = (%+v, %v), want status=%s", targetsResp, err, StatusTrialHoldUninitialized)
	}
	policyResp, err := svc.GetGroupPolicy(ctx)
	if err != nil || policyResp.Status != StatusTrialHoldUninitialized {
		t.Fatalf("uninitialized GetGroupPolicy = (%+v, %v), want status=%s", policyResp, err, StatusTrialHoldUninitialized)
	}
	prevResp, err := svc.Preview(ctx, "sess-trial", RoutingPreviewRequest{
		ProviderGroups: auth.policy.ProviderGroups,
		GroupRouting:   auth.policy.GroupRouting,
		SampleModel:    "deepseek-chat",
	})
	if err != nil || prevResp.Valid || prevResp.PreviewID != "" || prevResp.Status != StatusTrialHoldUninitialized {
		t.Fatalf("uninitialized Preview = (%+v, %v), want status=%s without preview_id", prevResp, err, StatusTrialHoldUninitialized)
	}
	_, err = svc.SaveGroupPolicy(ctx, "sess-trial", `"rev-1"`, GroupPolicySaveRequest{
		ETag:           `"rev-1"`,
		ProviderGroups: auth.policy.ProviderGroups,
		GroupRouting:   auth.policy.GroupRouting,
	})
	if !errors.Is(err, ErrTrialHold) || HTTPStatusOf(err) != http.StatusServiceUnavailable {
		t.Fatalf("SaveGroupPolicy during Trial Hold = %v, want 503 ErrTrialHold", err)
	}

	// 2. After Wave 1 tables are migrated, while Trial Hold is still active:
	// Reads proxy live read-only snapshots without DB writes; writes stay blocked.
	if err := sqlite.MigrateExtCPAWave1(rawDB); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	targetsReady, err := svc.GetTargets(ctx)
	if err != nil || targetsReady.Status != StatusOK || len(targetsReady.Targets) == 0 {
		t.Fatalf("migrated Trial Hold GetTargets = (%+v, %v)", targetsReady, err)
	}
	_, err = svc.SaveGroupPolicy(ctx, "sess-trial", `"rev-1"`, GroupPolicySaveRequest{
		ETag:           `"rev-1"`,
		ProviderGroups: auth.policy.ProviderGroups,
		GroupRouting:   auth.policy.GroupRouting,
	})
	if !errors.Is(err, ErrTrialHold) {
		t.Fatalf("SaveGroupPolicy while Trial Hold active = %v, want ErrTrialHold", err)
	}

	// 3. Once Trial Hold releases, writes succeed and record an audit event.
	trialActive = false
	saved, err := svc.SaveGroupPolicy(ctx, "sess-live", `"rev-1"`, GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		ProviderGroups:          auth.policy.ProviderGroups,
		GroupRouting:            auth.policy.GroupRouting,
	})
	if err != nil || saved.AppliedRev != 2 {
		t.Fatalf("SaveGroupPolicy after Trial Hold release = (%+v, %v)", saved, err)
	}
	var auditCount int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM ext_cpa_audit_events WHERE category = 'routing'`).Scan(&auditCount); err != nil {
		t.Fatalf("query audit count: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("expected 1 routing audit event, got %d", auditCount)
	}

	// 4. Persisted ext_cpa_control_epochs guard catches connection_epoch regression
	// across service restarts.
	if _, err := rawDB.Exec(
		`INSERT INTO ext_cpa_control_epochs (installation_id, connection_id, server_id, boot_id, connection_epoch, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		"inst-001", "conn-001", "srv-alpha", "boot-001", 5, time.Now().UTC().UnixMilli(),
	); err != nil {
		t.Fatalf("seed ext_cpa_control_epochs: %v", err)
	}
	restartedSvc := New(auth, Options{
		DB:              rawDB,
		TrialHoldActive: func() bool { return false },
	})
	if _, err := restartedSvc.GetTargets(ctx); !errors.Is(err, ErrGenerationMismatch) {
		t.Fatalf("expected ErrGenerationMismatch when authority epoch 1 < persisted epoch 5, got %v", err)
	}
}

func TestResolveGroupChainPrefixFormatsAndACL(t *testing.T) {
	groups := []cpaext.ProviderGroupDTO{
		{ID: "primary", Enabled: true, FallbackGroups: []string{"disabled-mid", "backup"}, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1"}}},
		{ID: "disabled-mid", Enabled: false, FallbackGroups: []string{"backup"}, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p2"}}},
		{ID: "backup", Enabled: true, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p2"}}},
		{ID: "restricted", Enabled: true, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p2"}}},
	}
	routing := cpaext.GroupRoutingDTO{
		Enabled:       true,
		DefaultGroup:  "primary",
		UnboundPolicy: unboundPolicyDefault,
		ModelRules:    []cpaext.GroupModelRuleDTO{{Match: "claude-*", Group: "backup"}},
		ClientKeyBindings: []cpaext.ClientKeyBindingDTO{
			{ClientID: "c_limited", Group: "primary", AllowedGroups: []string{"primary", "backup"}},
		},
	}

	// group:<id>/<model> single-strip preserves embedded slash and routes to primary -> backup (skipping disabled-mid).
	chain, denied, _ := ResolveGroupChain(groups, routing, "group:primary/anthropic/claude-sonnet-4(high)", "")
	if denied || !equalStringSlices(chain, []string{"primary", "backup"}) {
		t.Fatalf("group: prefix chain = (%v, denied=%v), want [primary backup]", chain, denied)
	}

	// Model rule match when no explicit prefix.
	chain2, denied2, _ := ResolveGroupChain(groups, routing, "claude-opus-4-6(high)", "")
	if denied2 || !equalStringSlices(chain2, []string{"backup"}) {
		t.Fatalf("model rule chain = (%v, denied=%v), want [backup]", chain2, denied2)
	}

	// Bound client requesting group outside allowed-groups is denied (403).
	chain3, denied3, reason3 := ResolveGroupChain(groups, routing, "@group/restricted/gpt-5", "c_limited")
	if !denied3 || len(chain3) != 0 || !strings.Contains(reason3, "403") {
		t.Fatalf("out-of-ACL explicit group = (%v, denied=%v, reason=%q), want denied 403", chain3, denied3, reason3)
	}
}

func TestResolveStrongETagStatusMapping(t *testing.T) {
	// Missing both header and body -> 428 Precondition Required.
	if _, err := resolveStrongETag("", ""); !errors.Is(err, ErrPreconditionRequired) || HTTPStatusOf(err) != http.StatusPreconditionRequired {
		t.Fatalf("missing ETag = (%v, status=%d), want 428 ErrPreconditionRequired", err, HTTPStatusOf(err))
	}
	// Weak and wildcard ETags -> 412 Precondition Failed.
	for _, tc := range [][2]string{
		{`W/"rev-1"`, ""},
		{`w/"rev-1"`, ""},
		{"*", ""},
		{"", `W/"rev-1"`},
		{"", "*"},
	} {
		if _, err := resolveStrongETag(tc[0], tc[1]); !errors.Is(err, ErrPreconditionFailed) || HTTPStatusOf(err) != http.StatusPreconditionFailed {
			t.Fatalf("resolveStrongETag(%q, %q) = (%v, status=%d), want 412 ErrPreconditionFailed", tc[0], tc[1], err, HTTPStatusOf(err))
		}
	}
	// Strong ETag succeeds.
	got, err := resolveStrongETag(`"rev-1"`, `"rev-1"`)
	if err != nil || got != `"rev-1"` {
		t.Fatalf("resolveStrongETag strong = (%q, %v), want \"rev-1\", nil", got, err)
	}
}

func containsSubstr(items []string, sub string) bool {
	for _, item := range items {
		if strings.Contains(item, sub) {
			return true
		}
	}
	return false
}

type sharedPreviewVectorDoc struct {
	SchemaVersion                  int `json:"schema_version"`
	HTTP428PreviewRequiredContract struct {
		Status          int    `json:"status"`
		Error           string `json:"error"`
		Code            string `json:"code"`
		PreviewRequired bool   `json:"preview_required"`
	} `json:"http_428_preview_required_contract"`
	Vectors []sharedPreviewVector `json:"vectors"`
}

type sharedPreviewVector struct {
	ID              string                   `json:"id"`
	Description     string                   `json:"description"`
	Initial         *sharedPreviewPolicyPair `json:"initial"`
	Draft           sharedPreviewPolicyPair  `json:"draft"`
	PreviewRequired bool                     `json:"preview_required"`
}

type sharedPreviewPolicyPair struct {
	ProviderGroups []cpaext.ProviderGroupDTO `json:"provider-groups"`
	GroupRouting   cpaext.GroupRoutingDTO    `json:"group-routing"`
}

func loadSharedPreviewVectors(t *testing.T) sharedPreviewVectorDoc {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve current test file path")
	}
	fixturePath := filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "..", "..", "tests", "fixtures", "group-policy-preview-vectors.json")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read shared preview vectors fixture %s: %v", fixturePath, err)
	}
	var doc sharedPreviewVectorDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal shared preview vectors fixture: %v", err)
	}
	if len(doc.Vectors) == 0 {
		t.Fatal("shared preview vectors fixture contains no vectors")
	}
	return doc
}

// TestSharedGroupPolicyPreviewVectors migrates evidence/preview_test.go (F07) and
// verifies Manager high-risk transition detection against the shared JSON fixture
// consumed by both Go and Web Vitest suites.
func TestSharedGroupPolicyPreviewVectors(t *testing.T) {
	doc := loadSharedPreviewVectors(t)
	targets := []cpaext.RoutingTargetDTO{
		{TargetID: "p_primary", TargetKind: "provider", StaticID: "p_primary", Available: true},
	}

	sawReenableDeny := false
	for _, vec := range doc.Vectors {
		vec := vec
		if vec.ID == "disabled_deny_to_enabled_deny" {
			sawReenableDeny = true
		}
		t.Run(vec.ID, func(t *testing.T) {
			var cur *cpaext.GroupPolicyDTO
			if vec.Initial != nil {
				cur = &cpaext.GroupPolicyDTO{
					ProviderGroups: vec.Initial.ProviderGroups,
					GroupRouting:   vec.Initial.GroupRouting,
				}
			}
			got := IsHighRiskPolicyTransition(cur, vec.Draft.GroupRouting)
			if got != vec.PreviewRequired {
				t.Fatalf("IsHighRiskPolicyTransition(%s) = %v, want %v (%s)", vec.ID, got, vec.PreviewRequired, vec.Description)
			}
			analysis := ValidateAndAnalyze(cur, vec.Draft.ProviderGroups, vec.Draft.GroupRouting, targets, true, nil, "", "")
			if !analysis.Valid {
				t.Fatalf("ValidateAndAnalyze(%s) invalid: %v", vec.ID, analysis.Errors)
			}
			if analysis.HighRiskSwitch != vec.PreviewRequired {
				t.Fatalf("ValidateAndAnalyze(%s).HighRiskSwitch = %v, want %v", vec.ID, analysis.HighRiskSwitch, vec.PreviewRequired)
			}
		})
	}
	if !sawReenableDeny {
		t.Fatal("shared preview vectors must include disabled_deny_to_enabled_deny")
	}
}

func TestDisabledDenyToEnabledDenyAndStalePreviewHandling(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)

	t.Run("ReEnablingDenyPolicyRequiresPreviewAndReturnsStructured428", func(t *testing.T) {
		auth := newHealthyAuthority()
		auth.policy.GroupRouting.Enabled = false
		auth.policy.GroupRouting.UnboundPolicy = unboundPolicyDeny
		svc := New(auth, Options{Clock: func() time.Time { return now }, PreviewTTL: 2 * time.Minute})

		nextRouting := auth.policy.GroupRouting
		nextRouting.Enabled = true

		// Direct save without preview_id must return HTTP 428 with PreviewRequired=true.
		_, err := svc.SaveGroupPolicy(ctx, "tab-f07", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            nextRouting,
		})
		var se *ServiceError
		if !errors.Is(err, ErrPreviewRequired) || !errors.As(err, &se) ||
			se.HTTPStatus != http.StatusPreconditionRequired ||
			se.Code != "preview_confirmation_required" ||
			!se.PreviewRequired {
			t.Fatalf("expected structured 428 preview_confirmation_required with PreviewRequired=true, got err=%v se=%#v", err, se)
		}

		// Preview reports PreviewRequired=true and issues a valid preview_id.
		prev, err := svc.Preview(ctx, "tab-f07", RoutingPreviewRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            nextRouting,
		})
		if err != nil || !prev.Valid || !prev.PreviewRequired || prev.PreviewID == "" {
			t.Fatalf("Preview = (%#v, %v), want valid preview with PreviewRequired=true", prev, err)
		}

		// Expired preview_id fails cleanly with 409 preview_expired and PreviewRequired=true.
		now = now.Add(3 * time.Minute)
		_, err = svc.SaveGroupPolicy(ctx, "tab-f07", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			PreviewID:               prev.PreviewID,
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            nextRouting,
		})
		se = nil
		if !errors.Is(err, ErrPreviewExpired) || !errors.As(err, &se) ||
			se.HTTPStatus != http.StatusConflict ||
			se.Code != "preview_expired" ||
			!se.PreviewRequired {
			t.Fatalf("expired high-risk preview = (%v, %#v), want 409 preview_expired with PreviewRequired=true", err, se)
		}

		// Fresh preview + save succeeds.
		prev2, err := svc.Preview(ctx, "tab-f07", RoutingPreviewRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            nextRouting,
		})
		if err != nil || !prev2.Valid || !prev2.PreviewRequired {
			t.Fatalf("re-preview failed: (%#v, %v)", prev2, err)
		}
		saved, err := svc.SaveGroupPolicy(ctx, "tab-f07", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			PreviewID:               prev2.PreviewID,
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            nextRouting,
		})
		if err != nil || saved.AppliedRev != 2 || !saved.GroupRouting.Enabled {
			t.Fatalf("SaveGroupPolicy with fresh preview_id = (%#v, %v)", saved, err)
		}
	})

	t.Run("NormalEditAfterPreviewRejectsStalePreviewIDAndSucceedsWithoutPreviewID", func(t *testing.T) {
		auth := newHealthyAuthority()
		svc := New(auth, Options{Clock: func() time.Time { return now }, PreviewTTL: 2 * time.Minute})

		// User previews a routine non-high-risk edit.
		routingV1 := auth.policy.GroupRouting
		routingV1.MaxAttempts = 4
		prev, err := svc.Preview(ctx, "tab-normal", RoutingPreviewRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            routingV1,
		})
		if err != nil || !prev.Valid || prev.PreviewRequired || prev.PreviewID == "" {
			t.Fatalf("routine preview = (%#v, %v), want Valid=true PreviewRequired=false", prev, err)
		}

		// User edits draft further (MaxAttempts=5); passing the stale preview_id is rejected
		// with 409 preview_digest_mismatch (PreviewRequired=false).
		routingV2 := auth.policy.GroupRouting
		routingV2.MaxAttempts = 5
		_, err = svc.SaveGroupPolicy(ctx, "tab-normal", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			PreviewID:               prev.PreviewID,
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            routingV2,
		})
		var se *ServiceError
		if !errors.Is(err, ErrPreviewDigestMismatch) || !errors.As(err, &se) ||
			se.HTTPStatus != http.StatusConflict ||
			se.Code != "preview_digest_mismatch" ||
			se.PreviewRequired {
			t.Fatalf("stale preview on routine edit = (%v, %#v), want 409 preview_digest_mismatch PreviewRequired=false", err, se)
		}

		// Omitting the stale preview_id on a routine non-high-risk save succeeds cleanly.
		saved, err := svc.SaveGroupPolicy(ctx, "tab-normal", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            routingV2,
		})
		if err != nil || saved.AppliedRev != 2 || saved.GroupRouting.MaxAttempts != 5 {
			t.Fatalf("routine save without stale preview_id = (%#v, %v)", saved, err)
		}
	})

	t.Run("NonHighRiskPreviewCannotBypassLaterHighRiskTransition", func(t *testing.T) {
		auth := newHealthyAuthority()
		// Start already enabled+deny so preview is non-high-risk.
		auth.policy.GroupRouting.Enabled = true
		auth.policy.GroupRouting.UnboundPolicy = unboundPolicyDeny
		svc := New(auth, Options{Clock: func() time.Time { return now }, PreviewTTL: 2 * time.Minute})

		targetRouting := auth.policy.GroupRouting
		targetRouting.MaxAttempts = 4
		prev, err := svc.Preview(ctx, "tab-drift", RoutingPreviewRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            targetRouting,
		})
		if err != nil || !prev.Valid || prev.PreviewRequired {
			t.Fatalf("initial non-high-risk preview = (%#v, %v)", prev, err)
		}

		// Server policy transitions to disabled+deny; re-enabling deny is now high-risk,
		// so reusing the earlier non-high-risk preview must be rejected with 428.
		auth.mu.Lock()
		auth.policy.GroupRouting.Enabled = false
		auth.mu.Unlock()

		_, err = svc.SaveGroupPolicy(ctx, "tab-drift", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			PreviewID:               prev.PreviewID,
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            targetRouting,
		})
		var se *ServiceError
		if !errors.Is(err, ErrPreviewRequired) || !errors.As(err, &se) ||
			se.HTTPStatus != http.StatusPreconditionRequired ||
			!se.PreviewRequired {
			t.Fatalf("reusing non-high-risk preview on high-risk transition = (%v, %#v), want 428 PreviewRequired=true", err, se)
		}
	})
}
