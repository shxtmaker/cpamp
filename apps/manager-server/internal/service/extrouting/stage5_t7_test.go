package extrouting

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpa"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

func TestStage5_V03_TargetUniquenessBindingRevAndPostPreviewSwapDefense(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)

	makeAuth := func() *fakeAuthority {
		a := newHealthyAuthority()
		a.targets = []cpaext.RoutingTargetDTO{
			{TargetID: "prov-north-1", TargetKind: "provider", Provider: "openai-compatibility", DisplayName: "north", StaticID: "prov-north-1", BindingRev: "rev-north-1", Available: true},
			{TargetID: "prov-north-2", TargetKind: "provider", Provider: "openai-compatibility", DisplayName: "north", StaticID: "prov-north-2", BindingRev: "rev-north-2", Available: true},
			{TargetID: "k_claude_1", TargetKind: "key", Provider: "claude", DisplayName: "claude (k_claude_1)", StaticID: "k_claude_1", AuthIndex: "idx-claude-1", BindingRev: "rev-claude-1", Available: true},
			{TargetID: "key_legacy_synth", TargetKind: "key", Provider: "codex", DisplayName: "codex #1", StaticID: "", AuthIndex: "idx-codex-legacy", BindingRev: "rev-codex-legacy", Available: true},
			{TargetID: "p_primary", TargetKind: "provider", Provider: "openai", DisplayName: "Primary", StaticID: "p_primary", BindingRev: "b1", Available: true},
			{TargetID: "p_backup", TargetKind: "provider", Provider: "openrouter", DisplayName: "Backup", StaticID: "p_backup", BindingRev: "b2", Available: true},
		}
		return a
	}

	t.Run("same-name different-ID rejects name fallback and wrong static_id on preview and save", func(t *testing.T) {
		auth := makeAuth()
		svc := New(auth, Options{Clock: func() time.Time { return now }})

		nextGroups := append([]cpaext.ProviderGroupDTO(nil), auth.policy.ProviderGroups...)
		nextGroups[0].Members = []cpaext.GroupMemberDTO{
			{Kind: "provider", ID: "p_primary", Weight: 3},
			{Kind: "provider", ID: "prov-north-missing", Weight: 1},
		}

		// Attempting to bind a non-existent static_id by provider name "north" must be rejected on Preview and Save.
		badBindings := []cpaext.ProviderBindingUpsertDTO{
			{Kind: "provider", StaticID: "prov-north-missing", Name: "north", ExpectedBindingRev: "rev-north-1"},
		}
		_, err := svc.Preview(ctx, "tab-v03", RoutingPreviewRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          nextGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings:        badBindings,
		})
		if !errors.Is(err, ErrBindingRevMismatch) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("Preview name fallback = (%v, status=%d), want 409 ErrBindingRevMismatch", err, HTTPStatusOf(err))
		}

		_, err = svc.SaveGroupPolicy(ctx, "tab-v03", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          nextGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings:        badBindings,
		})
		if !errors.Is(err, ErrBindingRevMismatch) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("Save name fallback = (%v, status=%d), want 409 ErrBindingRevMismatch", err, HTTPStatusOf(err))
		}

		// Stale expected_binding_rev against unique prov-north-1 returns 409 with current_binding_rev.
		nextGroups[0].Members = []cpaext.GroupMemberDTO{
			{Kind: "provider", ID: "p_primary", Weight: 3},
			{Kind: "provider", ID: "prov-north-1", Weight: 1},
		}
		_, err = svc.SaveGroupPolicy(ctx, "tab-v03", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          nextGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings: []cpaext.ProviderBindingUpsertDTO{
				{Kind: "provider", StaticID: "prov-north-1", Name: "north", ExpectedBindingRev: "rev-north-2"},
			},
		})
		var se *ServiceError
		if !errors.Is(err, ErrBindingRevMismatch) || !errors.As(err, &se) || se.HTTPStatus != http.StatusConflict || se.CurrentBindingRev != "rev-north-1" {
			t.Fatalf("stale binding_rev = (%v, %#v), want 409 binding_rev_mismatch current_binding_rev=rev-north-1", err, se)
		}

		// Literal "default" expected_binding_rev is rejected.
		_, err = svc.SaveGroupPolicy(ctx, "tab-v03", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          nextGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings: []cpaext.ProviderBindingUpsertDTO{
				{Kind: "provider", StaticID: "prov-north-1", Name: "north", ExpectedBindingRev: "default"},
			},
		})
		if !errors.Is(err, ErrBindingRevMismatch) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("default binding_rev = (%v, status=%d), want 409 ErrBindingRevMismatch", err, HTTPStatusOf(err))
		}

		// Zero PUT calls should have been issued for all rejected cases.
		for _, r := range auth.recordedReq {
			if r.Method == http.MethodPut {
				t.Fatalf("expected 0 PUT calls on rejected bindings, saw PUT %s", r.Path)
			}
		}
	})

	t.Run("rejects ambiguous catalog targets, conflicting static_id/auth_index, and invalid binding kinds", func(t *testing.T) {
		auth := makeAuth()
		// Add a duplicate static_id target to simulate catalog ambiguity.
		auth.targets = append(auth.targets, cpaext.RoutingTargetDTO{
			TargetID: "prov-dup-2", TargetKind: "provider", Provider: "openai-compatibility", DisplayName: "dup", StaticID: "prov-north-1", BindingRev: "rev-dup", Available: true,
		})
		svc := New(auth, Options{Clock: func() time.Time { return now }})

		_, err := svc.Preview(ctx, "tab-ambig", RoutingPreviewRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings: []cpaext.ProviderBindingUpsertDTO{
				{Kind: "provider", StaticID: "prov-north-1", ExpectedBindingRev: "rev-north-1"},
			},
		})
		if !errors.Is(err, ErrAmbiguousTarget) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("ambiguous provider static_id Preview = (%v, status=%d), want 409 ErrAmbiguousTarget", err, HTTPStatusOf(err))
		}

		// Conflicting static_id and auth_index pointing to two different keys.
		_, err = svc.SaveGroupPolicy(ctx, "tab-ambig", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings: []cpaext.ProviderBindingUpsertDTO{
				{Kind: "key", StaticID: "k_claude_1", AuthIndex: "idx-codex-legacy", ExpectedBindingRev: "rev-claude-1"},
			},
		})
		if !errors.Is(err, ErrAmbiguousTarget) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("conflicting key static_id/auth_index = (%v, status=%d), want 409 ErrAmbiguousTarget", err, HTTPStatusOf(err))
		}

		// Invalid kind (oauth_pool is not a valid api-keys binding kind).
		_, err = svc.Preview(ctx, "tab-ambig", RoutingPreviewRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings: []cpaext.ProviderBindingUpsertDTO{
				{Kind: "oauth_pool", StaticID: "pool_qoder_cn", ExpectedBindingRev: "b3"},
			},
		})
		if !errors.Is(err, ErrValidationFailed) || HTTPStatusOf(err) != http.StatusUnprocessableEntity {
			t.Fatalf("invalid binding kind = (%v, status=%d), want 422 ErrValidationFailed", err, HTTPStatusOf(err))
		}
	})

	t.Run("accepts real provider and key kinds (including native key backfill via auth_index) and defends against post-preview binding/target swaps", func(t *testing.T) {
		auth := makeAuth()
		svc := New(auth, Options{Clock: func() time.Time { return now }})

		nextGroups := []cpaext.ProviderGroupDTO{
			{
				ID:             "coding-primary",
				Name:           "Coding Primary",
				Enabled:        true,
				Strategy:       strategyWeightedRoundRobin,
				FallbackGroups: []string{"coding-backup"},
				Members: []cpaext.GroupMemberDTO{
					{Kind: "provider", ID: "p_primary", Weight: 3},
					{Kind: "provider", ID: "prov-north-1", Weight: 2},
					{Kind: "key", ID: "k_claude_1", Weight: 1},
					{Kind: "key", ID: "k_codex_backfill", Weight: 1},
				},
			},
			auth.policy.ProviderGroups[1],
		}
		validBindings := []cpaext.ProviderBindingUpsertDTO{
			{Kind: "provider", StaticID: "prov-north-1", Name: "north", ExpectedBindingRev: "rev-north-1"},
			{Kind: "key", StaticID: "k_claude_1", AuthIndex: "idx-claude-1", ExpectedBindingRev: "rev-claude-1"},
			{Kind: "key", StaticID: "k_codex_backfill", AuthIndex: "idx-codex-legacy", ExpectedBindingRev: "rev-codex-legacy"},
		}

		// 1. Preview returns normalized member_diff, resolved_bindings, and connection preconditions.
		prev, err := svc.Preview(ctx, "tab-swap", RoutingPreviewRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          nextGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings:        validBindings,
		})
		if err != nil {
			t.Fatalf("valid Preview failed: %v", err)
		}
		if !prev.Valid || prev.PreviewID == "" || prev.ServerID != "srv-alpha" || prev.BootID != "boot-001" ||
			prev.ConnectionEpoch == nil || *prev.ConnectionEpoch != 1 || prev.ConnectionEpochStr != "1" ||
			prev.AppliedRev == nil || *prev.AppliedRev != 1 || prev.ETag != `"rev-1"` {
			t.Fatalf("unexpected Preview metadata: %+v", prev)
		}
		if len(prev.ResolvedBindings) != 3 {
			t.Fatalf("expected 3 resolved_bindings, got %+v", prev.ResolvedBindings)
		}
		if len(prev.MemberDiff) != 1 || prev.MemberDiff[0].GroupID != "coding-primary" || len(prev.MemberDiff[0].Added) != 3 {
			t.Fatalf("expected normalized member_diff with 3 added members in coding-primary, got %+v", prev.MemberDiff)
		}

		// 2. Post-preview swap attack A: drop or swap provider_bindings while reusing preview_id -> 409 preview_digest_mismatch.
		swappedBindings := []cpaext.ProviderBindingUpsertDTO{
			{Kind: "provider", StaticID: "prov-north-2", Name: "north", ExpectedBindingRev: "rev-north-2"},
			{Kind: "key", StaticID: "k_claude_1", AuthIndex: "idx-claude-1", ExpectedBindingRev: "rev-claude-1"},
			{Kind: "key", StaticID: "k_codex_backfill", AuthIndex: "idx-codex-legacy", ExpectedBindingRev: "rev-codex-legacy"},
		}
		_, err = svc.SaveGroupPolicy(ctx, "tab-swap", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			PreviewID:               prev.PreviewID,
			ProviderGroups:          nextGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings:        swappedBindings,
		})
		if !errors.Is(err, ErrPreviewDigestMismatch) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("post-preview binding swap = (%v, status=%d), want 409 ErrPreviewDigestMismatch", err, HTTPStatusOf(err))
		}

		// 3. Post-preview swap attack B: underlying target credential rotates (binding_rev drifts) before Save.
		auth.mu.Lock()
		auth.targets[0].BindingRev = "rev-north-1-rotated"
		auth.mu.Unlock()

		// Even if attacker updates expected_binding_rev to the rotated rev while reusing old preview_id,
		// canonical preview digest catches the target binding_rev drift!
		rotatedBindings := append([]cpaext.ProviderBindingUpsertDTO(nil), validBindings...)
		rotatedBindings[0].ExpectedBindingRev = "rev-north-1-rotated"
		_, err = svc.SaveGroupPolicy(ctx, "tab-swap", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			PreviewID:               prev.PreviewID,
			ProviderGroups:          nextGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings:        rotatedBindings,
		})
		if !errors.Is(err, ErrPreviewDigestMismatch) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("post-preview target rev rotation with old preview_id = (%v, status=%d), want 409 ErrPreviewDigestMismatch", err, HTTPStatusOf(err))
		}

		// 4. Restore original binding_rev and verify clean Save sends X-CPA-Guard: 1 and expected_binding_rev to CPA!
		auth.mu.Lock()
		auth.targets[0].BindingRev = "rev-north-1"
		auth.mu.Unlock()

		saved, err := svc.SaveGroupPolicy(ctx, "tab-swap", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			PreviewID:               prev.PreviewID,
			ProviderGroups:          nextGroups,
			GroupRouting:            auth.policy.GroupRouting,
			ProviderBindings:        validBindings,
		})
		if err != nil {
			t.Fatalf("SaveGroupPolicy with verified preview & bindings failed: %v", err)
		}
		if saved.AppliedRev != 2 || saved.ConnectionEpoch == nil || *saved.ConnectionEpoch != 1 || saved.ConnectionEpochStr != "1" {
			t.Fatalf("unexpected saved response: %+v", saved)
		}

		// Confirm the outbound CPA PUT carried X-CPA-Guard: 1 and expected_binding_rev for all 3 bindings.
		var putReq *cpaext.ManagementRequest
		for i := range auth.recordedReq {
			if auth.recordedReq[i].Method == http.MethodPut {
				putReq = &auth.recordedReq[i]
			}
		}
		if putReq == nil {
			t.Fatal("expected 1 PUT request to CPA")
		}
		if putReq.Headers.Get(cpaext.HeaderGuard) != cpaext.HeaderGuardStrict {
			t.Fatalf("outbound PUT X-CPA-Guard = %q, want %q", putReq.Headers.Get(cpaext.HeaderGuard), cpaext.HeaderGuardStrict)
		}
		var wirePut cpaext.GroupPolicyPutRequestDTO
		if err := json.Unmarshal(putReq.Body, &wirePut); err != nil {
			t.Fatalf("unmarshal outbound CPA PUT body: %v", err)
		}
		if len(wirePut.ProviderBindings) != 3 || wirePut.ProviderBindings[0].ExpectedBindingRev != "rev-north-1" ||
			wirePut.ProviderBindings[1].Kind != "key" || wirePut.ProviderBindings[2].Kind != "key" {
			t.Fatalf("unexpected outbound provider_bindings: %+v", wirePut.ProviderBindings)
		}
	})

	t.Run("stale expected_applied_rev and weak/malformed If-Match rejected on both preview and save", func(t *testing.T) {
		auth := makeAuth()
		svc := New(auth, Options{Clock: func() time.Time { return now }})

		// Stale expected_applied_rev on Preview -> 412 with current_applied_rev.
		_, err := svc.Preview(ctx, "tab-rev", RoutingPreviewRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(99),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(1),
			ProviderGroups:          auth.policy.ProviderGroups,
			GroupRouting:            auth.policy.GroupRouting,
		})
		var se *ServiceError
		if !errors.Is(err, ErrPreconditionFailed) || !errors.As(err, &se) || se.HTTPStatus != http.StatusPreconditionFailed || se.CurrentAppliedRev == nil || *se.CurrentAppliedRev != 1 {
			t.Fatalf("stale applied_rev Preview = (%v, %#v), want 412 current_applied_rev=1", err, se)
		}

		// Weak/malformed/multi ETag on Preview and Save -> 412 weak_etag_rejected.
		for _, badETag := range []string{`W/"rev-1"`, `w/"rev-1"`, `*`, `rev-1`, `"rev-1", "rev-2"`} {
			_, err := svc.PreviewWithIfMatch(ctx, "tab-rev", badETag, RoutingPreviewRequest{
				ExpectedAppliedRev:      SafeUint64Ptr(1),
				ExpectedServerID:        "srv-alpha",
				ExpectedBootID:          "boot-001",
				ExpectedConnectionEpoch: SafeUint64Ptr(1),
				ProviderGroups:          auth.policy.ProviderGroups,
				GroupRouting:            auth.policy.GroupRouting,
			})
			if !errors.Is(err, ErrPreconditionFailed) || HTTPStatusOf(err) != http.StatusPreconditionFailed {
				t.Fatalf("Preview weak/bad ETag %q = (%v, status=%d), want 412", badETag, err, HTTPStatusOf(err))
			}
			_, err = svc.SaveGroupPolicy(ctx, "tab-rev", badETag, GroupPolicySaveRequest{
				ExpectedAppliedRev:      SafeUint64Ptr(1),
				ExpectedServerID:        "srv-alpha",
				ExpectedBootID:          "boot-001",
				ExpectedConnectionEpoch: SafeUint64Ptr(1),
				ProviderGroups:          auth.policy.ProviderGroups,
				GroupRouting:            auth.policy.GroupRouting,
			})
			if !errors.Is(err, ErrPreconditionFailed) || HTTPStatusOf(err) != http.StatusPreconditionFailed {
				t.Fatalf("Save weak/bad ETag %q = (%v, status=%d), want 412", badETag, err, HTTPStatusOf(err))
			}
		}
	})
}

func TestStage5_V05_MissingPreconditionsStaleEpochABAAuditAndSafeIntBoundary(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)

	dbPath := filepath.Join(t.TempDir(), "stage5_v05.sqlite")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if err := sqlite.MigrateExtCPAWave1(rawDB); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}

	auth := newHealthyAuthority()
	svc := New(auth, Options{
		DB:              rawDB,
		Clock:           func() time.Time { return now },
		TrialHoldActive: func() bool { return false },
	})

	// 1. Legacy Web client missing preconditions -> 428 client_precondition_required with refresh_required=true and audit record.
	_, err = svc.SaveGroupPolicy(ctx, "legacy-tab", `"rev-1"`, GroupPolicySaveRequest{
		ETag:           `"rev-1"`,
		ProviderGroups: auth.policy.ProviderGroups,
		GroupRouting:   auth.policy.GroupRouting,
		ProviderBindings: []cpaext.ProviderBindingUpsertDTO{
			{Kind: "provider", StaticID: "p_primary"},
		},
	})
	var se *ServiceError
	if !errors.Is(err, ErrClientPreconditionRequired) || !errors.As(err, &se) ||
		se.HTTPStatus != http.StatusPreconditionRequired ||
		se.Code != "client_precondition_required" ||
		!se.RefreshRequired ||
		len(se.MissingPreconditions) != 5 {
		t.Fatalf("legacy missing preconditions Save = (%v, %#v), want 428 client_precondition_required refresh_required=true with 5 missing fields", err, se)
	}

	// Legacy Preview missing preconditions also rejected with 428 client_precondition_required.
	_, err = svc.Preview(ctx, "legacy-tab", RoutingPreviewRequest{
		ProviderGroups: auth.policy.ProviderGroups,
		GroupRouting:   auth.policy.GroupRouting,
	})
	se = nil
	if !errors.Is(err, ErrClientPreconditionRequired) || !errors.As(err, &se) || se.HTTPStatus != http.StatusPreconditionRequired || !se.RefreshRequired {
		t.Fatalf("legacy missing preconditions Preview = (%v, %#v), want 428 client_precondition_required", err, se)
	}

	// 2. Connection switch A (epoch 1) -> B (epoch 2) -> A (epoch 3):
	// Submitting with stale expected_connection_epoch=1 even though server_id returned to A is rejected with 409 generation_mismatch.
	auth.mu.Lock()
	auth.snap.ConnectionEpoch = 2
	auth.snap.ServerID = "srv-beta"
	auth.snap.Capabilities.ServerID = "srv-beta"
	auth.mu.Unlock()
	if _, err := svc.GetTargets(ctx); err != nil {
		t.Fatalf("GetTargets on B: %v", err)
	}

	auth.mu.Lock()
	auth.snap.ConnectionEpoch = 3
	auth.snap.ServerID = "srv-alpha"
	auth.snap.Capabilities.ServerID = "srv-alpha"
	auth.mu.Unlock()

	_, err = svc.SaveGroupPolicy(ctx, "stale-tab", `"rev-1"`, GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(1),
		ProviderGroups:          auth.policy.ProviderGroups,
		GroupRouting:            auth.policy.GroupRouting,
	})
	se = nil
	if !errors.Is(err, ErrGenerationMismatch) || !errors.As(err, &se) ||
		se.HTTPStatus != http.StatusConflict ||
		se.Reason != "connection_epoch_mismatch" {
		t.Fatalf("stale A->B->A epoch Save = (%v, %#v), want 409 generation_mismatch reason=connection_epoch_mismatch", err, se)
	}

	// 3. Epoch 3 with current preconditions succeeds and writes clear applied audit entry.
	saved, err := svc.SaveGroupPolicy(ctx, "fresh-tab", `"rev-1"`, GroupPolicySaveRequest{
		ETag:                    `"rev-1"`,
		ExpectedAppliedRev:      SafeUint64Ptr(1),
		ExpectedServerID:        "srv-alpha",
		ExpectedBootID:          "boot-001",
		ExpectedConnectionEpoch: SafeUint64Ptr(3),
		ProviderGroups:          auth.policy.ProviderGroups,
		GroupRouting:            auth.policy.GroupRouting,
	})
	if err != nil || saved.AppliedRev != 2 {
		t.Fatalf("current epoch Save = (%+v, %v)", saved, err)
	}

	// Verify SQLite audit clarity: 2 rejected + 1 applied, with structured details and zero secrets.
	rows, err := rawDB.Query(`SELECT action, actor_session, detail_json FROM ext_cpa_audit_events WHERE category = 'routing' ORDER BY rowid ASC`)
	if err != nil {
		t.Fatalf("query audit events: %v", err)
	}
	defer rows.Close()
	type auditRow struct {
		action string
		sess   string
		detail string
	}
	var audits []auditRow
	for rows.Next() {
		var r auditRow
		if err := rows.Scan(&r.action, &r.sess, &r.detail); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		audits = append(audits, r)
	}
	if len(audits) != 3 {
		t.Fatalf("expected 3 audit rows (2 rejected + 1 applied), got %d: %+v", len(audits), audits)
	}
	if audits[0].action != "group_policy_put_rejected" || !strings.Contains(audits[0].detail, "client_precondition_required") {
		t.Fatalf("audit[0] = %+v, want rejected client_precondition_required", audits[0])
	}
	if audits[1].action != "group_policy_put_rejected" || !strings.Contains(audits[1].detail, "connection_epoch_mismatch") {
		t.Fatalf("audit[1] = %+v, want rejected connection_epoch_mismatch", audits[1])
	}
	if audits[2].action != "group_policy_put" || !strings.Contains(audits[2].detail, `"outcome":"applied"`) || !strings.Contains(audits[2].detail, `"connection_epoch":"3"`) {
		t.Fatalf("audit[2] = %+v, want applied connection_epoch=3", audits[2])
	}

	// 4. Epoch 0 vs 1 distinction and JS Number.MAX_SAFE_INTEGER boundary.
	t.Run("distinguishes epoch 0 from unset and handles JS MAX_SAFE_INTEGER losslessly", func(t *testing.T) {
		authZero := newHealthyAuthority()
		authZero.snap.ConnectionEpoch = 0
		svcZero := New(authZero, Options{Clock: func() time.Time { return now }})

		polZero, err := svcZero.GetGroupPolicy(ctx)
		if err != nil {
			t.Fatalf("GetGroupPolicy epoch=0: %v", err)
		}
		if polZero.ConnectionEpoch == nil || *polZero.ConnectionEpoch != 0 || polZero.ConnectionEpochStr != "0" {
			t.Fatalf("epoch=0 must be explicitly exposed, got %+v", polZero)
		}
		// Advance to 1 -> passing 0 must be rejected (0->1 drift).
		authZero.mu.Lock()
		authZero.snap.ConnectionEpoch = 1
		authZero.mu.Unlock()
		_, err = svcZero.SaveGroupPolicy(ctx, "tab-01", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(0),
			ProviderGroups:          authZero.policy.ProviderGroups,
			GroupRouting:            authZero.policy.GroupRouting,
		})
		if !errors.Is(err, ErrGenerationMismatch) {
			t.Fatalf("0->1 epoch drift must fail with ErrGenerationMismatch, got %v", err)
		}

		// SafeUint64 rejects raw JSON integers > Number.MAX_SAFE_INTEGER and accepts decimal strings.
		var badReq GroupPolicySaveRequest
		if err := json.Unmarshal([]byte(`{"expected_connection_epoch":9007199254740992}`), &badReq); !errors.Is(err, ErrUnsafeIntegerPrecondition) {
			t.Fatalf("raw JSON > MAX_SAFE_INTEGER err = %v, want ErrUnsafeIntegerPrecondition", err)
		}
		var okReq GroupPolicySaveRequest
		if err := json.Unmarshal([]byte(`{"expected_connection_epoch":"9007199254740992","expected_applied_rev":"1"}`), &okReq); err != nil {
			t.Fatalf("lossless decimal string unmarshal failed: %v", err)
		}
		if okReq.ExpectedConnectionEpoch == nil || okReq.ExpectedConnectionEpoch.Uint64() != cpaext.MaxJSSafeInteger+1 {
			t.Fatalf("unexpected decoded epoch: %v", okReq.ExpectedConnectionEpoch)
		}

		// When live ConnectionEpoch > MAX_SAFE_INTEGER, responses omit numeric connection_epoch and expose connection_epoch_str.
		authBig := newHealthyAuthority()
		authBig.snap.ConnectionEpoch = cpaext.MaxJSSafeInteger + 1
		svcBig := New(authBig, Options{Clock: func() time.Time { return now }})
		polBig, err := svcBig.GetGroupPolicy(ctx)
		if err != nil {
			t.Fatalf("GetGroupPolicy big epoch: %v", err)
		}
		if polBig.ConnectionEpoch != nil || polBig.ConnectionEpochStr != "9007199254740992" {
			t.Fatalf("big epoch response must omit numeric connection_epoch and emit connection_epoch_str, got %+v", polBig)
		}
		savedBig, err := svcBig.SaveGroupPolicy(ctx, "tab-big", `"rev-1"`, GroupPolicySaveRequest{
			ETag:                    `"rev-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-alpha",
			ExpectedBootID:          "boot-001",
			ExpectedConnectionEpoch: SafeUint64Ptr(cpaext.MaxJSSafeInteger + 1),
			ProviderGroups:          authBig.policy.ProviderGroups,
			GroupRouting:            authBig.policy.GroupRouting,
		})
		if err != nil || savedBig.ConnectionEpoch != nil || savedBig.ConnectionEpochStr != "9007199254740992" {
			t.Fatalf("big epoch save = (%+v, %v)", savedBig, err)
		}
	})
}

func TestStage5_V32_CompatibilityMatrixAndExternalGateLockGuard(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

	t.Run("new Manager vs old custom CPA (missing group_binding_guard_v1) allows reads and blocks writes without downgrade", func(t *testing.T) {
		var putCalls atomic.Int32
		oldCPASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-CPA-SERVER-ID", "srv-old-custom")
			w.Header().Set("X-CPA-Boot-ID", "boot-old-custom")
			switch {
			case r.URL.Path == cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID:          "srv-old-custom",
					IdentityPersisted: true,
					BootID:            "boot-old-custom",
					ContractVersion:   "v1",
					AppliedRev:        3,
					// Has group_routing_v1, lacks group_binding_guard_v1!
					Capabilities: []string{cpaext.CapGroupRoutingV1, cpaext.CapKeyHeadersV1},
				})
			case r.URL.Path == cpaPathRoutingTargets:
				_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
					ServerID: "srv-old-custom", BootID: "boot-old-custom", AppliedRev: 3,
					Targets: []cpaext.RoutingTargetDTO{{TargetID: "p1", TargetKind: "provider", Provider: "openai", StaticID: "p1", BindingRev: "b1", Available: true}},
				})
			case r.URL.Path == cpaPathRoutingGroupPolicy && r.Method == http.MethodGet:
				w.Header().Set("ETag", `"old-etag-3"`)
				_ = json.NewEncoder(w).Encode(cpaext.GroupPolicyDTO{
					ServerID: "srv-old-custom", BootID: "boot-old-custom", AppliedRev: 3, ETag: `"old-etag-3"`,
					ProviderGroups: []cpaext.ProviderGroupDTO{{ID: "g1", Enabled: true, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1"}}}},
					GroupRouting:   cpaext.GroupRoutingDTO{Enabled: true, DefaultGroup: "g1"},
				})
			case r.URL.Path == cpaPathRoutingGroupPolicy && r.Method == http.MethodPut:
				putCalls.Add(1)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer oldCPASrv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-old", "conn-old", oldCPASrv.URL, "secret", 2, oldCPASrv.Client()).
			WithWritePolicy(cpaext.GuardedWritePolicy(cpaext.ActionGroupWrite))
		svc := New(auth, Options{Clock: func() time.Time { return now }})

		// Reads succeed cleanly.
		targets, err := svc.GetTargets(ctx)
		if err != nil || targets.Status != StatusOK || len(targets.Targets) != 1 {
			t.Fatalf("old custom CPA GetTargets = (%+v, %v)", targets, err)
		}
		pol, err := svc.GetGroupPolicy(ctx)
		if err != nil || pol.Status != StatusOK || pol.AppliedRev != 3 {
			t.Fatalf("old custom CPA GetGroupPolicy = (%+v, %v)", pol, err)
		}

		// Preview reports unsupported without issuing preview_id.
		prev, err := svc.Preview(ctx, "tab-old", RoutingPreviewRequest{
			ETag:                    `"old-etag-3"`,
			ExpectedAppliedRev:      SafeUint64Ptr(3),
			ExpectedServerID:        "srv-old-custom",
			ExpectedBootID:          "boot-old-custom",
			ExpectedConnectionEpoch: SafeUint64Ptr(2),
			ProviderGroups:          pol.ProviderGroups,
			GroupRouting:            pol.GroupRouting,
		})
		if err != nil || prev.Status != StatusUnsupported || prev.Valid || prev.PreviewID != "" {
			t.Fatalf("old custom CPA Preview = (%+v, %v), want status=unsupported valid=false no preview_id", prev, err)
		}

		// Save is rejected with 501 ErrUnsupported and issues 0 CPA PUTs (no unguarded downgrade!).
		_, err = svc.SaveGroupPolicy(ctx, "tab-old", `"old-etag-3"`, GroupPolicySaveRequest{
			ETag:                    `"old-etag-3"`,
			ExpectedAppliedRev:      SafeUint64Ptr(3),
			ExpectedServerID:        "srv-old-custom",
			ExpectedBootID:          "boot-old-custom",
			ExpectedConnectionEpoch: SafeUint64Ptr(2),
			ProviderGroups:          pol.ProviderGroups,
			GroupRouting:            pol.GroupRouting,
		})
		if !errors.Is(err, ErrUnsupported) || HTTPStatusOf(err) != http.StatusNotImplemented {
			t.Fatalf("old custom CPA Save = (%v, status=%d), want 501 ErrUnsupported", err, HTTPStatusOf(err))
		}
		if putCalls.Load() != 0 {
			t.Fatalf("old custom CPA must receive 0 PUT calls, got %d", putCalls.Load())
		}
	})

	t.Run("external connection epoch switch inside ExternalSavedCredentialGate blocks PUT with zero outbound writes", func(t *testing.T) {
		var (
			mu        sync.Mutex
			liveEpoch uint64 = 5
			putCalls  atomic.Int32
		)
		cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-CPA-SERVER-ID", "srv-ext")
			w.Header().Set("X-CPA-Boot-ID", "boot-ext")
			switch {
			case r.URL.Path == cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID:          "srv-ext",
					IdentityPersisted: true,
					BootID:            "boot-ext",
					ContractVersion:   "v1",
					AppliedRev:        1,
					Capabilities:      []string{cpaext.CapGroupRoutingV1, cpaext.CapGroupBindingGuardV1},
				})
			case r.URL.Path == cpaPathRoutingTargets:
				_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
					ServerID: "srv-ext", BootID: "boot-ext", AppliedRev: 1,
					Targets: []cpaext.RoutingTargetDTO{{TargetID: "p1", TargetKind: "provider", Provider: "openai", StaticID: "p1", BindingRev: "b1", Available: true}},
				})
			case r.URL.Path == cpaPathRoutingGroupPolicy && r.Method == http.MethodGet:
				// Simulate connection epoch advance right before the PUT gate runs.
				mu.Lock()
				liveEpoch = 6
				mu.Unlock()
				w.Header().Set("ETag", `"ext-1"`)
				_ = json.NewEncoder(w).Encode(cpaext.GroupPolicyDTO{
					ServerID: "srv-ext", BootID: "boot-ext", AppliedRev: 1, ETag: `"ext-1"`,
					ProviderGroups: []cpaext.ProviderGroupDTO{{ID: "g1", Enabled: true, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1"}}}},
					GroupRouting:   cpaext.GroupRoutingDTO{Enabled: true, DefaultGroup: "g1"},
				})
			case r.URL.Path == cpaPathRoutingGroupPolicy && r.Method == http.MethodPut:
				putCalls.Add(1)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer cpaSrv.Close()

		gate := func(callCtx context.Context, fn func(context.Context, cpa.ExternalSavedCredentialTarget) error) error {
			return fn(callCtx, cpa.ExternalSavedCredentialTarget{
				BaseURL:       cpaSrv.URL,
				ManagementKey: "ext-secret",
			})
		}
		epochFn := func(context.Context) (uint64, error) {
			mu.Lock()
			defer mu.Unlock()
			return liveEpoch, nil
		}
		auth := cpaext.NewStaticExternalAuthority("inst-ext", "conn-ext", gate, epochFn, cpaSrv.Client()).
			WithWritePolicy(cpaext.GuardedWritePolicy(cpaext.ActionGroupWrite))
		svc := New(auth, Options{Clock: func() time.Time { return now }})

		_, err := svc.SaveGroupPolicy(ctx, "tab-ext", `"ext-1"`, GroupPolicySaveRequest{
			ETag:                    `"ext-1"`,
			ExpectedAppliedRev:      SafeUint64Ptr(1),
			ExpectedServerID:        "srv-ext",
			ExpectedBootID:          "boot-ext",
			ExpectedConnectionEpoch: SafeUint64Ptr(5),
			ProviderGroups:          []cpaext.ProviderGroupDTO{{ID: "g1", Enabled: true, Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1"}}}},
			GroupRouting:            cpaext.GroupRoutingDTO{Enabled: true, DefaultGroup: "g1"},
		})
		if !errors.Is(err, ErrGenerationMismatch) || HTTPStatusOf(err) != http.StatusConflict {
			t.Fatalf("mid-flight external epoch change Save = (%v, status=%d), want 409 ErrGenerationMismatch", err, HTTPStatusOf(err))
		}
		if putCalls.Load() != 0 {
			t.Fatalf("external epoch switch leaked %d PUTs, want 0", putCalls.Load())
		}
	})
}
