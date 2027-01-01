package providerquota

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

// TestF10_RealBindingRevResolutionDriftAndStartupDefaultCleanup covers all F10
// CPAMP Manager requirements using deterministic fake clocks (zero time.Sleep):
//  1. Background poll & manual refresh without caller binding_rev resolve real binding_rev
//     from CPA /v8/management/routing/targets and emit wire PUT with real binding_rev (never
//     "default"), RequireAlternative=true, and valid PolicyDeadlineUnixMS.
//  2. Missing target or empty/"default" catalog binding_rev -> binding_unverified & 0 PUTs.
//  3. CPA 409 binding_rev_mismatch and mid-collection catalog drift -> binding_unverified & 0 PUTs
//     (preserving any prior last_success display metrics as stale).
//  4. Startup outbox cleanup cancels legacy pending PUTs with binding_rev="default" or "" while
//     preserving pending DELETEs and valid future PUTs.
func TestF10_RealBindingRevResolutionDriftAndStartupDefaultCleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("background_poll_and_manual_refresh_resolve_real_binding_rev", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

		var (
			mu          sync.Mutex
			readRevs    []string
			putCalls    []cpaext.RuntimeOverridePutRequestDTO
			catalogHits atomic.Int32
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
				catalogHits.Add(1)
				_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
					ServerID: "srv-1", BootID: "boot-1", AppliedRev: 12,
					Targets: []cpaext.RoutingTargetDTO{
						{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-real-abc123", Available: true},
					},
				})
			case cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 3,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			case cpaQuotaReadPath:
				var req cpaext.QuotaReadRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				readRevs = append(readRevs, req.BindingRev)
				mu.Unlock()
				rem := "0"
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					JobID: "j", Status: "completed", ServerID: "srv-1", BootID: "boot-1",
					Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-ds", BindingRev: req.BindingRev,
					InnerHTTPStatus: 200, ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
					Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem, Status: MetricStatusExhausted}},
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
			TargetKind: "provider", TargetID: "p-ds", Source: SourceDeepSeek,
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
			Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 2},
		}, "tab")
		if err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}

		// Sample 1 via background poll (no caller binding_rev).
		clk.Advance(61 * time.Second)
		svc.runPollCycle(ctx)

		// Sample 2 via manual refresh (no caller binding_rev) -> hits consecutive=2 and emits PUT.
		clk.Advance(61 * time.Second)
		snap, err := svc.RefreshTarget(ctx, RefreshRequest{
			TargetKind: "provider", TargetID: "p-ds", Source: SourceDeepSeek,
		})
		if err != nil || snap.Status != SnapshotStatusOK || snap.BindingRev != "rev-real-abc123" {
			t.Fatalf("manual refresh failed: snap=%+v err=%v", snap, err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(readRevs) != 2 || readRevs[0] != "rev-real-abc123" || readRevs[1] != "rev-real-abc123" {
			t.Fatalf("expected both quota-reads to carry real binding_rev, got %v", readRevs)
		}
		if len(putCalls) != 1 {
			t.Fatalf("expected 1 PUT lease, got %+v", putCalls)
		}
		put := putCalls[0]
		if put.BindingRev != "rev-real-abc123" || put.BindingRev == "default" {
			t.Fatalf("PUT binding_rev = %q, want rev-real-abc123", put.BindingRev)
		}
		if !put.RequireAlternative {
			t.Fatalf("PUT must set RequireAlternative=true (F13), got %+v", put)
		}
		if put.PolicyDeadlineUnixMS <= clk.Now().UnixMilli() {
			t.Fatalf("PUT must pin valid future PolicyDeadlineUnixMS (F02), got %+v", put)
		}
		if catalogHits.Load() < 2 {
			t.Fatalf("expected routing targets catalog lookups, got %d", catalogHits.Load())
		}
	})

	t.Run("missing_target_or_drift_or_cpa_409_marks_binding_unverified_with_zero_puts", func(t *testing.T) {
		clk := newFakeClock()
		repo := openMigratedRepo(t)
		vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))

		var (
			mu                sync.Mutex
			catalogRev        = "rev-v1"
			omitTarget        = false
			driftDuringRead   = false
			return409Mismatch = false
			puts              atomic.Int32
			reads             atomic.Int32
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
				mu.Lock()
				rev := catalogRev
				omit := omitTarget
				mu.Unlock()
				targets := []cpaext.RoutingTargetDTO{}
				if !omit {
					targets = append(targets, cpaext.RoutingTargetDTO{
						TargetKind: "provider", TargetID: "p-drift", BindingRev: rev, Available: true,
					})
				}
				_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
					ServerID: "srv-1", BootID: "boot-1", AppliedRev: 5, Targets: targets,
				})
			case cpaWriterClaimPath:
				_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
					ServerID: "srv-1", BootID: "boot-1", WriterID: "cpamp-test", WriterEpoch: 3,
					TTLSeconds: 300, ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
				})
			case cpaQuotaReadPath:
				reads.Add(1)
				var req cpaext.QuotaReadRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				ret409 := return409Mismatch
				drift := driftDuringRead
				if drift {
					catalogRev = "rev-v2"
				}
				curRev := catalogRev
				mu.Unlock()
				if ret409 {
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
						Status:       "binding_rev_mismatch",
						ServerID:     "srv-1",
						BootID:       "boot-1",
						Source:       SourceDeepSeek,
						TargetKind:   "provider",
						TargetID:     "p-drift",
						BindingRev:   curRev,
						ErrorCode:    "binding_rev_mismatch",
						ErrorMessage: "request binding_rev does not match current target binding_rev",
						Complete:     false,
					})
					return
				}
				rem := "0"
				if reads.Load() == 1 {
					rem = "42.00"
				}
				_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
					JobID: "j", Status: "completed", ServerID: "srv-1", BootID: "boot-1",
					Source: SourceDeepSeek, TargetKind: "provider", TargetID: "p-drift", BindingRev: req.BindingRev,
					InnerHTTPStatus: 200, ObservedAtUnixMS: clk.Now().UnixMilli(), Complete: true,
					Metrics: []cpaext.QuotaMetricDTO{{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem, Status: MetricStatusNormal}},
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
			TargetKind: "provider", TargetID: "p-drift", Source: SourceDeepSeek,
			Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionCooldown,
			Threshold: &ThresholdConfig{MinRemaining: "0", ConsecutiveSamples: 1},
		}, "tab")
		if err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}

		// Baseline healthy sample (42.00) under rev-v1.
		clk.Advance(time.Minute)
		snap1, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-drift", Source: SourceDeepSeek, BypassThrottle: true})
		if err != nil || snap1.Status != SnapshotStatusOK {
			t.Fatalf("baseline refresh failed: %+v %v", snap1, err)
		}

		// Case 1: Mid-collection catalog drift (rev-v1 -> rev-v2 while reading exhausted=0) -> binding_unverified, 0 PUTs, keeps prior 42.00 stale display metrics.
		mu.Lock()
		driftDuringRead = true
		mu.Unlock()
		clk.Advance(time.Minute)
		snapDrift, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-drift", Source: SourceDeepSeek, BypassThrottle: true})
		if err != nil {
			t.Fatalf("drift refresh unexpected error: %v", err)
		}
		if snapDrift.Status != SnapshotStatusBindingUnverified || snapDrift.ErrorCode != "binding_rev_mismatch" || !snapDrift.Stale || len(snapDrift.Metrics) != 1 || *snapDrift.Metrics[0].Remaining != "42.00" {
			t.Fatalf("expected binding_unverified preserving stale 42.00 display metric, got %+v", snapDrift)
		}
		if puts.Load() != 0 {
			t.Fatalf("drifted sample must emit 0 PUTs, got %d", puts.Load())
		}

		// Case 2: CPA returns HTTP 409 binding_rev_mismatch -> binding_unverified, 0 PUTs.
		mu.Lock()
		driftDuringRead = false
		return409Mismatch = true
		catalogRev = "rev-v3"
		mu.Unlock()
		clk.Advance(time.Minute)
		snap409, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-drift", Source: SourceDeepSeek, BypassThrottle: true})
		if err != nil {
			t.Fatalf("409 refresh unexpected error: %v", err)
		}
		if snap409.Status != SnapshotStatusBindingUnverified || snap409.ErrorCode != "binding_rev_mismatch" {
			t.Fatalf("expected binding_unverified on CPA 409, got %+v", snap409)
		}
		if puts.Load() != 0 {
			t.Fatalf("409 mismatch must emit 0 PUTs, got %d", puts.Load())
		}

		// Case 3: Target missing from routing catalog -> binding_unverified, 0 upstream quota-read & 0 PUTs.
		mu.Lock()
		return409Mismatch = false
		omitTarget = true
		mu.Unlock()
		readsBefore := reads.Load()
		clk.Advance(time.Minute)
		snapMissing, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-drift", Source: SourceDeepSeek, BypassThrottle: true})
		if err != nil {
			t.Fatalf("missing-target refresh unexpected error: %v", err)
		}
		if snapMissing.Status != SnapshotStatusBindingUnverified || snapMissing.ErrorCode != "binding_unverified" {
			t.Fatalf("expected binding_unverified for missing catalog target, got %+v", snapMissing)
		}
		if reads.Load() != readsBefore || puts.Load() != 0 {
			t.Fatalf("missing catalog target must not issue quota-read or PUT: reads=%d puts=%d", reads.Load()-readsBefore, puts.Load())
		}
	})

	t.Run("startup_cleanup_cancels_legacy_default_and_empty_binding_rev_puts_keeping_deletes", func(t *testing.T) {
		db, repo := openMigratedDB(t)
		clk := newFakeClock()
		nowMS := clk.Now().UnixMilli()
		futureDeadline := nowMS + 60_000

		// Legacy PUT with binding_rev="default" (even with future deadline) must be cancelled on upgrade startup.
		_, boxDefault, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-1", SlotID: "slot-default", BootID: "boot-1", TargetKind: "provider", TargetID: "p1",
			BindingRev: "default", Source: SourceDeepSeek, Reason: "r", ConstraintID: "c1", Action: AutoActionCooldown,
			DesiredState: extquota.LeaseStateActive, WriterEpoch: 1, PolicyDeadlineMS: futureDeadline, LeaseExpiresAtMS: futureDeadline,
		}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
			b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{
				TargetKind: "provider", TargetID: "p1", BindingRev: "default", Revision: rev,
				TTLSeconds: 60, PolicyDeadlineUnixMS: futureDeadline,
			})
			return string(b), nil
		}, nowMS)
		if err != nil {
			t.Fatalf("seed default put: %v", err)
		}

		// Legacy PUT with empty binding_rev="" must also be cancelled.
		_, boxEmpty, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-1", SlotID: "slot-empty", BootID: "boot-1", TargetKind: "provider", TargetID: "p2",
			BindingRev: "", Source: SourceDeepSeek, Reason: "r", ConstraintID: "c2", Action: AutoActionCooldown,
			DesiredState: extquota.LeaseStateActive, WriterEpoch: 1, PolicyDeadlineMS: futureDeadline, LeaseExpiresAtMS: futureDeadline,
		}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
			b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{
				TargetKind: "provider", TargetID: "p2", BindingRev: "", Revision: rev,
				TTLSeconds: 60, PolicyDeadlineUnixMS: futureDeadline,
			})
			return string(b), nil
		}, nowMS)
		if err != nil {
			t.Fatalf("seed empty-rev put: %v", err)
		}

		// Pending DELETE for a legacy default slot MUST still be preserved and delivered.
		_, boxDel, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-1", SlotID: "slot-del-default", BootID: "boot-1", TargetKind: "provider", TargetID: "p3",
			BindingRev: "default", Source: SourceDeepSeek, Reason: "r", ConstraintID: "c3", Action: AutoActionCooldown,
			DesiredState: extquota.LeaseStateRevoked, WriterEpoch: 1,
		}, extquota.OutboxOpDelete, func(rev uint64) (string, error) {
			return `{"revision":1}`, nil
		}, nowMS)
		if err != nil {
			t.Fatalf("seed delete: %v", err)
		}
		if err := repo.InsertDeliveryGuard(ctx, extquota.DeliveryGuardRecord{
			ServerID: "srv-1", BootID: "boot-1", SlotID: "slot-del-default", WriterEpoch: 1, Revision: boxDel.Revision,
			InstallationID: "inst-1", ConnectionID: "conn-1", ConnectionEpoch: 1,
			PolicyKind: extquota.GuardPolicyKindCleanup, ScopeKey: extquota.DefaultScopeKey, GuardState: extquota.GuardStateReady,
		}); err != nil {
			t.Fatalf("seed delete guard: %v", err)
		}

		// Valid PUT with real binding_rev and future deadline must stay pending.
		_, boxValid, err := repo.AdvanceLeaseSlotAndEnqueueOutbox(ctx, extquota.LeaseSlotRecord{
			ServerID: "srv-1", SlotID: "slot-real", BootID: "boot-1", TargetKind: "provider", TargetID: "p4",
			BindingRev: "rev-real-99", Source: SourceDeepSeek, Reason: "r", ConstraintID: "c4", Action: AutoActionCooldown,
			DesiredState: extquota.LeaseStateActive, WriterEpoch: 1, PolicyDeadlineMS: futureDeadline, LeaseExpiresAtMS: futureDeadline,
		}, extquota.OutboxOpPut, func(rev uint64) (string, error) {
			b, _ := json.Marshal(cpaext.RuntimeOverridePutRequestDTO{
				TargetKind: "provider", TargetID: "p4", BindingRev: "rev-real-99", Revision: rev,
				TTLSeconds: 60, PolicyDeadlineUnixMS: futureDeadline,
			})
			return string(b), nil
		}, nowMS)
		if err != nil {
			t.Fatalf("seed valid put: %v", err)
		}
		if err := repo.InsertDeliveryGuard(ctx, extquota.DeliveryGuardRecord{
			ServerID: "srv-1", BootID: "boot-1", SlotID: "slot-real", WriterEpoch: 1, Revision: boxValid.Revision,
			InstallationID: "inst-1", ConnectionID: "conn-1", ConnectionEpoch: 1,
			PolicyKind: extquota.GuardPolicyKindQuota, ScopeKey: extquota.DefaultScopeKey, GuardState: extquota.GuardStateReady,
		}); err != nil {
			t.Fatalf("seed valid put guard: %v", err)
		}

		var putSent, delSent atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			if r.Method == http.MethodDelete {
				delSent.Add(1)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.Method == http.MethodPut {
				putSent.Add(1)
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{Active: true, ExpiresAtUnixMS: futureDeadline})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		repo2 := extquota.New(db)
		auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "k", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
		worker := NewLeaseOutboxWorker(auth, repo2, "cpamp-test")
		worker.nowFunc = clk.Now
		if err := repo2.UpsertControlEpoch(ctx, extquota.ControlEpoch{
			InstallationID: "inst-1", ConnectionID: "conn-1", ServerID: "srv-1", BootID: "boot-1",
			ConnectionEpoch: 1, WriterEpoch: 1, ReconcileStatus: extquota.ReconcileStatusActive, UpdatedAtMS: nowMS,
		}); err != nil {
			t.Fatalf("seed control epoch: %v", err)
		}

		// Direct EnqueuePut with "default" or "" must also be refused.
		snap := cpaext.AuthoritySnapshot{ServerID: "srv-1", BootID: "boot-1", Writable: true, IdentityPersisted: true}
		if _, _, err := worker.EnqueuePut(ctx, snap, LeasePutInput{
			TargetKind: "provider", TargetID: "p1", BindingRev: "default", Source: SourceDeepSeek,
			Reason: "r", ConstraintID: "c1", Action: AutoActionCooldown, PollIntervalSec: 60,
		}); !errors.Is(err, ErrBindingUnverified) {
			t.Fatalf("EnqueuePut(binding_rev=default) = %v, want ErrBindingUnverified", err)
		}

		cancelled, err := worker.CleanupStalePendingPuts(ctx, "srv-1", "boot-1")
		if err != nil || cancelled != 2 {
			t.Fatalf("CleanupStalePendingPuts = (%d, %v), want (2, nil)", cancelled, err)
		}
		bDef, _ := repo2.GetOutboxRecord(ctx, boxDefault.ServerID, boxDefault.BootID, boxDefault.SlotID, boxDefault.WriterEpoch, boxDefault.Revision)
		bEmp, _ := repo2.GetOutboxRecord(ctx, boxEmpty.ServerID, boxEmpty.BootID, boxEmpty.SlotID, boxEmpty.WriterEpoch, boxEmpty.Revision)
		bDel, _ := repo2.GetOutboxRecord(ctx, boxDel.ServerID, boxDel.BootID, boxDel.SlotID, boxDel.WriterEpoch, boxDel.Revision)
		bVal, _ := repo2.GetOutboxRecord(ctx, boxValid.ServerID, boxValid.BootID, boxValid.SlotID, boxValid.WriterEpoch, boxValid.Revision)
		if bDef.Status != extquota.OutboxStatusCancelled || bEmp.Status != extquota.OutboxStatusCancelled {
			t.Fatalf("expected default & empty PUTs cancelled, got default=%s empty=%s", bDef.Status, bEmp.Status)
		}
		if bDel.Status != extquota.OutboxStatusPending || bVal.Status != extquota.OutboxStatusPending {
			t.Fatalf("expected DELETE and valid PUT pending, got del=%s valid=%s", bDel.Status, bVal.Status)
		}

		acked, err := worker.FlushOutbox(ctx, "srv-1", "boot-1")
		if err != nil || acked != 2 || delSent.Load() != 1 || putSent.Load() != 1 {
			t.Fatalf("FlushOutbox after cleanup: acked=%d err=%v dels=%d puts=%d", acked, err, delSent.Load(), putSent.Load())
		}
	})
}

// TestF15_ClearAccountAndWorkspaceIDDoesNotResurrectFromExtraConfig migrates
// evidence/config_test.go and verifies explicit clearing, unknown extra_config
// key preservation, legacy DB migration read+clear, and omitted upstream headers.
func TestF15_ClearAccountAndWorkspaceIDDoesNotResurrectFromExtraConfig(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
	ctx := context.Background()

	var (
		mu              sync.Mutex
		seenUserHeaders []string
	)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			w.Header().Set(cpaext.HeaderServerID, "srv-1")
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ContractVersion: "v1",
				Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
			})
		case "/api/user/self":
			mu.Lock()
			seenUserHeaders = append(seenUserHeaders, r.Header.Get("New-Api-User"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"quota": 1000, "used_quota": 200, "unlimited_quota": false},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstreamSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", upstreamSrv.URL, "fixture", 1, upstreamSrv.Client())
	svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: upstreamSrv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})
	svc.Fetcher().testOriginOverrides = map[string]string{SourceNewAPIUser: upstreamSrv.URL}

	// 1. Save with AccountID + unknown ExtraConfig key -> both persisted.
	_, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind:      "provider",
		TargetID:        "p1",
		Source:          SourceNewAPIUser,
		Enabled:         true,
		PollIntervalSec: 60,
		AutoAction:      AutoActionNone,
		AccountID:       "fixture-id",
		ExtraConfig:     map[string]any{"quota_per_unit": "500000", "custom_flag": "keep-me"},
	}, "tab")
	if err != nil {
		t.Fatalf("SaveConfig(set): %v", err)
	}
	list, err := svc.ListConfigs(ctx)
	if err != nil || len(list) != 1 || list[0].AccountID != "fixture-id" {
		t.Fatalf("ListConfigs(after set) = (%+v, %v)", list, err)
	}

	// 2. Reproduce evidence/config_test.go exact flow: round-trip JSON keeping legacy
	// extra_config.account_id while deleting top-level account_id -> SaveConfig MUST
	// clear account_id and preserve unknown extra_config keys.
	b, _ := json.Marshal(list[0])
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	delete(obj, "account_id")
	b, _ = json.Marshal(obj)
	var payload ProviderQuotaConfig
	if err := json.Unmarshal(b, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if _, _, err := svc.SaveConfig(ctx, payload, "tab"); err != nil {
		t.Fatalf("SaveConfig(clear): %v", err)
	}

	listAfter, err := svc.ListConfigs(ctx)
	if err != nil || len(listAfter) != 1 {
		t.Fatalf("ListConfigs(after clear) = (%+v, %v)", listAfter, err)
	}
	if listAfter[0].AccountID != "" {
		t.Fatalf("cleared account_id was resurrected: %q (extra=%+v)", listAfter[0].AccountID, listAfter[0].ExtraConfig)
	}
	if _, exists := listAfter[0].ExtraConfig["account_id"]; exists {
		t.Fatalf("extra_config still contains shadow account_id: %+v", listAfter[0].ExtraConfig)
	}
	if listAfter[0].ExtraConfig["custom_flag"] != "keep-me" || listAfter[0].ExtraConfig["quota_per_unit"] != "500000" {
		t.Fatalf("unknown extra_config keys were not preserved: %+v", listAfter[0].ExtraConfig)
	}

	// 3. Verify upstream NewAPI User adapter does NOT send New-Api-User header after clearing.
	if _, err := svc.SaveSecret(ctx, "p1", SourceNewAPIUser, "", "na-token-1", "tab"); err != nil {
		t.Fatalf("SaveSecret: %v", err)
	}
	if _, err := svc.Fetcher().Fetch(ctx, "srv-1", "rev-1", listAfter[0]); err != nil {
		t.Fatalf("Fetcher.Fetch after clear: %v", err)
	}
	mu.Lock()
	if len(seenUserHeaders) != 1 || seenUserHeaders[0] != "" {
		mu.Unlock()
		t.Fatalf("expected empty New-Api-User header after clearing account_id, got %v", seenUserHeaders)
	}
	mu.Unlock()

	// 4. Legacy DB record containing extra_config.workspace_id reads into top-level WorkspaceID
	// and clears cleanly on save with workspace_id="".
	if err := repo.UpsertQuotaConfig(ctx, extquota.QuotaConfigRecord{
		ServerID: "srv-1", TargetKind: "provider", TargetID: "p-legacy-ws", Source: SourceDeepSeek,
		ScopeKey: extquota.DefaultScopeKey, Enabled: false, PollIntervalSec: 60, AutoAction: AutoActionNone,
		ExtraConfigJSON: `{"workspace_id":"legacy-ws-9","account_id":"legacy-acc-9","keep":"yes"}`,
		UpdatedAtMS:     clk.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("seed legacy row: %v", err)
	}
	legacyRows, _ := svc.ListConfigsForTarget(ctx, "provider", "p-legacy-ws")
	if len(legacyRows) != 1 || legacyRows[0].WorkspaceID != "legacy-ws-9" || legacyRows[0].AccountID != "legacy-acc-9" {
		t.Fatalf("legacy read migration failed: %+v", legacyRows)
	}
	legacyRows[0].WorkspaceID = ""
	legacyRows[0].AccountID = ""
	if _, _, err := svc.SaveConfig(ctx, legacyRows[0], "tab"); err != nil {
		t.Fatalf("SaveConfig(clear legacy): %v", err)
	}
	clearedLegacy, _ := svc.ListConfigsForTarget(ctx, "provider", "p-legacy-ws")
	if len(clearedLegacy) != 1 || clearedLegacy[0].WorkspaceID != "" || clearedLegacy[0].AccountID != "" || clearedLegacy[0].ExtraConfig["keep"] != "yes" {
		t.Fatalf("cleared legacy row mismatch: %+v", clearedLegacy)
	}
}

// TestS08_OpenDesignValidationAndStagedSecretPreservesLiveSecretOnStep2Failure
// migrates evidence/config_test.go OpenDesign validation and tests S08 staged
// secret ref semantics end-to-end.
func TestS08_OpenDesignValidationAndStagedSecretPreservesLiveSecretOnStep2Failure(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	vault, _ := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-1")
		_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
			ServerID: "srv-1", IdentityPersisted: true, BootID: "boot-1", ContractVersion: "v1",
			Capabilities: []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
		})
	}))
	defer srv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", srv.URL, "fixture", 1, srv.Client())
	svc := NewService(auth, repo, vault, ServiceOptions{HTTPClient: srv.Client(), WriterID: "cpamp-test", NowFunc: clk.Now})

	// 1. OpenDesign with blank workspace_id MUST be rejected.
	_, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind: "provider", TargetID: "p-od", Source: SourceOpenDesign,
		Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionNone,
	}, "tab")
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for OpenDesign empty workspace_id, got %v", err)
	}

	// 2. Save live secret + valid OpenDesign config.
	liveMeta, err := svc.SaveSecretWithOptions(ctx, "p-od", SourceOpenDesign, "", "cookie-live-v1", false, "tab")
	if err != nil {
		t.Fatalf("SaveSecretWithOptions(live): %v", err)
	}
	savedLive, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind: "provider", TargetID: "p-od", Source: SourceOpenDesign,
		Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionNone,
		WorkspaceID: "ws-live-1", SecretRefID: liveMeta.SecretRefID,
	}, "tab")
	if err != nil {
		t.Fatalf("SaveConfig(live): %v", err)
	}

	// 3. Stage a new secret with staged=true (empty secret_ref_id -> generates fresh sec_staged_*),
	// then fail Step 2 (e.g. invalid OpenDesign blank workspace_id).
	stagedMeta, err := svc.SaveSecretWithOptions(ctx, "p-od", SourceOpenDesign, "", "cookie-staged-v2", true, "tab")
	if err != nil {
		t.Fatalf("SaveSecretWithOptions(staged): %v", err)
	}
	if !strings.HasPrefix(stagedMeta.SecretRefID, "sec_staged_") || stagedMeta.SecretRefID == liveMeta.SecretRefID {
		t.Fatalf("expected distinct sec_staged_* ref, got staged=%q live=%q", stagedMeta.SecretRefID, liveMeta.SecretRefID)
	}

	// Step 2 fails validation.
	_, _, err = svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind: "provider", TargetID: "p-od", Source: SourceOpenDesign,
		Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionNone,
		WorkspaceID: "", SecretRefID: stagedMeta.SecretRefID,
	}, "tab")
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected Step 2 failure for blank workspace_id, got %v", err)
	}

	// Existing persisted config MUST still point to liveMeta.SecretRefID and decrypt to "cookie-live-v1"!
	rows, err := svc.ListConfigsForTarget(ctx, "provider", "p-od")
	if err != nil || len(rows) != 1 || rows[0].SecretRefID != savedLive.SecretRefID {
		t.Fatalf("live config secret_ref_id changed after failed Step 2: got %+v want %q", rows, savedLive.SecretRefID)
	}
	resolvedLive, err := vault.ResolvePlaintext(ctx, rows[0].SecretRefID, "srv-1", SourceOpenDesign)
	if err != nil || resolvedLive != "cookie-live-v1" {
		t.Fatalf("live secret was overwritten! resolved=(%q, %v), want cookie-live-v1", resolvedLive, err)
	}

	// 4. When Step 2 succeeds with valid workspace_id + stagedMeta.SecretRefID, config switches cleanly to v2.
	savedV2, _, err := svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind: "provider", TargetID: "p-od", Source: SourceOpenDesign,
		Enabled: true, PollIntervalSec: 60, AutoAction: AutoActionNone,
		WorkspaceID: "ws-live-2", SecretRefID: stagedMeta.SecretRefID,
	}, "tab")
	if err != nil || savedV2.SecretRefID != stagedMeta.SecretRefID {
		t.Fatalf("SaveConfig(v2) = (%+v, %v)", savedV2, err)
	}
	resolvedV2, err := vault.ResolvePlaintext(ctx, savedV2.SecretRefID, "srv-1", SourceOpenDesign)
	if err != nil || resolvedV2 != "cookie-staged-v2" {
		t.Fatalf("resolved v2 secret = (%q, %v), want cookie-staged-v2", resolvedV2, err)
	}
}
