package providerquota

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	_ "modernc.org/sqlite"
)

func openMigratedDB(t *testing.T) (*sql.DB, *extquota.Repository) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.MigrateExtCPAWave1(db); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}
	return db, extquota.New(db)
}

// TestF01_AlternatingWindowsDoNotShareConsecutiveCount migrates evidence/windows_test.go
// and verifies that alternating exhaustion across independent windows never leaks
// consecutive_exhausted between windows, and that cooldown sets RequireAlternative=true (F13).
func TestF01_AlternatingWindowsDoNotShareConsecutiveCount(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

	var (
		mu       sync.Mutex
		round    atomic.Int32
		putCalls []cpaext.RuntimeOverridePutRequestDTO
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-1")
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-1",
				IdentityPersisted: true,
				BootID:            "boot-1",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
			})
		case cpaWriterClaimPath:
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID:    "srv-1",
				BootID:      "boot-1",
				WriterID:    "cpamp-test",
				WriterEpoch: 7,
				TTLSeconds:  300,
				ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
			})
		case cpaQuotaReadPath:
			a, b := "0", "10"
			if round.Load() > 1 {
				a, b = b, a
			}
			_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
				JobID:            "job-" + strconv.Itoa(int(round.Load())),
				Status:           "ok",
				ServerID:         "srv-1",
				BootID:           "boot-1",
				Source:           SourceOpenCode,
				TargetKind:       "provider",
				TargetID:         "p-ds",
				BindingRev:       "rev-1",
				InnerHTTPStatus:  200,
				ObservedAtUnixMS: clk.Now().UnixMilli(),
				Complete:         true,
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "short", Kind: KindWindow, Remaining: &a, Status: MetricStatusNormal},
					{Key: "week", Kind: KindWindow, Remaining: &b, Status: MetricStatusNormal},
				},
			})
		default:
			if r.Method == http.MethodPut {
				var req cpaext.RuntimeOverridePutRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				putCalls = append(putCalls, req)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
					Active:          true,
					TTLSeconds:      req.TTLSeconds,
					ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
				})
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "test-key", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})
	ctx := context.Background()

	_, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind:      "provider",
		TargetID:        "p-ds",
		Source:          SourceOpenCode,
		Enabled:         true,
		PollIntervalSec: 60,
		AutoAction:      AutoActionCooldown,
		Threshold:       &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 2},
	}, "tab-1")
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	// Round 1: short=0, week=10 -> expected cumulative PUTs = 0.
	// Round 2: short=10, week=0 -> expected cumulative PUTs = 0.
	// Round 3: short=10, week=0 -> expected cumulative PUTs = 1 (constraint="week" only).
	wantCumulative := []int{0, 0, 1}
	for i := 1; i <= 3; i++ {
		round.Store(int32(i))
		clk.Advance(time.Minute)
		got, err := svc.RefreshTarget(ctx, RefreshRequest{
			TargetKind:     "provider",
			TargetID:       "p-ds",
			BindingRev:     "rev-1",
			Source:         SourceOpenCode,
			BypassThrottle: true,
		})
		if err != nil || got.Status != SnapshotStatusOK || len(got.Metrics) != 2 {
			t.Fatalf("round %d failed: snap=%+v err=%v", i, got, err)
		}
		mu.Lock()
		n := len(putCalls)
		mu.Unlock()
		if n != wantCumulative[i-1] {
			t.Fatalf("round %d cumulative PUTs = %d, want %d", i, n, wantCumulative[i-1])
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(putCalls) != 1 || putCalls[0].ConstraintID != "week" || !putCalls[0].RequireAlternative {
		t.Fatalf("expected single PUT for constraint=week with RequireAlternative=true, got %+v", putCalls)
	}
}

// TestF01_SameWindowDifferentModelScopesAndTargetedRevoke verifies that the same
// constraint_id across distinct model scopes tracks independent counts and that
// recovering one model_scope revokes ONLY that model_scope's slot.
func TestF01_SameWindowDifferentModelScopesAndTargetedRevoke(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

	var (
		mu        sync.Mutex
		gpt4Rem   = "0"
		claudeRem = "10"
		putCalls  []cpaext.RuntimeOverridePutRequestDTO
		delSlots  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-1")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ContractVersion: "v1",
				Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
			})
		case r.URL.Path == cpaWriterClaimPath:
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 7,
				TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
			})
		case r.URL.Path == cpaQuotaReadPath:
			mu.Lock()
			g, c := gpt4Rem, claudeRem
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
				JobID: "j", Status: "ok", ServerID: "srv-1", BootID: "boot-1",
				Source: SourceOpenCode, TargetKind: "provider", TargetID: "p-multi", BindingRev: "rev-1",
				InnerHTTPStatus: 200, ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "window.5h", Kind: KindWindow, ModelScope: "gpt-4", Remaining: &g, Status: MetricStatusNormal},
					{Key: "window.5h", Kind: KindWindow, ModelScope: "claude-3", Remaining: &c, Status: MetricStatusNormal},
				},
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"):
			slotID := strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/")
			if r.Method == http.MethodPut {
				var req cpaext.RuntimeOverridePutRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				putCalls = append(putCalls, req)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
					SlotID: slotID, Active: true, TTLSeconds: req.TTLSeconds, ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
				})
				return
			}
			if r.Method == http.MethodDelete {
				mu.Lock()
				delSlots = append(delSlots, slotID)
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})
	ctx := context.Background()

	_, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind: "provider", TargetID: "p-multi", Source: SourceOpenCode,
		Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
		Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 2},
	}, "tab-1")
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	refresh := func(g, c string) {
		t.Helper()
		mu.Lock()
		gpt4Rem, claudeRem = g, c
		mu.Unlock()
		clk.Advance(time.Minute)
		if _, err := svc.RefreshTarget(ctx, RefreshRequest{
			TargetKind: "provider", TargetID: "p-multi", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true,
		}); err != nil {
			t.Fatalf("RefreshTarget: %v", err)
		}
	}

	// Exhaust gpt-4 twice -> PUT only for gpt-4.
	refresh("0", "10")
	refresh("0", "10")
	// Exhaust claude-3 twice while gpt-4 stays exhausted -> PUT for claude-3 (and gpt-4).
	refresh("0", "0")
	refresh("0", "0")

	gpt4SlotID := ComputeSlotID("srv-1", "provider", "p-multi", "rev-1", "gpt-4", SourceOpenCode, "remaining_exhausted", "window.5h")
	claudeSlotID := ComputeSlotID("srv-1", "provider", "p-multi", "rev-1", "claude-3", SourceOpenCode, "remaining_exhausted", "window.5h")

	// Recover ONLY gpt-4 while claude-3 stays exhausted -> DELETE ONLY gpt-4 slot.
	refresh("10", "0")

	mu.Lock()
	gotDels := append([]string(nil), delSlots...)
	mu.Unlock()
	if len(gotDels) != 1 || gotDels[0] != gpt4SlotID {
		t.Fatalf("expected DELETE only for gpt-4 slot %s, got %v", gpt4SlotID, gotDels)
	}
	gpt4Slot, err := repo.GetLeaseSlot(ctx, "srv-1", gpt4SlotID)
	if err != nil || gpt4Slot.DesiredState != extquota.LeaseStateRevoked {
		t.Fatalf("gpt-4 slot should be revoked, got (%+v, %v)", gpt4Slot, err)
	}
	claudeSlot, err := repo.GetLeaseSlot(ctx, "srv-1", claudeSlotID)
	if err != nil || claudeSlot.DesiredState != extquota.LeaseStateActive {
		t.Fatalf("claude-3 slot must remain active, got (%+v, %v)", claudeSlot, err)
	}
}

// TestF01_ResetConditionsAndRestartPersistence covers legacy migration isolation,
// reset_at jump, policy_rev bump, duplicate observed_at sampling, missing-window
// interruption, and persistence across a service/repository restart.
func TestF01_ResetConditionsAndRestartPersistence(t *testing.T) {
	ctx := context.Background()

	type mockState struct {
		mu              sync.Mutex
		metrics         []cpaext.QuotaMetricDTO
		overrideObsMS   int64
		puts            []cpaext.RuntimeOverridePutRequestDTO
		forceIncomplete bool
	}

	setup := func(t *testing.T) (*sql.DB, *extquota.Repository, *fakeClock, *mockState, *httptest.Server, *Service) {
		t.Helper()
		db, repo := openMigratedDB(t)
		clk := newFakeClock()
		st := &mockState{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			switch {
			case r.URL.Path == cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
				})
			case r.URL.Path == cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 7,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			case r.URL.Path == cpaQuotaReadPath:
				st.mu.Lock()
				ms := append([]cpaext.QuotaMetricDTO(nil), st.metrics...)
				obs := st.overrideObsMS
				inc := st.forceIncomplete
				st.mu.Unlock()
				if obs == 0 {
					obs = clk.Now().UnixMilli()
				}
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					JobID: "j", Status: "ok", ServerID: "srv-1", BootID: "boot-1",
					Source: SourceOpenCode, TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1",
					InnerHTTPStatus: 200, ObservedAtUnixMS: obs, Complete: !inc, Metrics: ms,
				})
			case r.Method == http.MethodPut:
				var req cpaext.RuntimeOverridePutRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				st.mu.Lock()
				st.puts = append(st.puts, req)
				st.mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
					Active: true, TTLSeconds: req.TTLSeconds, ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})
		_, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-f01", Source: SourceOpenCode,
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
			Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 2},
		}, "tab-1")
		if err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		return db, repo, clk, st, srv, svc
	}

	zero := "0"

	t.Run("legacy_summary_consecutive_never_copied_on_migration", func(t *testing.T) {
		_, repo, clk, st, _, svc := setup(t)
		// Pre-seed legacy summary snapshot with consecutive_exhausted=2 before window-state table exists.
		if err := repo.UpsertQuotaSnapshot(ctx, extquota.QuotaSnapshotRecord{
			ServerID: "srv-1", TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode,
			LastSuccessJSON: `{}`, LastSuccessAtMS: clk.Now().UnixMilli(), LastAttemptStatus: "ok", LastAttemptAtMS: clk.Now().UnixMilli(),
			ConsecutiveExhausted: 2, ObservationSeq: 5, UpdatedAtMS: clk.Now().UnixMilli(),
		}, false); err != nil {
			t.Fatalf("seed legacy snapshot: %v", err)
		}
		st.mu.Lock()
		st.metrics = []cpaext.QuotaMetricDTO{{Key: "short", Kind: KindWindow, Remaining: &zero, Status: MetricStatusExhausted}}
		st.mu.Unlock()

		clk.Advance(time.Minute)
		if _, err := svc.RefreshTarget(ctx, RefreshRequest{
			TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true,
		}); err != nil {
			t.Fatalf("RefreshTarget: %v", err)
		}
		st.mu.Lock()
		nPuts := len(st.puts)
		st.mu.Unlock()
		if nPuts != 0 {
			t.Fatalf("first sample after migration must NOT inherit legacy summary count; got %d PUTs", nPuts)
		}
		heads, err := repo.ListEvidenceHeads(ctx, "srv-1", "boot-1", "")
		if err != nil || len(heads) != 1 || heads[0].Streak != 1 {
			t.Fatalf("expected evidence head streak=1, got (%+v, %v)", heads, err)
		}
	})

	t.Run("reset_at_jump_resets_only_matching_window", func(t *testing.T) {
		_, _, clk, st, _, svc := setup(t)
		rShort1 := clk.Now().Add(2 * time.Hour).UnixMilli()
		rWeek1 := clk.Now().Add(24 * time.Hour).UnixMilli()
		st.mu.Lock()
		st.metrics = []cpaext.QuotaMetricDTO{
			{Key: "short", Kind: KindWindow, Remaining: &zero, ResetAtMS: &rShort1, Status: MetricStatusExhausted},
			{Key: "week", Kind: KindWindow, Remaining: &zero, ResetAtMS: &rWeek1, Status: MetricStatusExhausted},
		}
		st.mu.Unlock()

		clk.Advance(time.Minute)
		_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})

		// Jump ONLY short's reset_at to a new cycle; keep week's reset_at unchanged.
		rShort2 := rShort1 + 5*3600*1000
		st.mu.Lock()
		st.metrics = []cpaext.QuotaMetricDTO{
			{Key: "short", Kind: KindWindow, Remaining: &zero, ResetAtMS: &rShort2, Status: MetricStatusExhausted},
			{Key: "week", Kind: KindWindow, Remaining: &zero, ResetAtMS: &rWeek1, Status: MetricStatusExhausted},
		}
		st.mu.Unlock()

		clk.Advance(time.Minute)
		_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})

		st.mu.Lock()
		defer st.mu.Unlock()
		if len(st.puts) != 1 || st.puts[0].ConstraintID != "week" {
			t.Fatalf("reset_at jump should reset only short and lease only week; got %+v", st.puts)
		}
	})

	t.Run("policy_rev_change_resets_window_streak", func(t *testing.T) {
		_, _, clk, st, _, svc := setup(t)
		st.mu.Lock()
		st.metrics = []cpaext.QuotaMetricDTO{{Key: "short", Kind: KindWindow, Remaining: &zero, Status: MetricStatusExhausted}}
		st.mu.Unlock()

		clk.Advance(time.Minute)
		_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})

		// Update config (bumping policy_rev).
		_, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-f01", Source: SourceOpenCode,
			Enabled: true, PollIntervalSec: 120, AutoAction: AutoActionCooldown,
			Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 2},
		}, "tab-1")
		if err != nil {
			t.Fatalf("SaveConfig(2): %v", err)
		}

		// First sample under new policy_rev must reset streak to 1 -> 0 PUTs.
		clk.Advance(time.Minute)
		_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})
		st.mu.Lock()
		if len(st.puts) != 0 {
			st.mu.Unlock()
			t.Fatalf("policy_rev change must reset streak; got %d PUTs", len(st.puts))
		}
		st.mu.Unlock()

		// Second sample under new policy_rev reaches 2 -> 1 PUT.
		clk.Advance(time.Minute)
		_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})
		st.mu.Lock()
		defer st.mu.Unlock()
		if len(st.puts) != 1 {
			t.Fatalf("expected 1 PUT after 2nd sample under new policy_rev, got %d", len(st.puts))
		}
	})

	t.Run("duplicate_sample_does_not_increment_consecutive_count", func(t *testing.T) {
		_, repo, clk, st, _, svc := setup(t)
		fixedObs := clk.Now().Add(time.Minute).UnixMilli()
		st.mu.Lock()
		st.metrics = []cpaext.QuotaMetricDTO{{Key: "short", Kind: KindWindow, Remaining: &zero, Status: MetricStatusExhausted}}
		st.overrideObsMS = fixedObs
		st.mu.Unlock()

		clk.Advance(time.Minute)
		_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})
		// Second refresh with IDENTICAL ObservedAtUnixMS (cached upstream sample) must NOT increment!
		clk.Advance(time.Minute)
		_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})

		st.mu.Lock()
		nPuts := len(st.puts)
		st.mu.Unlock()
		if nPuts != 0 {
			t.Fatalf("duplicate ObservedAtUnixMS must NOT trigger lease; got %d PUTs", nPuts)
		}
		heads, _ := repo.ListEvidenceHeads(ctx, "srv-1", "boot-1", "")
		if len(heads) != 1 || heads[0].Streak != 1 || heads[0].ObservedMS != fixedObs {
			t.Fatalf("duplicate sample must keep streak=1 observed_ms=%d, got %+v", fixedObs, heads)
		}

		// Newer ObservedAtUnixMS advances seq to 2 and triggers lease.
		st.mu.Lock()
		st.overrideObsMS = fixedObs + 60_000
		st.mu.Unlock()
		clk.Advance(time.Minute)
		_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})
		st.mu.Lock()
		defer st.mu.Unlock()
		if len(st.puts) != 1 {
			t.Fatalf("expected 1 PUT after genuinely new observation, got %d", len(st.puts))
		}
	})

	t.Run("missing_window_and_restart_persistence", func(t *testing.T) {
		db, _, clk, st, srv, svc1 := setup(t)
		ten := "10"
		st.mu.Lock()
		st.metrics = []cpaext.QuotaMetricDTO{
			{Key: "short", Kind: KindWindow, Remaining: &zero, Status: MetricStatusExhausted},
			{Key: "week", Kind: KindWindow, Remaining: &ten, Status: MetricStatusNormal},
		}
		st.mu.Unlock()

		// Sample 1: short=0 (count=1), week=10 (count=0).
		clk.Advance(time.Minute)
		_, _ = svc1.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})

		// Sample 2: complete response omits "short" -> interrupts short's streak to 0, while week=0 starts week at 1.
		st.mu.Lock()
		st.metrics = []cpaext.QuotaMetricDTO{
			{Key: "week", Kind: KindWindow, Remaining: &zero, Status: MetricStatusExhausted},
		}
		st.mu.Unlock()
		clk.Advance(time.Minute)
		_, _ = svc1.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})

		// Simulate process restart: brand-new Repository and Service reading the same SQLite DB.
		repo2 := extquota.New(db)
		vault2, _ := NewSecretVault(repo2, []byte("0123456789abcdef0123456789abcdef"))
		auth2 := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		svc2 := NewService(auth2, repo2, vault2, ServiceOptions{HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})

		// Sample 3 after restart: both short=0 (restarts at 1!) and week=0 (persisted 1 -> 2!).
		st.mu.Lock()
		st.metrics = []cpaext.QuotaMetricDTO{
			{Key: "short", Kind: KindWindow, Remaining: &zero, Status: MetricStatusExhausted},
			{Key: "week", Kind: KindWindow, Remaining: &zero, Status: MetricStatusExhausted},
		}
		st.mu.Unlock()
		clk.Advance(time.Minute)
		_, _ = svc2.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f01", BindingRev: "rev-1", Source: SourceOpenCode, BypassThrottle: true})

		st.mu.Lock()
		defer st.mu.Unlock()
		if len(st.puts) != 1 || st.puts[0].ConstraintID != "week" {
			t.Fatalf("after restart expected PUT only for persisted week (short interrupted), got %+v", st.puts)
		}
	})
}

// TestF02_EffectiveDeadlineDelayCapsAndStartupCleanup migrates the F02 portion of
// evidence/lease_test.go and covers all F02 acceptance criteria using a fake clock.
func TestF02_EffectiveDeadlineDelayCapsAndStartupCleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("20s_lease_delayed_25s_dropped_without_network_call", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		var putCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			if r.URL.Path == cpaWriterClaimPath {
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 7,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
				return
			}
			if r.Method == http.MethodPut {
				putCount.Add(1)
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		worker := NewLeaseOutboxWorker(auth, repo, "cpamp-test")
		worker.nowFunc = clk.Now
		snap := cpaext.AuthoritySnapshot{
			InstallationID: "inst-1", ConnectionID: "conn-1", ServerID: "srv-1", BootID: "boot-1",
			ConnectionEpoch: 1, Writable: true, IdentityPersisted: true,
		}
		reset := clk.Now().UnixMilli() + 20_000
		slot, box, err := worker.EnqueuePut(ctx, snap, LeasePutInput{
			TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek,
			Reason: "remaining_exhausted", ConstraintID: "balance", Action: AutoActionCooldown,
			PollIntervalSec: 60, ResetAtMS: &reset, RequireAlternative: true,
		})
		if err != nil {
			t.Fatalf("EnqueuePut: %v", err)
		}
		if slot.PolicyDeadlineMS != reset {
			t.Fatalf("slot.PolicyDeadlineMS = %d, want %d", slot.PolicyDeadlineMS, reset)
		}
		var wire cpaext.RuntimeOverridePutRequestDTO
		if err := json.Unmarshal([]byte(box.PayloadJSON), &wire); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if wire.PolicyDeadlineUnixMS != reset || wire.TTLSeconds != 20 {
			t.Fatalf("wire deadline/ttl = (%d, %d), want (%d, 20)", wire.PolicyDeadlineUnixMS, wire.TTLSeconds, reset)
		}

		// Delay 25s (5s past reset_at): FlushOutbox must mark dead/expired with 0 PUT network calls.
		clk.Advance(25 * time.Second)
		acked, err := worker.FlushOutbox(ctx, "srv-1", "boot-1")
		if err != nil || acked != 0 {
			t.Fatalf("FlushOutbox after expiry = (%d, %v), want (0, nil)", acked, err)
		}
		if putCount.Load() != 0 {
			t.Fatalf("expired PUT must NOT issue network call, got %d PUTs", putCount.Load())
		}
		boxAfter, _ := repo.GetOutboxRecord(ctx, box.ServerID, box.BootID, box.SlotID, box.WriterEpoch, box.Revision)
		slotAfter, _ := repo.GetLeaseSlot(ctx, "srv-1", slot.SlotID)
		if boxAfter.Status != extquota.OutboxStatusDead || slotAfter.DesiredState != extquota.LeaseStateExpired {
			t.Fatalf("expected dead outbox + expired slot, got box=%+v slot=%+v", boxAfter, slotAfter)
		}
	})

	t.Run("20s_lease_delayed_15s_caps_effective_expiry_to_5s_and_retries_identical_payload", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		var (
			mu          sync.Mutex
			rawPayloads []string
			attempts    int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			if r.URL.Path == cpaWriterClaimPath {
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 7,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
				return
			}
			if r.Method == http.MethodPut {
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				attempts++
				cur := attempts
				rawPayloads = append(rawPayloads, string(b))
				mu.Unlock()
				// Simulate first send reaching server but response failing (HTTP 502 / lost ack).
				if cur == 1 {
					http.Error(w, "ack lost", http.StatusBadGateway)
					return
				}
				var req cpaext.RuntimeOverridePutRequestDTO
				_ = json.Unmarshal(b, &req)
				nowMS := clk.Now().UnixMilli()
				remSec := int((req.PolicyDeadlineUnixMS - nowMS) / 1000)
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
					Active:          true,
					TTLSeconds:      remSec,
					ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		worker := NewLeaseOutboxWorker(auth, repo, "cpamp-test")
		worker.nowFunc = clk.Now
		snap := cpaext.AuthoritySnapshot{
			InstallationID: "inst-1", ConnectionID: "conn-1", ServerID: "srv-1", BootID: "boot-1",
			ConnectionEpoch: 1, Writable: true, IdentityPersisted: true,
		}
		reset := clk.Now().UnixMilli() + 20_000
		slot, _, err := worker.EnqueuePut(ctx, snap, LeasePutInput{
			TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek,
			Reason: "remaining_exhausted", ConstraintID: "balance", Action: AutoActionCooldown,
			PollIntervalSec: 60, ResetAtMS: &reset, RequireAlternative: true,
		})
		if err != nil {
			t.Fatalf("EnqueuePut: %v", err)
		}

		// Delay 12s -> attempt 1 hits server and loses ack (schedules 2s retry backoff).
		clk.Advance(12 * time.Second)
		if acked, err := worker.FlushOutbox(ctx, "srv-1", "boot-1"); err != nil || acked != 0 {
			t.Fatalf("FlushOutbox attempt 1 = (%d, %v), want (0, nil)", acked, err)
		}

		// Advance 3s (total 15s elapsed, 5s before reset) -> attempt 2 retries identical payload and succeeds.
		clk.Advance(3 * time.Second)
		if acked, err := worker.FlushOutbox(ctx, "srv-1", "boot-1"); err != nil || acked != 1 {
			t.Fatalf("FlushOutbox attempt 2 = (%d, %v), want (1, nil)", acked, err)
		}

		mu.Lock()
		if len(rawPayloads) != 2 || rawPayloads[0] != rawPayloads[1] {
			mu.Unlock()
			t.Fatalf("retry must send byte-identical payload, got %v", rawPayloads)
		}
		mu.Unlock()

		gotSlot, _ := repo.GetLeaseSlot(ctx, "srv-1", slot.SlotID)
		remMS := gotSlot.LeaseExpiresAtMS - clk.Now().UnixMilli()
		if gotSlot.LeaseExpiresAtMS != reset || remMS != 5_000 {
			t.Fatalf("expected remaining capped at 5000ms (deadline=%d), got exp=%d rem=%dms", reset, gotSlot.LeaseExpiresAtMS, remMS)
		}
	})

	t.Run("startup_cleanup_cancels_stale_and_legacy_puts_but_keeps_deletes_and_fresh_puts", func(t *testing.T) {
		db, repo := openMigratedDB(t)
		clk := newFakeClock()
		nowMS := clk.Now().UnixMilli()

		// 1. Expired pending PUT (deadline in the past).
		_, boxExpired, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-1", SlotID: "slot-expired", BootID: "boot-1", TargetKind: "provider", TargetID: "p1",
			BindingRev: "rev-1", Source: SourceDeepSeek, Reason: "r", ConstraintID: "c1", Action: AutoActionCooldown,
			DesiredState: extquota.LeaseStateActive, WriterEpoch: 1, PolicyDeadlineMS: nowMS - 1000, LeaseExpiresAtMS: nowMS - 1000,
		}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
			b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{Revision: rev, TTLSeconds: 20, PolicyDeadlineUnixMS: nowMS - 1000})
			return string(b), nil
		}, nowMS-25_000)
		if err != nil {
			t.Fatalf("seed expired put: %v", err)
		}

		// 2. Legacy pending PUT missing PolicyDeadlineUnixMS (0).
		_, boxLegacy, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-1", SlotID: "slot-legacy", BootID: "boot-1", TargetKind: "provider", TargetID: "p2",
			BindingRev: "rev-1", Source: SourceDeepSeek, Reason: "r", ConstraintID: "c2", Action: AutoActionCooldown,
			DesiredState: extquota.LeaseStateActive, WriterEpoch: 1,
		}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
			b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{Revision: rev, TTLSeconds: 120, PolicyDeadlineUnixMS: 0})
			return string(b), nil
		}, nowMS-5_000)
		if err != nil {
			t.Fatalf("seed legacy put: %v", err)
		}

		// 3. Fresh future pending PUT (must stay pending).
		_, boxFresh, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-1", SlotID: "slot-fresh", BootID: "boot-1", TargetKind: "provider", TargetID: "p3",
			BindingRev: "rev-1", Source: SourceDeepSeek, Reason: "r", ConstraintID: "c3", Action: AutoActionCooldown,
			DesiredState: extquota.LeaseStateActive, WriterEpoch: 1, PolicyDeadlineMS: nowMS + 60_000, LeaseExpiresAtMS: nowMS + 60_000,
		}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
			b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{BindingRev: "rev-1", Revision: rev, TTLSeconds: 60, PolicyDeadlineUnixMS: nowMS + 60_000})
			return string(b), nil
		}, nowMS)
		if err != nil {
			t.Fatalf("seed fresh put: %v", err)
		}
		if err := repo.InsertDeliveryGuard(ctx, extquota.DeliveryGuardRecord{
			ServerID: "srv-1", BootID: "boot-1", SlotID: "slot-fresh", WriterEpoch: 1, Revision: boxFresh.Revision,
			InstallationID: "inst-1", ConnectionID: "conn-1", ConnectionEpoch: 1,
			PolicyKind: extquota.GuardPolicyKindQuota, ScopeKey: extquota.DefaultScopeKey, GuardState: extquota.GuardStateReady,
		}); err != nil {
			t.Fatalf("seed fresh put guard: %v", err)
		}

		// 4. Pending DELETE (must NEVER be cancelled by startup cleanup).
		_, boxDel, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-1", SlotID: "slot-del", BootID: "boot-1", TargetKind: "provider", TargetID: "p4",
			BindingRev: "rev-1", Source: SourceDeepSeek, Reason: "r", ConstraintID: "c4", Action: AutoActionCooldown,
			DesiredState: extquota.LeaseStateRevoked, WriterEpoch: 1,
		}, extquota.OutboxOpDelete, func(rev uint64) (string, error) {
			return `{"revision":1}`, nil
		}, nowMS-50_000)
		if err != nil {
			t.Fatalf("seed pending delete: %v", err)
		}
		if err := repo.InsertDeliveryGuard(ctx, extquota.DeliveryGuardRecord{
			ServerID: "srv-1", BootID: "boot-1", SlotID: "slot-del", WriterEpoch: 1, Revision: boxDel.Revision,
			InstallationID: "inst-1", ConnectionID: "conn-1", ConnectionEpoch: 1,
			PolicyKind: extquota.GuardPolicyKindCleanup, ScopeKey: extquota.DefaultScopeKey, GuardState: extquota.GuardStateReady,
		}); err != nil {
			t.Fatalf("seed pending delete guard: %v", err)
		}

		// Simulate process restart with new repository & worker.
		repo2 := extquota.New(db)
		var delSent, putSent atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			if r.Method == http.MethodDelete {
				delSent.Add(1)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.Method == http.MethodPut {
				putSent.Add(1)
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{Active: true, ExpiresAtUnixMS: nowMS + 60_000})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		worker2 := NewLeaseOutboxWorker(auth, repo2, "cpamp-test")
		worker2.nowFunc = clk.Now
		if err := repo2.UpsertControlEpoch(ctx, extquota.ControlEpoch{
			InstallationID: "inst-1", ConnectionID: "conn-1", ServerID: "srv-1", BootID: "boot-1",
			ConnectionEpoch: 1, WriterEpoch: 1, ReconcileStatus: extquota.ReconcileStatusActive, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("seed control epoch: %v", err)
		}

		cancelled, err := worker2.CleanupStalePendingPuts(ctx, "srv-1", "boot-1")
		if err != nil || cancelled != 2 {
			t.Fatalf("CleanupStalePendingPuts = (%d, %v), want (2, nil)", cancelled, err)
		}
		gotExpBox, _ := repo2.GetOutboxRecord(ctx, boxExpired.ServerID, boxExpired.BootID, boxExpired.SlotID, boxExpired.WriterEpoch, boxExpired.Revision)
		gotLegBox, _ := repo2.GetOutboxRecord(ctx, boxLegacy.ServerID, boxLegacy.BootID, boxLegacy.SlotID, boxLegacy.WriterEpoch, boxLegacy.Revision)
		gotFreshBox, _ := repo2.GetOutboxRecord(ctx, boxFresh.ServerID, boxFresh.BootID, boxFresh.SlotID, boxFresh.WriterEpoch, boxFresh.Revision)
		gotDelBox, _ := repo2.GetOutboxRecord(ctx, boxDel.ServerID, boxDel.BootID, boxDel.SlotID, boxDel.WriterEpoch, boxDel.Revision)
		if gotExpBox.Status != extquota.OutboxStatusCancelled || gotLegBox.Status != extquota.OutboxStatusCancelled {
			t.Fatalf("stale/legacy PUTs must be cancelled: exp=%s legacy=%s", gotExpBox.Status, gotLegBox.Status)
		}
		if gotFreshBox.Status != extquota.OutboxStatusPending || gotDelBox.Status != extquota.OutboxStatusPending {
			t.Fatalf("fresh PUT and DELETE must stay pending: fresh=%s del=%s", gotFreshBox.Status, gotDelBox.Status)
		}

		// Flush after restart delivers ONLY the fresh PUT and the DELETE.
		acked, err := worker2.FlushOutbox(ctx, "srv-1", "boot-1")
		if err != nil || acked != 2 || putSent.Load() != 1 || delSent.Load() != 1 {
			t.Fatalf("post-cleanup flush: acked=%d err=%v puts=%d dels=%d", acked, err, putSent.Load(), delSent.Load())
		}
	})
}

// TestF03_OutboxAckReorderingAndFenceIsolation migrates the F03 portion of
// evidence/lease_test.go and covers all 5 F03 scenarios (PUT->DELETE, DELETE->PUT,
// DELETE 404, duplicate acks, fenced late PUT ack) comparing SQLite against a
// stateful mock CPA store.
func TestF03_OutboxAckReorderingAndFenceIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("put_then_delete_late_put_ack", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		var (
			mu         sync.Mutex
			cpaSlots   = map[string]string{}
			putArrived = make(chan struct{}, 1)
			releasePut = make(chan struct{})
		)
		defer func() {
			select {
			case <-releasePut:
			default:
				close(releasePut)
			}
		}()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			slotID := strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/")
			switch {
			case r.URL.Path == cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 7,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			case r.Method == http.MethodPut:
				var req cpaext.RuntimeOverridePutRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				cpaSlots[slotID] = extquota.LeaseStateActive
				mu.Unlock()
				putArrived <- struct{}{}
				<-releasePut
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
					SlotID: slotID, Active: true, TTLSeconds: req.TTLSeconds, ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
				})
			case r.Method == http.MethodDelete:
				mu.Lock()
				cpaSlots[slotID] = extquota.LeaseStateRevoked
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		worker := NewLeaseOutboxWorker(auth, repo, "cpamp-test")
		worker.nowFunc = clk.Now
		snap := cpaext.AuthoritySnapshot{
			InstallationID: "inst-1", ConnectionID: "conn-1", ServerID: "srv-1", BootID: "boot-1",
			ConnectionEpoch: 1, Writable: true, IdentityPersisted: true,
		}

		slot, _, err := worker.EnqueuePut(ctx, snap, LeasePutInput{
			TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek,
			Reason: "exhausted", ConstraintID: "balance", Action: AutoActionCooldown, PollIntervalSec: 60,
		})
		if err != nil {
			t.Fatalf("EnqueuePut: %v", err)
		}
		done := make(chan error, 1)
		go func() { _, e := worker.FlushOutbox(ctx, "srv-1", "boot-1"); done <- e }()
		<-putArrived

		// Enqueue DELETE rev 2 while PUT rev 1 ack is blocked in the single instance-level dispatcher.
		if _, _, err := worker.EnqueueDelete(ctx, snap, LeaseDeleteInput{
			SlotID: slot.SlotID, TargetKind: slot.TargetKind, TargetID: slot.TargetID,
			BindingRev: slot.BindingRev, Source: slot.Source, Reason: slot.Reason,
			ConstraintID: slot.ConstraintID, Action: slot.Action, ModelScope: slot.ModelScope,
		}); err != nil {
			t.Fatalf("EnqueueDelete: %v", err)
		}
		// Release PUT rev 1 first: single dispatcher serializes per-slot revisions so rev 2 runs strictly after rev 1.
		close(releasePut)
		if err := <-done; err != nil {
			t.Fatalf("FlushOutbox(PUT) returned error: %v", err)
		}
		if n, err := worker.FlushOutbox(ctx, "srv-1", "boot-1"); err != nil || n != 1 {
			t.Fatalf("FlushOutbox(DELETE) = (%d, %v)", n, err)
		}

		after, err := repo.GetLeaseSlot(ctx, "srv-1", slot.SlotID)
		if err != nil {
			t.Fatalf("GetLeaseSlot: %v", err)
		}
		mu.Lock()
		cpaState := cpaSlots[slot.SlotID]
		mu.Unlock()
		if after.MaxRevision != 2 || after.DesiredState != extquota.LeaseStateRevoked || after.DesiredState != cpaState {
			t.Fatalf("slot must remain rev=2 revoked matching CPA (%s), got %+v", cpaState, after)
		}
	})

	for _, delStatus := range []int{http.StatusNoContent, http.StatusNotFound} {
		name := "delete_then_put_late_delete_204_ack"
		if delStatus == http.StatusNotFound {
			name = "delete_then_put_late_delete_404_ack"
		}
		t.Run(name, func(t *testing.T) {
			clk := newFakeClock()
			repo := openMigratedRepo(t)
			var (
				mu         sync.Mutex
				cpaSlots   = map[string]string{}
				delArrived = make(chan struct{}, 1)
				releaseDel = make(chan struct{})
			)
			defer func() {
				select {
				case <-releaseDel:
				default:
					close(releaseDel)
				}
			}()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(cpaext.HeaderServerID, "srv-1")
				slotID := strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/")
				switch {
				case r.URL.Path == cpaWriterClaimPath:
					_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
						ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 7,
						TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
					})
				case r.Method == http.MethodPut:
					var req cpaext.RuntimeOverridePutRequestDTO
					_ = json.NewDecoder(r.Body).Decode(&req)
					mu.Lock()
					cpaSlots[slotID] = extquota.LeaseStateActive
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
						SlotID: slotID, Active: true, TTLSeconds: req.TTLSeconds, ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
					})
				case r.Method == http.MethodDelete:
					mu.Lock()
					cpaSlots[slotID] = extquota.LeaseStateRevoked
					mu.Unlock()
					delArrived <- struct{}{}
					<-releaseDel
					w.WriteHeader(delStatus)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
			worker := NewLeaseOutboxWorker(auth, repo, "cpamp-test")
			worker.nowFunc = clk.Now
			snap := cpaext.AuthoritySnapshot{
				InstallationID: "inst-1", ConnectionID: "conn-1", ServerID: "srv-1", BootID: "boot-1",
				ConnectionEpoch: 1, Writable: true, IdentityPersisted: true,
			}

			// Rev 1 PUT acked.
			slot, _, err := worker.EnqueuePut(ctx, snap, LeasePutInput{
				TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek,
				Reason: "exhausted", ConstraintID: "balance", Action: AutoActionCooldown, PollIntervalSec: 60,
			})
			if err != nil {
				t.Fatalf("EnqueuePut(1): %v", err)
			}
			if _, err := worker.FlushOutbox(ctx, "srv-1", "boot-1"); err != nil {
				t.Fatalf("FlushOutbox(1): %v", err)
			}

			// Rev 2 DELETE blocked in flight.
			if _, _, err := worker.EnqueueDelete(ctx, snap, LeaseDeleteInput{
				SlotID: slot.SlotID, TargetKind: slot.TargetKind, TargetID: slot.TargetID,
				BindingRev: slot.BindingRev, Source: slot.Source, Reason: slot.Reason,
				ConstraintID: slot.ConstraintID, Action: slot.Action, ModelScope: slot.ModelScope,
			}); err != nil {
				t.Fatalf("EnqueueDelete(2): %v", err)
			}
			done := make(chan error, 1)
			go func() { _, e := worker.FlushOutbox(ctx, "srv-1", "boot-1"); done <- e }()
			<-delArrived

			// Rev 3 PUT enqueued while DELETE rev 2 is still blocked in the single dispatcher.
			clk.Advance(10 * time.Second)
			if _, _, err := worker.EnqueuePut(ctx, snap, LeasePutInput{
				TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek,
				Reason: "exhausted", ConstraintID: "balance", Action: AutoActionCooldown, PollIntervalSec: 60,
			}); err != nil {
				t.Fatalf("EnqueuePut(3): %v", err)
			}
			// Release DELETE rev 2 before dispatching rev 3 (per-slot serial ordering under T5).
			close(releaseDel)
			if err := <-done; err != nil {
				t.Fatalf("FlushOutbox(DELETE rev 2): %v", err)
			}
			if n, err := worker.FlushOutbox(ctx, "srv-1", "boot-1"); err != nil || n != 1 {
				t.Fatalf("FlushOutbox(3) = (%d, %v)", n, err)
			}

			after, err := repo.GetLeaseSlot(ctx, "srv-1", slot.SlotID)
			if err != nil {
				t.Fatalf("GetLeaseSlot: %v", err)
			}
			mu.Lock()
			cpaState := cpaSlots[slot.SlotID]
			mu.Unlock()
			if after.MaxRevision != 3 || after.DesiredState != extquota.LeaseStateActive || after.DesiredState != cpaState {
				t.Fatalf("late DELETE (%d) must NOT regress rev=3 active slot matching CPA (%s), got %+v", delStatus, cpaState, after)
			}
		})
	}

	t.Run("fenced_late_put_ack_does_not_revive_revoked_slot", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		var (
			mu         sync.Mutex
			cpaSlots   = map[string]string{}
			putArrived = make(chan struct{}, 1)
			releasePut = make(chan struct{})
		)
		defer func() {
			select {
			case <-releasePut:
			default:
				close(releasePut)
			}
		}()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			slotID := strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/")
			switch {
			case r.URL.Path == cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 7,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			case r.URL.Path == cpaWriterFencePath:
				mu.Lock()
				for k := range cpaSlots {
					cpaSlots[k] = extquota.LeaseStateRevoked
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", FencedEpoch: 8, RevokedSlots: 1, FencedAtUnixMS: clk.Now().UnixMilli(),
				})
			case r.Method == http.MethodPut:
				var req cpaext.RuntimeOverridePutRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				cpaSlots[slotID] = extquota.LeaseStateActive
				mu.Unlock()
				putArrived <- struct{}{}
				<-releasePut
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
					SlotID: slotID, Active: true, TTLSeconds: req.TTLSeconds, ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		worker := NewLeaseOutboxWorker(auth, repo, "cpamp-test")
		worker.nowFunc = clk.Now
		snap := cpaext.AuthoritySnapshot{
			InstallationID: "inst-1", ConnectionID: "conn-1", ServerID: "srv-1", BootID: "boot-1",
			ConnectionEpoch: 1, Writable: true, IdentityPersisted: true,
		}

		slot, _, err := worker.EnqueuePut(ctx, snap, LeasePutInput{
			TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek,
			Reason: "exhausted", ConstraintID: "balance", Action: AutoActionCooldown, PollIntervalSec: 60,
		})
		if err != nil {
			t.Fatalf("EnqueuePut: %v", err)
		}
		done := make(chan error, 1)
		go func() { _, e := worker.FlushOutbox(ctx, "srv-1", "boot-1"); done <- e }()
		<-putArrived

		// Fence & revoke while PUT rev 1 is still in flight.
		res, err := worker.FenceAndDisable(ctx, snap, FenceRequest{
			Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-ds", Reason: "disable",
		})
		if err != nil || res.PendingReconcile {
			t.Fatalf("FenceAndDisable = (%+v, %v)", res, err)
		}

		close(releasePut)
		if err := <-done; err != nil {
			t.Fatalf("FlushOutbox(PUT): %v", err)
		}

		after, _ := repo.GetLeaseSlot(ctx, "srv-1", slot.SlotID)
		mu.Lock()
		cpaState := cpaSlots[slot.SlotID]
		mu.Unlock()
		if after.DesiredState != extquota.LeaseStateRevoked || after.DesiredState != cpaState {
			t.Fatalf("fenced late PUT ack must NOT revive revoked slot (CPA=%s), got %+v", cpaState, after)
		}
	})
}

// TestF09_DisableAndSwitchSourceStopsPollingAndFencesOldSlots migrates evidence/poll_test.go
// and tests all F09 replacement, multi-scope coexistence, in-flight request, restart replay,
// disconnect fence_pending, and invalid-source skipping scenarios.
func TestF09_DisableAndSwitchSourceStopsPollingAndFencesOldSlots(t *testing.T) {
	ctx := context.Background()

	// Part 1: Migrate all 3 modes from evidence/poll_test.go ("same", "switch", "source-only").
	for _, mode := range []string{"same", "switch", "source-only"} {
		t.Run("evidence_mode_"+mode, func(t *testing.T) {
			clk := newFakeClock()
			repo := openMigratedRepo(t)
			vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
			var reads, puts, fences atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(cpaext.HeaderServerID, "srv-1")
				switch r.URL.Path {
				case cpaext.CapabilitiesPath:
					_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
						ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ContractVersion: "v1",
						Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
					})
				case cpaRoutingTargetsPath:
					_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
						ServerID: "srv-1", BootID: "boot-1", AppliedRev: 1,
						Targets: []cpaext.RoutingTargetDTO{
							{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-p-ds-live", Available: true},
						},
					})
				case cpaWriterClaimPath:
					_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
						ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 1,
						TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
					})
				case cpaWriterFencePath:
					fences.Add(1)
					_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
						ServerID: "srv-1", BootID: "boot-1", FencedEpoch: 2, RevokedSlots: 1, FencedAtUnixMS: clk.Now().UnixMilli(),
					})
				case cpaQuotaReadPath:
					var req struct {
						Source string `json:"source"`
						Rev    string `json:"binding_rev"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					reads.Add(1)
					rem := "0"
					_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
						JobID: clk.Now().Format(time.RFC3339), Status: "completed", ServerID: "srv-1", BootID: "boot-1",
						Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-ds", BindingRev: req.Rev,
						InnerHTTPStatus: 200, ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
						Metrics: []cpaext.QuotaMetricDTO{
							{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Unit: "CNY", Currency: "CNY", Remaining: &rem, Status: MetricStatusNormal},
						},
					})
				default:
					if r.Method == http.MethodPut {
						var req cpaext.RuntimeOverridePutRequestDTO
						_ = json.NewDecoder(r.Body).Decode(&req)
						if !req.RequireAlternative {
							t.Errorf("F13 violation: cooldown PUT missing require_alternative=true")
						}
						if req.BindingRev != "rev-p-ds-live" {
							t.Errorf("F10 violation: expected live catalog binding_rev %q, got %q", "rev-p-ds-live", req.BindingRev)
						}
						puts.Add(1)
						_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
							Active: true, TTLSeconds: req.TTLSeconds, ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
						})
						return
					}
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "fixture", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
			svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})
			cfg := ProviderQuotaConfig{
				TargetKind: "provider", TargetID: "p-ds", Source: SourceDeepSeek,
				Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
				Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 2},
			}
			if _, _, err := svc.SaveConfig(ctx, cfg, "tab"); err != nil {
				t.Fatalf("SaveConfig(setup): %v", err)
			}
			poll := func() { clk.Advance(61 * time.Second); svc.runPollCycle(ctx) }
			poll()
			poll()
			if reads.Load() != 2 || puts.Load() != 1 {
				t.Fatalf("setup failed: reads=%d puts=%d", reads.Load(), puts.Load())
			}

			cfg.Enabled = false
			cfg.AutoAction = AutoActionNone
			if mode == "source-only" {
				cfg.Source = SourceDisabled
				cfg.Enabled = true
				cfg.AutoAction = AutoActionCooldown
			}
			if mode == "switch" {
				cfg.Source = SourceDisabled
			}
			saveRes, err := svc.SaveConfigDetailed(ctx, cfg, "tab")
			if err != nil {
				t.Fatalf("SaveConfigDetailed(%s): %v", mode, err)
			}
			if saveRes.Config.Enabled || saveRes.Config.AutoAction != AutoActionNone {
				t.Fatalf("saved config must be normalized disabled: %+v", saveRes.Config)
			}
			if fences.Load() != 1 || saveRes.FencePending {
				t.Fatalf("expected 1 fence call with fence_pending=false, got fences=%d res=%+v", fences.Load(), saveRes)
			}

			rows, err := svc.ListConfigsForTarget(ctx, "provider", "p-ds")
			if err != nil {
				t.Fatalf("ListConfigsForTarget: %v", err)
			}
			for _, r := range rows {
				if r.Source == SourceDeepSeek && (r.Enabled || r.AutoAction != AutoActionNone) {
					t.Fatalf("previous deepseek row must be disabled, got %+v", r)
				}
			}

			poll()
			if reads.Load() != 2 || puts.Load() != 1 {
				t.Fatalf("after disabling (%s), expected 0 additional reads/PUTs; got reads=%d puts=%d", mode, reads.Load()-2, puts.Load()-1)
			}
		})
	}

	// Part 2: Switch to another active source, distinct scopes coexistence, and independent addition.
	t.Run("switch_source_coexisting_scopes_and_independent_addition", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
		var (
			mu         sync.Mutex
			polledSrcs []string
			fencedSrcs []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			switch r.URL.Path {
			case cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
				})
			case cpaRoutingTargetsPath:
				_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
					ServerID: "srv-1", BootID: "boot-1", AppliedRev: 1,
					Targets: []cpaext.RoutingTargetDTO{
						{TargetKind: "provider", TargetID: "p-multi", BindingRev: "rev-p-multi-live", Available: true},
					},
				})
			case cpaRuntimeOverridesBasePath:
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideListResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", WriterEpoch: 1, FencedEpoch: 0, Slots: []cpaext.RuntimeOverrideSlotDTO{},
				})
			case cpaWriterFencePath:
				var req cpaext.WriterFenceRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				fencedSrcs = append(fencedSrcs, req.Source)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", FencedEpoch: 2, FencedAtUnixMS: clk.Now().UnixMilli(),
				})
			case cpaQuotaReadPath:
				var req cpaext.QuotaReadRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				polledSrcs = append(polledSrcs, req.Source)
				mu.Unlock()
				rem := "50"
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					JobID: "j", Status: "ok", ServerID: "srv-1", BootID: "boot-1",
					Source: req.Source, TargetKind: req.TargetKind, TargetID: req.TargetID, BindingRev: req.BindingRev,
					InnerHTTPStatus: 200, ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
					Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Currency: "CNY", Remaining: &rem, Status: MetricStatusNormal}},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})

		// Add scope-a (deepseek) and independently add scope-b (moonshot) without PreviousSource.
		if _, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-multi", Source: SourceDeepSeek, ScopeKey: "scope-a",
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
		}, "tab"); err != nil {
			t.Fatalf("SaveConfig(scope-a): %v", err)
		}
		if _, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-multi", Source: SourceMoonshot, ScopeKey: "scope-b",
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
		}, "tab"); err != nil {
			t.Fatalf("SaveConfig(scope-b): %v", err)
		}

		// Replace scope-a deepseek with siliconflow via PreviousSource/PreviousScopeKey.
		res, err := svc.SaveConfigDetailed(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-multi", Source: SourceSiliconFlow, ScopeKey: "scope-a",
			PreviousSource: SourceDeepSeek, PreviousScopeKey: "scope-a",
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
		}, "tab")
		if err != nil {
			t.Fatalf("SaveConfigDetailed(replace): %v", err)
		}
		if len(res.DisabledConfigs) != 1 || res.DisabledConfigs[0].Source != SourceDeepSeek {
			t.Fatalf("expected disabled_configs=[deepseek], got %+v", res.DisabledConfigs)
		}

		// Independent scope-b (moonshot) MUST still be enabled!
		rows, _ := svc.ListConfigsForTarget(ctx, "provider", "p-multi")
		seen := map[string]bool{}
		for _, r := range rows {
			seen[r.Source+"|"+r.ScopeKey] = r.Enabled
		}
		if seen["deepseek|scope-a"] || !seen["siliconflow|scope-a"] || !seen["moonshot|scope-b"] {
			t.Fatalf("unexpected row states after replacement: %+v", seen)
		}

		// Poll cycle must poll siliconflow + moonshot, and NEVER deepseek.
		clk.Advance(61 * time.Second)
		svc.runPollCycle(ctx)
		mu.Lock()
		defer mu.Unlock()
		if len(fencedSrcs) != 1 || fencedSrcs[0] != SourceDeepSeek {
			t.Fatalf("expected only deepseek fenced, got %v", fencedSrcs)
		}
		for _, s := range polledSrcs {
			if s == SourceDeepSeek {
				t.Fatalf("replaced source deepseek was still polled: %v", polledSrcs)
			}
		}
		if len(polledSrcs) != 2 {
			t.Fatalf("expected 2 active polls (siliconflow + moonshot), got %v", polledSrcs)
		}
	})

	// Part 3: In-flight old poll during switch, disconnect fence_pending, restart no-replay, and skipping disabled/invalid DB rows.
	t.Run("inflight_poll_disconnect_fence_pending_restart_and_invalid_db_rows", func(t *testing.T) {
		db, repo := openMigratedDB(t)
		clk := newFakeClock()
		vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

		var (
			failFence   atomic.Bool
			reads       atomic.Int32
			puts        atomic.Int32
			readEntered = make(chan struct{}, 1)
			releaseRead = make(chan struct{})
		)
		defer func() {
			select {
			case <-releaseRead:
			default:
				close(releaseRead)
			}
		}()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			switch r.URL.Path {
			case cpaext.CapabilitiesPath:
				_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
					ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ContractVersion: "v1",
					Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
				})
			case cpaRoutingTargetsPath:
				_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
					ServerID: "srv-1", BootID: "boot-1", AppliedRev: 1,
					Targets: []cpaext.RoutingTargetDTO{
						{TargetKind: "provider", TargetID: "p-race", BindingRev: "rev-1", Available: true},
					},
				})
			case cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 1,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			case cpaWriterFencePath:
				if failFence.Load() {
					http.Error(w, "cpa unreachable", http.StatusServiceUnavailable)
					return
				}
				_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", FencedEpoch: 2, FencedAtUnixMS: clk.Now().UnixMilli(),
				})
			case cpaQuotaReadPath:
				reads.Add(1)
				select {
				case readEntered <- struct{}{}:
				default:
				}
				<-releaseRead
				rem := "0"
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					JobID: "j", Status: "ok", ServerID: "srv-1", BootID: "boot-1",
					Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-race", BindingRev: "rev-1",
					InnerHTTPStatus: 200, ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
					Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Currency: "CNY", Remaining: &rem, Status: MetricStatusExhausted}},
				})
			default:
				if r.Method == http.MethodPut {
					puts.Add(1)
					w.WriteHeader(http.StatusOK)
					return
				}
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})
		_, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-race", Source: SourceDeepSeek,
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
			Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 1},
		}, "tab")
		if err != nil {
			t.Fatalf("SaveConfig(setup): %v", err)
		}

		// Queue a pending PUT directly in outbox (unflushed) to test restart no-replay.
		snap, _ := auth.Snapshot(ctx)
		if _, _, err := svc.Outbox().EnqueuePut(ctx, snap, LeasePutInput{
			TargetKind: "provider", TargetID: "p-race", BindingRev: "rev-1", Source: SourceDeepSeek,
			Reason: "exhausted", ConstraintID: "balance.CNY", Action: AutoActionCooldown, PollIntervalSec: 60,
		}); err != nil {
			t.Fatalf("EnqueuePut(pending): %v", err)
		}

		// Start an in-flight refresh for deepseek, block it, then switch to disabled while CPA fence fails (503).
		refreshDone := make(chan error, 1)
		go func() {
			_, rErr := svc.RefreshTarget(ctx, RefreshRequest{
				TargetKind: "provider", TargetID: "p-race", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true,
			})
			refreshDone <- rErr
		}()
		<-readEntered

		failFence.Store(true)
		saveRes, err := svc.SaveConfigDetailed(ctx, ProviderQuotaConfig{
			TargetKind: "provider", TargetID: "p-race", Source: SourceDisabled,
			PreviousSource: SourceDeepSeek,
		}, "tab")
		if err != nil {
			t.Fatalf("SaveConfigDetailed(disable under 503): %v", err)
		}
		if !saveRes.FencePending || saveRes.Fence == nil || !saveRes.Fence.PendingReconcile {
			t.Fatalf("expected fence_pending=true when CPA fence fails, got %+v", saveRes)
		}

		// Release the in-flight poll: must fail generation check (policy_rev bumped) and emit 0 PUTs.
		close(releaseRead)
		if rErr := <-refreshDone; !errors.Is(rErr, cpaext.ErrGenerationMismatch) {
			t.Fatalf("in-flight refresh during source disable expected ErrGenerationMismatch, got %v", rErr)
		}
		// Local fence must also block any direct EnqueuePut for deepseek.
		if _, _, eErr := svc.Outbox().EnqueuePut(ctx, snap, LeasePutInput{
			TargetKind: "provider", TargetID: "p-race", BindingRev: "rev-1", Source: SourceDeepSeek,
			Reason: "exhausted", ConstraintID: "balance.CNY", Action: AutoActionCooldown, PollIntervalSec: 60,
		}); !errors.Is(eErr, ErrScopeFenced) {
			t.Fatalf("expected ErrScopeFenced even when external fence pending, got %v", eErr)
		}

		// Simulate process restart on same DB: pending deepseek PUT was already cancelled -> 0 PUTs replayed.
		repo2 := extquota.New(db)
		vault2, _ := NewSecretVault(repo2, []byte("0123456789abcdef0123456789abcdef"))
		svc2 := NewService(auth, repo2, vault2, ServiceOptions{HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})
		if acked, err := svc2.Outbox().FlushOutbox(ctx, "srv-1", "boot-1"); err != nil || acked != 0 || puts.Load() != 0 {
			t.Fatalf("restarted outbox must not replay cancelled PUT: acked=%d err=%v puts=%d", acked, err, puts.Load())
		}

		// Inject corrupt enabled=1 rows for "disabled" and an invalid source directly into SQLite:
		// runPollCycle must skip both without issuing any upstream quota-read.
		_ = repo2.UpsertQuotaConfig(ctx, extquota.QuotaConfigRecord{
			ServerID: "srv-1", TargetKind: "provider", TargetID: "p-corrupt-1", Source: SourceDisabled,
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown, UpdatedAtMS: clk.Now().UnixMilli(),
		})
		_ = repo2.UpsertQuotaConfig(ctx, extquota.QuotaConfigRecord{
			ServerID: "srv-1", TargetKind: "provider", TargetID: "p-corrupt-2", Source: "invalid_legacy_source",
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown, UpdatedAtMS: clk.Now().UnixMilli(),
		})
		readsBefore := reads.Load()
		clk.Advance(61 * time.Second)
		svc2.runPollCycle(ctx)
		if reads.Load() != readsBefore {
			t.Fatalf("runPollCycle must skip disabled and invalid sources, got %d extra reads", reads.Load()-readsBefore)
		}
	})
}

// TestF13_BothCooldownAndDeprioritizeRequireAlternative verifies that both
// cooldown and deprioritize set RequireAlternative=true on initial PUTs and on
// TTL/2 renewals, and that the 3-tier policy rejects unsupported auto_action values.
func TestF13_BothCooldownAndDeprioritizeRequireAlternative(t *testing.T) {
	ctx := context.Background()

	// Validate 3-tier policy enum.
	if err := ValidateConfig(&ProviderQuotaConfig{
		TargetKind: "provider", TargetID: "p1", Source: SourceDeepSeek, AutoAction: "hard_cooldown",
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for unknown auto_action, got %v", err)
	}

	for _, action := range []string{AutoActionCooldown, AutoActionDeprioritize} {
		t.Run("action_"+action, func(t *testing.T) {
			clk := newFakeClock()
			repo := openMigratedRepo(t)
			vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

			var (
				mu       sync.Mutex
				putCalls []cpaext.RuntimeOverridePutRequestDTO
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(cpaext.HeaderServerID, "srv-1")
				switch r.URL.Path {
				case cpaext.CapabilitiesPath:
					_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
						ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ContractVersion: "v1",
						Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
					})
				case cpaRoutingTargetsPath:
					_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
						ServerID: "srv-1", BootID: "boot-1", AppliedRev: 1,
						Targets: []cpaext.RoutingTargetDTO{
							{TargetKind: "provider", TargetID: "p-f13", BindingRev: "rev-1", Available: true},
						},
					})
				case cpaWriterClaimPath:
					_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
						ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 7,
						TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
					})
				case cpaQuotaReadPath:
					rem := "0"
					_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
						JobID: "j", Status: "ok", ServerID: "srv-1", BootID: "boot-1",
						Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-f13", BindingRev: "rev-1",
						InnerHTTPStatus: 200, ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
						Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Currency: "CNY", Remaining: &rem, Status: MetricStatusExhausted}},
					})
				default:
					if r.Method == http.MethodPut {
						var req cpaext.RuntimeOverridePutRequestDTO
						_ = json.NewDecoder(r.Body).Decode(&req)
						mu.Lock()
						putCalls = append(putCalls, req)
						mu.Unlock()
						_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
							Active: true, TTLSeconds: req.TTLSeconds, ExpiresAtUnixMS: req.PolicyDeadlineUnixMS,
						})
						return
					}
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
			svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})
			_, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
				TargetKind: "provider", TargetID: "p-f13", Source: SourceDeepSeek,
				Enabled: true, PollIntervalSec: 60, AutoAction: action,
				Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 2},
			}, "tab")
			if err != nil {
				t.Fatalf("SaveConfig: %v", err)
			}

			clk.Advance(time.Minute)
			_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f13", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})
			clk.Advance(time.Minute)
			_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-f13", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})

			// Advance past TTL/2 (60s for a 120s TTL) with genuinely newer observed_at_ms
			// and trigger unified renewal via ScanDueLeaseRenewals.
			clk.Advance(70 * time.Second)
			authSnap, _ := auth.Snapshot(ctx)
			renewed, err := svc.ScanDueLeaseRenewals(ctx, authSnap)
			if err != nil || renewed != 1 {
				t.Fatalf("ScanDueLeaseRenewals = (%d, %v), want (1, nil)", renewed, err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(putCalls) != 2 {
				t.Fatalf("expected 2 PUTs (initial + renewal), got %d", len(putCalls))
			}
			for i, call := range putCalls {
				if call.Action != action || !call.RequireAlternative {
					t.Fatalf("PUT #%d: action=%q require_alternative=%v, want (%q, true)", i+1, call.Action, call.RequireAlternative, action)
				}
			}
		})
	}
}
