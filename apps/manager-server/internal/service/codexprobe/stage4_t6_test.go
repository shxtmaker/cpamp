package codexprobe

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

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
)

func TestStage4T6_PreBudgetCapabilityAndTargetValidation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)

	var (
		diagPosts atomic.Int32
		caps      atomic.Value
		targets   atomic.Value
	)
	caps.Store([]string{cpaext.CapDiagnosticRunV1})
	targets.Store([]cpaext.RoutingTargetDTO{
		{TargetKind: "auth", TargetID: "acc-1", Provider: "codex", BindingRev: "rev-1", Available: true},
	})

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-t6")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-t6", IdentityPersisted: true, BootID: "boot-t6",
				Capabilities: caps.Load().([]string),
			})
		case r.URL.Path == cpaRoutingTargetsPath:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-t6", BootID: "boot-t6", Targets: targets.Load().([]cpaext.RoutingTargetDTO),
			})
		case r.URL.Path == cpaDiagnosticRunsPath:
			diagPosts.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	store := newMemoryCodexStore()
	_ = store.SaveProbePolicy(ctx, codexcontract.ProbePolicyConfig{
		ServerID: "srv-t6", Action: codexcontract.ProbeActionDeprioritize,
		HourlyBudgetPerTarget: 5, DefaultModel: "gpt-6.3-astra", LeaseDurationSec: 300,
	})
	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).
		WithWritePolicy(cpaext.AllGuardedWritePolicy())
	svc := New(auth, store, nil, Options{NowFunc: func() time.Time { return now }})

	// 1. Missing diagnostic_binding_v1 -> rejected, zero budget consumed.
	if _, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1", BindingRev: "rev-1"},
	}, "tab"); err == nil {
		t.Fatal("expected error when diagnostic_binding_v1 is missing")
	}

	// 2. Has diagnostic_binding_v1 but automated policy lacks lease_guard_v1 -> rejected, zero budget.
	caps.Store([]string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1, cpaext.CapRuntimeLeaseV1})
	if _, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1", BindingRev: "rev-1"},
	}, "tab"); err == nil {
		t.Fatal("expected error when lease_guard_v1 is missing for automated probe policy")
	}

	// 3. Full caps, but ambiguous targets -> rejected, zero budget.
	caps.Store([]string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1})
	targets.Store([]cpaext.RoutingTargetDTO{
		{TargetKind: "auth", TargetID: "acc-1", Provider: "codex", BindingRev: "rev-1", Available: true},
		{TargetKind: "auth", TargetID: "acc-1", Provider: "codex", BindingRev: "rev-2", Available: true},
	})
	if _, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1", BindingRev: "rev-1"},
	}, "tab"); !errors.Is(err, ErrAmbiguousTarget) {
		t.Fatalf("expected ErrAmbiguousTarget, got %v", err)
	}

	// 4. BindingRev mismatch -> rejected, zero budget.
	targets.Store([]cpaext.RoutingTargetDTO{
		{TargetKind: "auth", TargetID: "acc-1", Provider: "codex", BindingRev: "rev-2", Available: true},
	})
	if _, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1", BindingRev: "rev-1"},
	}, "tab"); !errors.Is(err, ErrBindingDrift) {
		t.Fatalf("expected ErrBindingDrift, got %v", err)
	}

	if diagPosts.Load() != 0 {
		t.Fatalf("expected 0 diagnostic POSTs, got %d", diagPosts.Load())
	}
	b, _, _ := store.GetTaskBudget(ctx, "srv-t6", TaskKindProbeText, "acc-1", formatHourBucket(now))
	if b.UsedCount != 0 {
		t.Fatalf("expected 0 text budget consumed, got %d", b.UsedCount)
	}
}

func TestStage4T6_MidFlightDriftQuarantinesAndSkipsAudio(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 14, 15, 0, 0, time.UTC)

	var (
		mu         sync.Mutex
		currentRev = "rev-1"
		diagKinds  []string
		leasePuts  atomic.Int32
	)
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-drift")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-drift", IdentityPersisted: true, BootID: "boot-drift",
				Capabilities: []string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
		case r.URL.Path == cpaRoutingTargetsPath:
			mu.Lock()
			rev := currentRev
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-drift", BootID: "boot-drift",
				Targets: []cpaext.RoutingTargetDTO{
					{TargetKind: "auth", TargetID: "acc-d", Provider: "codex", BindingRev: rev, Available: true},
				},
			})
		case r.URL.Path == cpaDiagnosticRunsPath && r.Method == http.MethodPost:
			var req cpaext.DiagnosticRunRequestDTO
			_ = json.NewEncoder(w).Encode(func() cpaext.DiagnosticRunResponseDTO {
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				diagKinds = append(diagKinds, req.Kind)
				// Mutate live binding_rev right after text step returns!
				if req.Kind == cpaext.DiagnosticKindProbeText {
					currentRev = "rev-2"
				}
				mu.Unlock()
				badTopP := 0.2
				return cpaext.DiagnosticRunResponseDTO{
					ID: "diag-txt", RunID: req.RunID, StepID: req.StepID,
					BootID: "boot-drift", BindingRev: "rev-1", Model: req.Model,
					Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200,
					Observation: &cpaext.ResponseObservationDTO{ResponseTopP: &badTopP},
				}
			}())
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesPath):
			leasePuts.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	store := newMemoryCodexStore()
	_ = store.SaveProbePolicy(ctx, codexcontract.ProbePolicyConfig{
		ServerID: "srv-drift", Action: codexcontract.ProbeActionDeprioritize,
		HourlyBudgetPerTarget: 5, DefaultModel: "gpt-6.3-astra", AudioCapableModels: []string{"gpt-6.3-astra"},
		LeaseDurationSec: 300,
	})
	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).
		WithWritePolicy(cpaext.AllGuardedWritePolicy())
	_, outbox := newWave1LeaseFixture(t, auth, func() time.Time { return now })
	svc := New(auth, store, outbox, Options{NowFunc: func() time.Time { return now }})

	run, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-d", BindingRev: "rev-1", Model: "gpt-6.3-astra"},
	}, "tab")
	if err != nil {
		t.Fatalf("RunSingleProbe: %v", err)
	}
	if run.AudioStepStatus != codexcontract.AudioStatusSkipped {
		t.Fatalf("expected audio skipped on mid-flight binding drift, got %q", run.AudioStepStatus)
	}
	if run.Verdict != codexcontract.ProbeVerdictUnknown {
		t.Fatalf("expected quarantined unknown verdict on identity drift, got %q", run.Verdict)
	}
	if leasePuts.Load() != 0 {
		t.Fatalf("expected 0 lease PUTs on identity drift, got %d", leasePuts.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(diagKinds) != 1 || diagKinds[0] != cpaext.DiagnosticKindProbeText {
		t.Fatalf("expected only text step dispatched, got %v", diagKinds)
	}
	audioBudget, _, _ := store.GetTaskBudget(ctx, "srv-drift", TaskKindProbeAudio, "acc-d", formatHourBucket(now))
	if audioBudget.UsedCount != 0 {
		t.Fatalf("expected 0 audio budget consumed after drift, got %d", audioBudget.UsedCount)
	}
}

func TestStage4T6_HTTP202ResumeZeroDuplicateBudget(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 14, 30, 0, 0, time.UTC)

	const remoteID = "probe-remote-202"
	var (
		diagPosts atomic.Int32
		diagGets  atomic.Int32
		ready     atomic.Bool
	)
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-202")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-202", IdentityPersisted: true, BootID: "boot-202",
				Capabilities: []string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1},
			})
		case r.URL.Path == cpaRoutingTargetsPath:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-202", BootID: "boot-202",
				Targets: []cpaext.RoutingTargetDTO{
					{TargetKind: "auth", TargetID: "acc-p", Provider: "codex", BindingRev: "rev-p", Available: true},
				},
			})
		case r.URL.Path == cpaDiagnosticRunsPath && r.Method == http.MethodPost:
			diagPosts.Add(1)
			var req cpaext.DiagnosticRunRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID: remoteID, RunID: req.RunID, StepID: req.StepID,
				BootID: "boot-202", BindingRev: "rev-p", Model: req.Model,
				Status: cpaext.DiagnosticStatusPending,
			})
		case r.URL.Path == cpaDiagnosticRunsPath+"/"+remoteID && r.Method == http.MethodGet:
			diagGets.Add(1)
			if !ready.Load() {
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
					ID: remoteID, BootID: "boot-202", BindingRev: "rev-p", Model: "gpt-6.3-astra",
					Status: cpaext.DiagnosticStatusPending,
				})
				return
			}
			topP := 1.0
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID: remoteID, BootID: "boot-202", BindingRev: "rev-p", Model: "gpt-6.3-astra",
				Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200,
				Observation: &cpaext.ResponseObservationDTO{ResponseTopP: &topP},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	store := newMemoryCodexStore()
	_ = store.SaveProbePolicy(ctx, codexcontract.ProbePolicyConfig{
		ServerID: "srv-202", Action: codexcontract.ProbeActionAlertOnly,
		HourlyBudgetPerTarget: 5, DefaultModel: "gpt-6.3-astra", AudioCapableModels: []string{},
		LeaseDurationSec: 300,
	})
	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).
		WithWritePolicy(cpaext.AllGuardedWritePolicy())
	noSleep := func(context.Context, time.Duration) error { return nil }
	svc1 := New(auth, store, nil, Options{
		NowFunc: func() time.Time { return now }, Sleep: noSleep,
		DiagnosticPollInterval: time.Millisecond, DiagnosticPollMaxAttempts: 1,
	})
	run1, err := svc1.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-p", BindingRev: "rev-p", Model: "gpt-6.3-astra"},
	}, "tab")
	if err == nil || run1.Status != RunStatusRunning {
		t.Fatalf("expected running run + timeout err, got status=%q err=%v", run1.Status, err)
	}

	// Simulate restart: new Service instance resumes original remote ID with ZERO new POST/budget.
	ready.Store(true)
	svc2 := New(auth, store, nil, Options{
		NowFunc: func() time.Time { return now }, Sleep: noSleep,
		DiagnosticPollInterval: time.Millisecond, DiagnosticPollMaxAttempts: 3,
	})
	resumed, err := svc2.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-p", BindingRev: "rev-p", Model: "gpt-6.3-astra"},
	}, "tab")
	if err != nil {
		t.Fatalf("resume via RunSingleProbe failed: %v", err)
	}
	if resumed.RunID != run1.RunID || resumed.Status != RunStatusCompleted || resumed.Verdict != codexcontract.ProbeVerdictNormal {
		t.Fatalf("unexpected resumed run: %+v (want run_id=%q completed/normal)", resumed, run1.RunID)
	}
	if diagPosts.Load() != 1 {
		t.Fatalf("expected exactly 1 diagnostic POST across restart, got %d", diagPosts.Load())
	}
	b, _, _ := store.GetTaskBudget(ctx, "srv-202", TaskKindProbeText, "acc-p", formatHourBucket(now))
	if b.UsedCount != 1 {
		t.Fatalf("expected budget UsedCount=1, got %d", b.UsedCount)
	}
}

func TestStage4T6_ExactEightTupleRecoveryAndZeroHistoryFallback(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)

	var (
		mu             sync.Mutex
		remoteSlots    []cpaext.RuntimeOverrideSlotDTO
		deleteRequests []http.Header
		deletePaths    []string
	)
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-rec")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID: "srv-rec", IdentityPersisted: true, BootID: "boot-rec",
				Capabilities: []string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
			})
		case r.URL.Path == cpaRoutingTargetsPath:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-rec", BootID: "boot-rec",
				Targets: []cpaext.RoutingTargetDTO{
					{TargetKind: "provider", TargetID: "prov-1", Provider: "openai", BindingRev: "rev-1", Available: true},
				},
			})
		case r.URL.Path == cpaDiagnosticRunsPath && r.Method == http.MethodPost:
			var req cpaext.DiagnosticRunRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			topP := 1.0
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID: "diag-ok", RunID: req.RunID, StepID: req.StepID,
				BootID: "boot-rec", BindingRev: "rev-1", Model: req.Model,
				Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200,
				Observation: &cpaext.ResponseObservationDTO{ResponseTopP: &topP},
			})
		case r.URL.Path == "/v8/management/extensions/writer/claim":
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID: "srv-rec", BootID: "boot-rec", WriterID: "cpamp-codex-probe-test",
				WriterEpoch: 7, ExpiresAtMS: now.Add(time.Hour).UnixMilli(),
			})
		case r.URL.Path == cpaRuntimeOverridesPath && r.Method == http.MethodGet:
			mu.Lock()
			list := append([]cpaext.RuntimeOverrideSlotDTO(nil), remoteSlots...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideListResponseDTO{
				ServerID: "srv-rec", BootID: "boot-rec", Slots: list,
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesPath+"/") && r.Method == http.MethodDelete:
			mu.Lock()
			deletePaths = append(deletePaths, r.URL.Path)
			deleteRequests = append(deleteRequests, r.Header.Clone())
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
				SlotID: strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesPath+"/"),
				Active: false, Status: "revoked", Revision: 11,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	store := newMemoryCodexStore()
	_ = store.SaveProbePolicy(ctx, codexcontract.ProbePolicyConfig{
		ServerID: "srv-rec", Action: codexcontract.ProbeActionDeprioritize,
		HourlyBudgetPerTarget: 10, DefaultModel: "gpt-5.4", AudioCapableModels: []string{},
		LeaseDurationSec: 300,
	})
	// Seed a prior history row so we prove recovery NEVER falls back to history when no unique remote slot matches!
	_ = store.UpsertProbeRun(ctx, codexcontract.ProbeRunRecord{
		RunID: "hist-1", ServerID: "srv-rec", TargetKind: "provider", TargetID: "prov-1",
		BindingRev: "rev-1", Model: "gpt-5.4", ActionTaken: ActionTakenDeprioritize,
		Verdict:     codexcontract.ProbeVerdictConfirmedDegraded,
		StartedAtMS: now.Add(-5 * time.Minute).UnixMilli(), FinishedAtMS: now.Add(-5 * time.Minute).UnixMilli(),
		UpdatedAtMS: now.Add(-5 * time.Minute).UnixMilli(),
	})

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "secret", 1, cpaSrv.Client()).
		WithWritePolicy(cpaext.AllGuardedWritePolicy())
	_, outbox := newWave1LeaseFixture(t, auth, func() time.Time { return now })
	svc := New(auth, store, outbox, Options{NowFunc: func() time.Time { return now }})

	otherModelSlotID := providerquota.ComputeSlotID("srv-rec", "provider", "prov-1", "rev-1", "gpt-6.3-astra", LeaseSourceCodexDegradation, LeaseReasonDegradationConfirm, LeaseConstraintDegradation)
	wrongRevSlotID := providerquota.ComputeSlotID("srv-rec", "provider", "prov-1", "rev-9", "gpt-5.4", LeaseSourceCodexDegradation, LeaseReasonDegradationConfirm, LeaseConstraintDegradation)
	exactSlotID := providerquota.ComputeSlotID("srv-rec", "provider", "prov-1", "rev-1", "gpt-5.4", LeaseSourceCodexDegradation, LeaseReasonDegradationConfirm, LeaseConstraintDegradation)

	// Case A: Only mismatched model / binding_rev slots exist -> ZERO DELETE (never falls back to history or first row!).
	mu.Lock()
	remoteSlots = []cpaext.RuntimeOverrideSlotDTO{
		{SlotID: otherModelSlotID, ServerID: "srv-rec", BootID: "boot-rec", TargetKind: "provider", TargetID: "prov-1", BindingRev: "rev-1", ModelScope: "gpt-6.3-astra", Source: LeaseSourceCodexDegradation, Reason: LeaseReasonDegradationConfirm, ConstraintID: LeaseConstraintDegradation, Active: true, Status: "active", Revision: 5},
		{SlotID: wrongRevSlotID, ServerID: "srv-rec", BootID: "boot-rec", TargetKind: "provider", TargetID: "prov-1", BindingRev: "rev-9", ModelScope: "gpt-5.4", Source: LeaseSourceCodexDegradation, Reason: LeaseReasonDegradationConfirm, ConstraintID: LeaseConstraintDegradation, Active: true, Status: "active", Revision: 6},
	}
	mu.Unlock()
	runA, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "provider", TargetID: "prov-1", BindingRev: "rev-1", Model: "gpt-5.4"},
	}, "tab")
	if err != nil {
		t.Fatalf("Case A RunSingleProbe: %v", err)
	}
	if len(deleteRequests) != 0 || runA.ActionTaken == ActionTakenLeaseRevoked {
		t.Fatalf("Case A expected 0 DELETEs on mismatched slots, got %d action=%q", len(deleteRequests), runA.ActionTaken)
	}

	// Case B: Exact unique 8-tuple match exists with Revision=10 -> emits DELETE with X-CPA-Expected-Slot-Revision: 10!
	mu.Lock()
	remoteSlots = append(remoteSlots, cpaext.RuntimeOverrideSlotDTO{
		SlotID: exactSlotID, ServerID: "srv-rec", BootID: "boot-rec",
		TargetKind: "provider", TargetID: "prov-1", BindingRev: "rev-1", ModelScope: "gpt-5.4",
		Source: LeaseSourceCodexDegradation, Reason: LeaseReasonDegradationConfirm, ConstraintID: LeaseConstraintDegradation,
		Action: providerquota.AutoActionDeprioritize, Active: true, Status: "active", Revision: 10, WriterEpoch: 7,
	})
	mu.Unlock()
	runB, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "provider", TargetID: "prov-1", BindingRev: "rev-1", Model: "gpt-5.4"},
	}, "tab")
	if err != nil {
		t.Fatalf("Case B RunSingleProbe: %v", err)
	}
	if runB.ActionTaken != ActionTakenLeaseRevoked {
		t.Fatalf("Case B expected lease_revoked, got action=%q detail=%s", runB.ActionTaken, runB.DetailJSON)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deleteRequests) != 1 {
		t.Fatalf("Case B expected exactly 1 DELETE, got %d", len(deleteRequests))
	}
	if !strings.HasSuffix(deletePaths[0], "/"+exactSlotID) {
		t.Fatalf("Case B deleted wrong slot %q, want %q", deletePaths[0], exactSlotID)
	}
	hdr := deleteRequests[0]
	if got := hdr.Get(cpaext.HeaderExpectedSlotRevision); got != "10" {
		t.Fatalf("expected X-CPA-Expected-Slot-Revision=10, got %q (all=%v)", got, hdr)
	}
	if got := hdr.Get(cpaext.HeaderGuard); got != cpaext.HeaderGuardStrict {
		t.Fatalf("expected X-CPA-Guard=1, got %q", got)
	}
	if got := hdr.Get(cpaext.HeaderServerID); got != "srv-rec" {
		t.Fatalf("expected X-CPA-SERVER-ID=srv-rec, got %q", got)
	}
	if got := hdr.Get(cpaext.BootIDHeader); got != "boot-rec" {
		t.Fatalf("expected X-CPA-Boot-ID=boot-rec, got %q", got)
	}
}
