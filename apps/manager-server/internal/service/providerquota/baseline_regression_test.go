package providerquota

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

// TestBaselineRepro_V09_FencePolicyRevRollback verifies V09 (concurrent policy_rev
// never rolls back when FenceAndDisable executes via BeginPolicyChange + CompleteFence).
func TestBaselineRepro_V09_FencePolicyRevRollback(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			repo := openMigratedRepo(t)
			ctx := context.Background()
			tick := newFakeClock().Now().UnixMilli()
			bump := func() (uint64, error) {
				return repo.BumpPolicyRev(ctx, "i", "c", "srv", "boot", 1, tick)
			}
			before, err := bump()
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.UpsertControlEpoch(ctx, extquota.ControlEpoch{
				InstallationID: "i", ConnectionID: "c", ServerID: "srv", BootID: "boot",
				ConnectionEpoch: 1, PolicyRev: before, WriterEpoch: 1,
				ReconcileStatus: extquota.ReconcileStatusActive, UpdatedAtMS: tick,
			}); err != nil {
				t.Fatal(err)
			}
			concurrent := make(chan uint64, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != cpaWriterFencePath {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				rev, bumpErr := bump()
				if bumpErr != nil {
					t.Error(bumpErr)
				}
				concurrent <- rev
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"server_id":"srv","boot_id":"boot","fenced_epoch":2}`))
			}))
			defer srv.Close()

			auth := cpaext.NewStaticManagedAuthority("i", "c", srv.URL, "test-only", 1, srv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
			worker := NewLeaseOutboxWorker(auth, repo, "test-writer")
			result, err := worker.FenceAndDisable(ctx, cpaext.AuthoritySnapshot{
				InstallationID:  "i",
				ConnectionID:    "c",
				ServerID:        "srv",
				BootID:          "boot",
				ConnectionEpoch: 1,
			}, FenceRequest{RevokeAll: true})
			if err != nil {
				t.Fatal(err)
			}
			after, err := repo.GetControlEpoch(ctx, "i", "c")
			if err != nil {
				t.Fatal(err)
			}
			select {
			case observed := <-concurrent:
				t.Logf("status=%s before=%d concurrent=%d persisted=%d", result.Status, before, observed, after.PolicyRev)
				if after.PolicyRev < observed {
					t.Error("policy_rev rolled back")
				}
			default:
				t.Fatal("mock did not receive fence")
			}
		})
	}
}

// TestBaselineRepro_V14_DuplicateSampleRenewal verifies V14 (duplicate exhausted
// sample with identical ObservedAtUnixMS never qualifies for lease renewal at TTL/2
// through the unified ScanDueLeaseRenewals -> RefreshTarget pipeline).
func TestBaselineRepro_V14_DuplicateSampleRenewal(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	vault, err := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewSecretVault: %v", err)
	}

	var (
		mu             sync.Mutex
		frozenAt       int64
		nextBalance    = "10.00"
		nextComplete   = true
		nextInnerCode  = http.StatusOK
		putCalls       []cpaext.RuntimeOverridePutRequestDTO
		putBootHeaders []string
	)

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-1")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-1",
				IdentityPersisted: true,
				BootID:            "boot-1",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
			})
		case r.URL.Path == cpaWriterClaimPath:
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID:    "srv-1",
				BootID:      "boot-1",
				WriterID:    "cpamp-test",
				WriterEpoch: 7,
				TTLSeconds:  300,
				ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
			})
		case r.URL.Path == cpaQuotaReadPath:
			mu.Lock()
			bal := nextBalance
			comp := nextComplete
			code := nextInnerCode
			observed := frozenAt
			if observed == 0 {
				observed = clk.Now().UnixMilli()
			}
			mu.Unlock()
			rem := bal
			_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
				JobID:            "q-1",
				Status:           "ok",
				ServerID:         "srv-1",
				BootID:           "boot-1",
				Source:           SourceDeepSeek,
				TargetKind:       "provider",
				TargetID:         "p-ds",
				BindingRev:       "rev-1",
				InnerHTTPStatus:  code,
				ObservedAtUnixMS: observed,
				Complete:         comp,
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem, Status: MetricStatusNormal},
				},
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"):
			if r.Method == http.MethodPut {
				var req cpaext.RuntimeOverridePutRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				putCalls = append(putCalls, req)
				putBootHeaders = append(putBootHeaders, r.Header.Get(cpaext.BootIDHeader))
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
					SlotID:          strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"),
					ServerID:        "srv-1",
					BootID:          "boot-1",
					Active:          true,
					TTLSeconds:      req.TTLSeconds,
					ExpiresAtUnixMS: clk.Now().UnixMilli() + int64(req.TTLSeconds)*1000,
				})
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	svc := NewService(auth, repo, vault, ServiceOptions{
		HTTPClient: cpaSrv.Client(),
		WriterID:   "cpamp-test",
		NowFunc:    clk.Now,
	})
	ctx := context.Background()

	_, _, err = svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind:      "provider",
		TargetID:        "p-ds",
		Source:          SourceDeepSeek,
		Enabled:         true,
		PollIntervalSec: 60,
		AutoAction:      AutoActionCooldown,
		Threshold: &ThresholdConfig{
			MinRemaining:       "0",
			RecoveryRemaining:  "5.00",
			ConsecutiveSamples: 2,
		},
	}, "tab-1")
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	// Sample 0: healthy balance.
	snap0, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})
	if err != nil || snap0.Status != SnapshotStatusOK || snap0.Stale {
		t.Fatalf("sample 0 failed: snap=%+v err=%v", snap0, err)
	}

	// Sample 1: first exhausted observation.
	clk.Advance(10 * time.Second)
	mu.Lock()
	nextBalance = "0.00"
	mu.Unlock()
	if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
		t.Fatalf("sample 1: %v", err)
	}

	// Incomplete sample resets consecutive count.
	clk.Advance(10 * time.Second)
	mu.Lock()
	nextComplete = false
	mu.Unlock()
	if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
		t.Fatalf("incomplete sample: %v", err)
	}

	// Two consecutive complete exhausted samples trigger initial rev=1 PUT.
	clk.Advance(10 * time.Second)
	mu.Lock()
	nextComplete = true
	nextBalance = "0.00"
	mu.Unlock()
	_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})

	clk.Advance(10 * time.Second)
	_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})

	mu.Lock()
	if len(putCalls) != 1 || putCalls[0].Revision != 1 || putCalls[0].TTLSeconds <= 0 || putCalls[0].TTLSeconds > MaxLeaseTTLSeconds || putBootHeaders[0] != "boot-1" {
		mu.Unlock()
		t.Fatalf("expected 1 PUT with rev=1, ttl<=900, boot header=boot-1; got calls=%+v headers=%+v", putCalls, putBootHeaders)
	}
	ttlIssued := putCalls[0].TTLSeconds
	frozenAt = clk.Now().UnixMilli()
	mu.Unlock()

	// Advance past TTL/2 without a fresher sample; renewal must not fire.
	clk.Advance(time.Duration(ttlIssued/2+5) * time.Second)
	authSnap, _ := auth.Snapshot(ctx)
	renewed, err := svc.ScanDueLeaseRenewals(ctx, authSnap)
	if err != nil || renewed != 0 {
		t.Fatalf("must NOT renew lease at TTL/2 without fresher evidence, got renewed=%d err=%v", renewed, err)
	}

	// Advance 5s more (70s after rev=1) and replay the exact same ObservedAtUnixMS.
	clk.Advance(5 * time.Second)
	before, err := repo.GetQuotaSnapshot(ctx, "srv-1", "provider", "p-ds", "rev-1", SourceDeepSeek, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
		t.Fatal(err)
	}
	after, err := repo.GetQuotaSnapshot(ctx, "srv-1", "provider", "p-ds", "rev-1", SourceDeepSeek, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	renewed, err = svc.ScanDueLeaseRenewals(ctx, authSnap)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("observed=%d success=%d->%d sequence=%d->%d renewed=%d", frozenAt, before.LastSuccessAtMS, after.LastSuccessAtMS, before.ObservationSeq, after.ObservationSeq, renewed)
	if renewed != 0 {
		t.Error("duplicate observation qualified for renewal")
	}
	mu.Lock()
	putCount := len(putCalls)
	mu.Unlock()
	if putCount != 1 {
		t.Errorf("expected exactly 1 PUT (no renewal on duplicate sample), got %d", putCount)
	}
}

type baselinePostReadSnapshotFailureAuthority struct {
	cpaext.GatewayExtensionAuthority
	mu          sync.Mutex
	armed       bool
	unavailable bool
	failed      bool
}

func (a *baselinePostReadSnapshotFailureAuthority) Snapshot(ctx context.Context) (cpaext.AuthoritySnapshot, error) {
	a.mu.Lock()
	unavail := a.unavailable
	if unavail {
		a.failed = true
	}
	a.mu.Unlock()
	if unavail {
		return cpaext.AuthoritySnapshot{}, errors.New("simulated post-read snapshot timeout")
	}
	return a.GatewayExtensionAuthority.Snapshot(ctx)
}

func (a *baselinePostReadSnapshotFailureAuthority) Do(ctx context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
	resp, err := a.GatewayExtensionAuthority.Do(ctx, req)
	if err == nil && req.Path == cpaQuotaReadPath {
		a.mu.Lock()
		if a.armed {
			a.unavailable = true
		}
		a.mu.Unlock()
	}
	return resp, err
}

// TestBaselineRepro_V18_PostReadSnapshotFailureZeroPUT verifies V18 (when the
// post-read authority Snapshot fails after quota read, RefreshTarget exits the
// lease mutation branch with 0 window progression, 0 outbox enqueue, and 0 PUTs).
// Faithful in-repo conversion of baseline/recheck.ps1; Stage 2 fix enabled by default.
func TestBaselineRepro_V18_PostReadSnapshotFailureZeroPUT(t *testing.T) {
	clk := newFakeClock()
	repo := openMigratedRepo(t)
	vault, err := NewSecretVault(repo, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewSecretVault: %v", err)
	}

	var (
		mu            sync.Mutex
		nextBalance   = "10.00"
		nextComplete  = true
		nextInnerCode = http.StatusOK
		putCalls      []cpaext.RuntimeOverridePutRequestDTO
	)

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-1")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-1",
				IdentityPersisted: true,
				BootID:            "boot-1",
				ContractVersion:   "v1",
				Capabilities:      []string{cpaext.CapQuotaReadV1, cpaext.CapRuntimeLeaseV1},
			})
		case r.URL.Path == cpaWriterClaimPath:
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID:    "srv-1",
				BootID:      "boot-1",
				WriterID:    "cpamp-test",
				WriterEpoch: 7,
				TTLSeconds:  300,
				ExpiresAtMS: clk.Now().UnixMilli() + 300_000,
			})
		case r.URL.Path == cpaQuotaReadPath:
			mu.Lock()
			bal := nextBalance
			comp := nextComplete
			code := nextInnerCode
			mu.Unlock()
			rem := bal
			_ = json.NewEncoder(w).Encode(cpaext.QuotaReadResponseDTO{
				JobID:            "q-1",
				Status:           "ok",
				ServerID:         "srv-1",
				BootID:           "boot-1",
				Source:           SourceDeepSeek,
				TargetKind:       "provider",
				TargetID:         "p-ds",
				BindingRev:       "rev-1",
				InnerHTTPStatus:  code,
				ObservedAtUnixMS: clk.Now().UnixMilli(),
				Complete:         comp,
				Metrics: []cpaext.QuotaMetricDTO{
					{Key: "balance.CNY", Kind: KindBalance, Pool: PoolShared, Currency: "CNY", Unit: "CNY", Remaining: &rem, Status: MetricStatusNormal},
				},
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"):
			switch r.Method {
			case http.MethodPut:
				var req cpaext.RuntimeOverridePutRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				putCalls = append(putCalls, req)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
					SlotID:          strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesBasePath+"/"),
					ServerID:        "srv-1",
					BootID:          "boot-1",
					Active:          true,
					TTLSeconds:      req.TTLSeconds,
					ExpiresAtUnixMS: clk.Now().UnixMilli() + int64(req.TTLSeconds)*1000,
				})
			case http.MethodDelete:
				_, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusNoContent)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	baseAuth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	testAuth := &baselinePostReadSnapshotFailureAuthority{GatewayExtensionAuthority: baseAuth}
	svc := NewService(testAuth, repo, vault, ServiceOptions{
		HTTPClient: cpaSrv.Client(),
		WriterID:   "cpamp-test",
		NowFunc:    clk.Now,
	})
	ctx := context.Background()

	_, _, err = svc.SaveConfig(ctx, ProviderQuotaConfig{
		TargetKind:      "provider",
		TargetID:        "p-ds",
		Source:          SourceDeepSeek,
		Enabled:         true,
		PollIntervalSec: 60,
		AutoAction:      AutoActionCooldown,
		Threshold: &ThresholdConfig{
			MinRemaining:       "0",
			RecoveryRemaining:  "5.00",
			ConsecutiveSamples: 2,
		},
	}, "tab-1")
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	// Sample 0: healthy balance.
	if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
		t.Fatalf("sample 0: %v", err)
	}

	// Sample 1: first exhausted observation.
	clk.Advance(10 * time.Second)
	mu.Lock()
	nextBalance = "0.00"
	mu.Unlock()
	if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
		t.Fatalf("sample 1: %v", err)
	}

	// Incomplete sample resets consecutive count.
	clk.Advance(10 * time.Second)
	mu.Lock()
	nextComplete = false
	mu.Unlock()
	if _, err := svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true}); err != nil {
		t.Fatalf("incomplete sample: %v", err)
	}

	// First post-reset exhausted sample (no lease yet).
	clk.Advance(10 * time.Second)
	mu.Lock()
	nextComplete = true
	nextBalance = "0.00"
	mu.Unlock()
	_, _ = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})

	// Second post-reset exhausted sample: arm post-read Snapshot() failure.
	clk.Advance(10 * time.Second)
	testAuth.mu.Lock()
	testAuth.armed = true
	testAuth.mu.Unlock()
	_, err = svc.RefreshTarget(ctx, RefreshRequest{TargetKind: "provider", TargetID: "p-ds", BindingRev: "rev-1", Source: SourceDeepSeek, BypassThrottle: true})

	testAuth.mu.Lock()
	snapshotFailed := testAuth.failed
	testAuth.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	t.Logf("snapshot_failed=%t refresh_error=%v PUT=%d", snapshotFailed, err, len(putCalls))
	if !snapshotFailed {
		t.Fatal("fixture did not exercise second snapshot")
	}
	if len(putCalls) != 0 {
		t.Error("lease issued without post-read confirmation")
	}
}
