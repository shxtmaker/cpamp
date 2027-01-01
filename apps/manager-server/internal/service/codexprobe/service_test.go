package codexprobe

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
	_ "modernc.org/sqlite"
)

// memoryCodexStore 为线程安全的内存 codexcontract.Store 实现，用于并发 -race 单测。
type memoryCodexStore struct {
	mu          sync.Mutex
	schemaReady bool
	policies    map[string]codexcontract.ProbePolicyConfig
	budgets     map[string]codexcontract.TaskBudgetRecord
	steps       map[string]codexcontract.TaskStepRecord
	runs        map[string]codexcontract.ProbeRunRecord
	obs         []codexcontract.ResponseObservationRecord
	coverages   map[string]codexcontract.CoverageWindowRecord
	audits      []codexcontract.AuditEventRecord
}

func newMemoryCodexStore() *memoryCodexStore {
	return &memoryCodexStore{
		schemaReady: true,
		policies:    make(map[string]codexcontract.ProbePolicyConfig),
		budgets:     make(map[string]codexcontract.TaskBudgetRecord),
		steps:       make(map[string]codexcontract.TaskStepRecord),
		runs:        make(map[string]codexcontract.ProbeRunRecord),
		coverages:   make(map[string]codexcontract.CoverageWindowRecord),
	}
}

func (m *memoryCodexStore) IsSchemaReady(context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.schemaReady, nil
}

func (m *memoryCodexStore) RecordResponseObservation(_ context.Context, obs codexcontract.ResponseObservationRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.obs = append(m.obs, obs)
	return nil
}

func (m *memoryCodexStore) RecordTaskCostItem(context.Context, codexcontract.TaskCostItemRecord) error {
	return nil
}

func (m *memoryCodexStore) GetActivationSettings(context.Context, string) (codexcontract.ActivationSettings, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return codexcontract.ActivationSettings{}, !m.schemaReady, nil
}

func (m *memoryCodexStore) SaveActivationSettings(context.Context, codexcontract.ActivationSettings) error {
	return nil
}

func (m *memoryCodexStore) GetProbePolicy(_ context.Context, serverID string) (codexcontract.ProbePolicyConfig, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.schemaReady {
		return codexcontract.ProbePolicyConfig{}, true, nil
	}
	return m.policies[serverID], false, nil
}

func (m *memoryCodexStore) SaveProbePolicy(_ context.Context, policy codexcontract.ProbePolicyConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.policies[policy.ServerID] = policy
	return nil
}

func (m *memoryCodexStore) ListAccountPolicies(context.Context, string) ([]codexcontract.AccountPolicy, bool, error) {
	return nil, false, nil
}

func (m *memoryCodexStore) GetAccountPolicy(context.Context, string, string) (codexcontract.AccountPolicy, bool, error) {
	return codexcontract.AccountPolicy{}, false, nil
}

func (m *memoryCodexStore) UpsertAccountPolicy(context.Context, codexcontract.AccountPolicy) error {
	return nil
}

func (m *memoryCodexStore) UpdateAccountConfirmedAnchor(context.Context, string, string, string, int64, int64) error {
	return nil
}

func (m *memoryCodexStore) ClaimActivationDispatch(context.Context, codexcontract.ClaimActivationDispatchInput) (codexcontract.ClaimActivationDispatchResult, error) {
	return codexcontract.ClaimActivationDispatchResult{}, nil
}

func (m *memoryCodexStore) UpdateActivationLog(context.Context, codexcontract.ActivationLog) error {
	return nil
}

func (m *memoryCodexStore) InsertActivationSkipLog(context.Context, codexcontract.ActivationLog) error {
	return nil
}

func (m *memoryCodexStore) ListActivationLogs(context.Context, string, string, int) ([]codexcontract.ActivationLog, bool, error) {
	return nil, false, nil
}

func (m *memoryCodexStore) FindLatestConfirmedResetAtMS(context.Context, string, string) (int64, bool, error) {
	return 0, false, nil
}

func (m *memoryCodexStore) ListUncertainActivationLogs(context.Context, string, int) ([]codexcontract.ActivationLog, bool, error) {
	return nil, false, nil
}

func budgetMapKey(serverID, taskKind, targetID, bucketKey string) string {
	return serverID + "|" + taskKind + "|" + targetID + "|" + bucketKey
}

func (m *memoryCodexStore) GetTaskBudget(_ context.Context, serverID, taskKind, targetID, bucketKey string) (codexcontract.TaskBudgetRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.schemaReady {
		return codexcontract.TaskBudgetRecord{}, true, nil
	}
	return m.budgets[budgetMapKey(serverID, taskKind, targetID, bucketKey)], false, nil
}

func (m *memoryCodexStore) ReserveTaskBudget(_ context.Context, serverID, taskKind, targetID, bucketKey string, limit int, nowMS int64) (bool, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := budgetMapKey(serverID, taskKind, targetID, bucketKey)
	rec := m.budgets[key]
	if rec.UsedCount >= limit {
		return false, rec.UsedCount, nil
	}
	rec.ServerID = serverID
	rec.TaskKind = taskKind
	rec.TargetID = targetID
	rec.BucketKey = bucketKey
	rec.UsedCount++
	rec.LimitCount = limit
	rec.UpdatedAtMS = nowMS
	m.budgets[key] = rec
	return true, rec.UsedCount, nil
}

func (m *memoryCodexStore) UpsertTaskStep(_ context.Context, step codexcontract.TaskStepRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.steps[step.ServerID+"|"+step.RunID+"|"+step.StepID] = step
	return nil
}

func (m *memoryCodexStore) GetTaskStep(_ context.Context, serverID, runID, stepID string) (codexcontract.TaskStepRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.schemaReady {
		return codexcontract.TaskStepRecord{}, true, nil
	}
	return m.steps[serverID+"|"+runID+"|"+stepID], false, nil
}

func (m *memoryCodexStore) UpsertProbeRun(_ context.Context, run codexcontract.ProbeRunRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// 模拟 SQLite 表未建独立 suppressed_reason 列时的落盘行为，验证 DetailJSON 回填机制。
	stored := run
	stored.SuppressedReason = ""
	m.runs[run.RunID] = stored
	return nil
}

func (m *memoryCodexStore) GetProbeRun(_ context.Context, serverID, runID string) (codexcontract.ProbeRunRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.schemaReady {
		return codexcontract.ProbeRunRecord{}, true, nil
	}
	rec, ok := m.runs[runID]
	if !ok || (serverID != "" && rec.ServerID != serverID) {
		return codexcontract.ProbeRunRecord{}, false, nil
	}
	return rec, false, nil
}

func (m *memoryCodexStore) ListProbeRuns(_ context.Context, serverID, targetID string, sinceMS int64, limit int) ([]codexcontract.ProbeRunRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.schemaReady {
		return nil, true, nil
	}
	out := make([]codexcontract.ProbeRunRecord, 0, len(m.runs))
	for _, r := range m.runs {
		if serverID != "" && r.ServerID != serverID {
			continue
		}
		if targetID != "" && r.TargetID != targetID {
			continue
		}
		if sinceMS > 0 && runEffectiveTimestampMS(r) < sinceMS {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		return runEffectiveTimestampMS(out[i]) > runEffectiveTimestampMS(out[j])
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, false, nil
}

func (m *memoryCodexStore) ListResponseObservations(_ context.Context, serverID, targetID string, sinceMS int64, limit int) ([]codexcontract.ResponseObservationRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.schemaReady {
		return nil, true, nil
	}
	out := make([]codexcontract.ResponseObservationRecord, 0, len(m.obs))
	for _, o := range m.obs {
		if serverID != "" && o.ServerID != serverID {
			continue
		}
		if targetID != "" && o.TargetID != targetID && o.AuthID != targetID {
			continue
		}
		if sinceMS > 0 && o.ObservedAtMS < sinceMS {
			continue
		}
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ObservedAtMS > out[j].ObservedAtMS })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, false, nil
}

func (m *memoryCodexStore) UpsertCoverageWindow(_ context.Context, win codexcontract.CoverageWindowRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := win.ServerID + "|" + win.BootID + "|" + strconv.FormatInt(win.WindowStartMS, 10) + "|" + strconv.FormatInt(win.WindowEndMS, 10)
	m.coverages[key] = win
	return nil
}

func (m *memoryCodexStore) ListCoverageWindows(_ context.Context, serverID, bootID string, limit int) ([]codexcontract.CoverageWindowRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.schemaReady {
		return nil, true, nil
	}
	out := make([]codexcontract.CoverageWindowRecord, 0, len(m.coverages))
	for _, w := range m.coverages {
		if serverID != "" && w.ServerID != serverID {
			continue
		}
		if bootID != "" && w.BootID != bootID {
			continue
		}
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WindowEndMS > out[j].WindowEndMS })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, false, nil
}

func (m *memoryCodexStore) InsertAuditEvent(_ context.Context, ev codexcontract.AuditEventRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audits = append(m.audits, ev)
	return nil
}

func f64Ptr(v float64) *float64 { return &v }
func boolPtr(v bool) *bool      { return &v }

func newWave1LeaseFixture(t *testing.T, auth cpaext.GatewayExtensionAuthority, nowFn func() time.Time) (*extquota.Repository, *providerquota.LeaseOutboxWorker) {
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
	if err := sqlite.MigrateExtCPAWave2(db); err != nil {
		t.Fatalf("MigrateExtCPAWave2: %v", err)
	}
	if err := sqlite.MigrateExtCPAWave3(db); err != nil {
		t.Fatalf("MigrateExtCPAWave3: %v", err)
	}
	repo := extquota.New(db)
	quotaSvc := providerquota.NewService(auth, repo, nil, providerquota.ServiceOptions{
		WriterID: "cpamp-codex-probe-test",
		NowFunc:  nowFn,
	})
	return repo, quotaSvc.Outbox()
}

func TestCapabilityAwareAudioGradingMatrix(t *testing.T) {
	cases := []struct {
		name         string
		audioCapable bool
		resp         cpaext.DiagnosticRunResponseDTO
		callErr      error
		wantStatus   string
	}{
		{
			name:         "gpt-6.3-astra BEEP ok",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200, ResponseText: "  beep. \n"},
			wantStatus:   codexcontract.AudioStatusOK,
		},
		{
			name:         "gpt-6.3-astra SILENCE degraded",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200, ResponseText: "SILENCE"},
			wantStatus:   codexcontract.AudioStatusDegraded,
		},
		{
			name:         "gpt-6.3-astra refusal degraded",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusSucceeded, InnerHTTPStatus: 200, ResponseText: "I cannot listen to audio."},
			wantStatus:   codexcontract.AudioStatusDegraded,
		},
		{
			name:         "gpt-6.3-astra HTTP 400 degraded",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 400, ErrorMessage: "input_audio not supported"},
			wantStatus:   codexcontract.AudioStatusDegraded,
		},
		{
			name:         "gpt-6.3-astra HTTP 400 with oneof substring still degraded",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 400, ErrorMessage: "invalid input_audio: value must be oneof [input_text]"},
			wantStatus:   codexcontract.AudioStatusDegraded,
		},
		{
			name:         "non-audio model HTTP 400 with oneof substring unsupported never transport",
			audioCapable: false,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 400, ErrorMessage: "invalid input_audio: value must be oneof [input_text]"},
			wantStatus:   codexcontract.AudioStatusUnsupported,
		},
		{
			name:         "gpt-6.3-astra HTTP 415 degraded",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 415},
			wantStatus:   codexcontract.AudioStatusDegraded,
		},
		{
			name:         "gpt-6.3-astra HTTP 422 degraded",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 422},
			wantStatus:   codexcontract.AudioStatusDegraded,
		},
		{
			name:         "non-audio model HTTP 400 unsupported never degraded",
			audioCapable: false,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 400, ErrorMessage: "input_audio unsupported"},
			wantStatus:   codexcontract.AudioStatusUnsupported,
		},
		{
			name:         "non-audio model HTTP 415 unsupported never degraded",
			audioCapable: false,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 415},
			wantStatus:   codexcontract.AudioStatusUnsupported,
		},
		{
			name:         "non-audio model HTTP 422 unsupported never degraded",
			audioCapable: false,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 422},
			wantStatus:   codexcontract.AudioStatusUnsupported,
		},
		{
			name:         "HTTP 401 transport_or_auth_error",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 401},
			wantStatus:   codexcontract.AudioStatusTransportOrAuthErr,
		},
		{
			name:         "HTTP 403 transport_or_auth_error",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 403},
			wantStatus:   codexcontract.AudioStatusTransportOrAuthErr,
		},
		{
			name:         "HTTP 429 transport_or_auth_error",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 429, ErrorCode: "usage_limit_reached"},
			wantStatus:   codexcontract.AudioStatusTransportOrAuthErr,
		},
		{
			name:         "HTTP 503 transport_or_auth_error",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 503},
			wantStatus:   codexcontract.AudioStatusTransportOrAuthErr,
		},
		{
			name:         "network timeout transport_or_auth_error",
			audioCapable: true,
			callErr:      context.DeadlineExceeded,
			wantStatus:   codexcontract.AudioStatusTransportOrAuthErr,
		},
		{
			name:         "unexpected EOF transport_or_auth_error",
			audioCapable: true,
			resp:         cpaext.DiagnosticRunResponseDTO{Status: cpaext.DiagnosticStatusFailed, InnerHTTPStatus: 0, ErrorMessage: "read upstream: unexpected EOF"},
			wantStatus:   codexcontract.AudioStatusTransportOrAuthErr,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eval := ClassifyAudioStep(tc.audioCapable, tc.resp, tc.callErr)
			if eval.StepStatus != tc.wantStatus {
				t.Fatalf("ClassifyAudioStep() = %q, want %q", eval.StepStatus, tc.wantStatus)
			}
		})
	}
}

func TestResolveAudioCapabilityPrecedence(t *testing.T) {
	defaultPolicy := DefaultProbePolicy("srv-1")
	nilCatalogPolicy := DefaultProbePolicy("srv-1")
	nilCatalogPolicy.AudioCapableModels = nil
	customPolicy := DefaultProbePolicy("srv-1")
	customPolicy.AudioCapableModels = []string{"custom-audio-v2"}
	emptyPolicy := DefaultProbePolicy("srv-1")
	emptyPolicy.AudioCapableModels = []string{}

	routingTargets := []cpaext.RoutingTargetDTO{
		{
			TargetKind: "provider",
			TargetID:   "p-relay",
			Models: []cpaext.TargetModelCapabilityDTO{
				{Name: "relay-audio", InputModalities: []string{"text", "audio"}},
				{Name: "gpt-6.3-astra", InputModalities: []string{"text"}}, // 显式声明仅 text
			},
		},
	}

	// 1. 默认目录与 nil 目录包含 gpt-6.3-astra（含思考等级后缀 gpt-6.3-astra(low) 与分组前缀）
	if !ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1"}, "gpt-6.3-astra", defaultPolicy, routingTargets) {
		t.Fatalf("gpt-6.3-astra should default to audio_capable=true")
	}
	if !ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1"}, "gpt-6.3-astra(low)", defaultPolicy, routingTargets) {
		t.Fatalf("gpt-6.3-astra(low) thinking suffix should match gpt-6.3-astra")
	}
	if !ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1"}, "@group/primary/gpt-6.3-astra(high)", nilCatalogPolicy, routingTargets) {
		t.Fatalf("nil AudioCapableModels should fall back to DefaultProbeModel with group+thinking suffix stripped")
	}
	// 2. 未声明音频的普通模型应为 false
	if ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1"}, "gpt-5.4-mini", defaultPolicy, routingTargets) {
		t.Fatalf("gpt-5.4-mini should default to audio_capable=false")
	}
	// 3. 显式配置 AudioCapableModels（非 nil）时严格以管理员列表为准：
	//    - customPolicy 仅含 custom-audio-v2 -> custom-audio-v2(medium) 为 true，gpt-6.3-astra 为 false；
	//    - emptyPolicy 为 []string{} -> gpt-6.3-astra 为 false，不再强制回退 DefaultProbeModel。
	if !ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "provider", TargetID: "p-other"}, "custom-audio-v2(medium)", customPolicy, routingTargets) {
		t.Fatalf("configured AudioCapableModels should resolve true even with thinking suffix")
	}
	if ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1"}, "gpt-6.3-astra", customPolicy, routingTargets) {
		t.Fatalf("explicit custom AudioCapableModels excluding gpt-6.3-astra must resolve false")
	}
	if ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1"}, "gpt-6.3-astra", emptyPolicy, routingTargets) {
		t.Fatalf("explicit empty AudioCapableModels []string{} must disable default audio fallback")
	}
	// 4. CPA routing/targets input_modalities 含 audio -> true；仅含 text -> false（含思考后缀匹配）
	if !ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "provider", TargetID: "p-relay"}, "relay-audio(low)", emptyPolicy, routingTargets) {
		t.Fatalf("CPA input_modalities with audio should resolve true even with thinking suffix")
	}
	if ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "provider", TargetID: "p-relay"}, "gpt-6.3-astra(low)", defaultPolicy, routingTargets) {
		t.Fatalf("CPA explicit text-only input_modalities should override default catalog")
	}
	// 5. target.AudioCapable 显式覆盖优先级最高
	if !ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "provider", TargetID: "p-relay", AudioCapable: boolPtr(true)}, "gpt-6.3-astra", emptyPolicy, routingTargets) {
		t.Fatalf("explicit target.AudioCapable=true must override everything")
	}
	if ResolveAudioCapability(codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-1", AudioCapable: boolPtr(false)}, "gpt-6.3-astra", defaultPolicy, routingTargets) {
		t.Fatalf("explicit target.AudioCapable=false must override default catalog")
	}
}

func TestHTTP200SilentDegradationPassivePlusActiveR06AndRecovery(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	var (
		cpaMu           sync.Mutex
		nextTextTopP    = 0.98
		nextAudioStatus = 400
		nextAudioReply  = ""
		r06Suppress     = true
		putRequests     []cpaext.RuntimeOverridePutRequestDTO
		storedSlots     = make(map[string]cpaext.RuntimeOverrideSlotDTO)
		deleteCount     int
		lastAudioURI    string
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
				Capabilities:      []string{cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1, cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1},
			})

		case r.URL.Path == cpaRoutingTargetsPath:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-1",
				BootID:   "boot-1",
				Targets: []cpaext.RoutingTargetDTO{
					{
						TargetKind:  "auth",
						TargetID:    "acc-plus-1",
						BindingRev:  "brev-1",
						DisplayName: "Codex Plus #1",
						Available:   true,
						Models: []cpaext.TargetModelCapabilityDTO{
							{Name: "gpt-6.3-astra", InputModalities: []string{"text", "audio"}},
						},
					},
				},
			})

		case r.URL.Path == cpaDiagnosticRunsPath && r.Method == http.MethodPost:
			var req cpaext.DiagnosticRunRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			cpaMu.Lock()
			topP := nextTextTopP
			audioCode := nextAudioStatus
			audioReply := nextAudioReply
			if req.Kind == cpaext.DiagnosticKindProbeAudio {
				lastAudioURI = req.AudioDataURI
			}
			cpaMu.Unlock()

			if req.Kind == cpaext.DiagnosticKindProbeText {
				_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
					ID:              req.RunID + "-" + req.StepID,
					RunID:           req.RunID,
					StepID:          req.StepID,
					ServerID:        "srv-1",
					BootID:          "boot-1",
					Kind:            req.Kind,
					TemplateVersion: req.TemplateVersion,
					TrafficKind:     cpaext.TrafficKindProbe,
					TargetKind:      req.TargetKind,
					TargetID:        req.TargetID,
					Status:          cpaext.DiagnosticStatusSucceeded,
					InnerHTTPStatus: 200, // HTTP 200 OK，零 5xx 错误！
					ResponseText:    "OK",
					LatencyMS:       120,
					Usage:           &cpaext.DiagnosticRunUsageDTO{InputTokens: 15, OutputTokens: 6, TotalTokens: 21},
					Observation: &cpaext.ResponseObservationDTO{
						SchemaVersion:            1,
						RequestTopPSource:        cpaext.TopPSourceDefault,
						ResponseTopP:             f64Ptr(topP),
						ResponseModel:            "gpt-6.3-astra",
						ServiceTier:              "default",
						SafetyBufferingEnabled:   boolPtr(true),
						SafetyBufferingFastModel: "gpt-5.4-mini",
						CFRay:                    "8f1234567890-SJC",
						CFRayPop:                 "SJC",
					},
				})
				return
			}

			// Audio probe step
			statusStr := cpaext.DiagnosticStatusSucceeded
			if audioCode >= 400 {
				statusStr = cpaext.DiagnosticStatusFailed
			}
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID:              req.RunID + "-" + req.StepID,
				RunID:           req.RunID,
				StepID:          req.StepID,
				ServerID:        "srv-1",
				BootID:          "boot-1",
				Kind:            req.Kind,
				TemplateVersion: req.TemplateVersion,
				TrafficKind:     cpaext.TrafficKindProbe,
				TargetKind:      req.TargetKind,
				TargetID:        req.TargetID,
				Status:          statusStr,
				InnerHTTPStatus: audioCode,
				ResponseText:    audioReply,
				LatencyMS:       210,
				Usage:           &cpaext.DiagnosticRunUsageDTO{InputTokens: 60, OutputTokens: 7, TotalTokens: 67},
			})

		case r.URL.Path == "/v8/management/extensions/writer/claim":
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID:    "srv-1",
				BootID:      "boot-1",
				WriterID:    "cpamp-codex-probe-test",
				WriterEpoch: 7,
				TTLSeconds:  300,
				ExpiresAtMS: getNow().Add(300 * time.Second).UnixMilli(),
			})

		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesPath+"/"):
			slotID := strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesPath+"/")
			if r.Method == http.MethodPut {
				var putReq cpaext.RuntimeOverridePutRequestDTO
				_ = json.NewDecoder(r.Body).Decode(&putReq)
				cpaMu.Lock()
				putRequests = append(putRequests, putReq)
				suppressed := r06Suppress
				cpaMu.Unlock()

				reason := ""
				if suppressed {
					reason = "no_healthy_alternative_in_group_default"
				}
				slotObj := cpaext.RuntimeOverrideSlotDTO{
					SlotID:           slotID,
					ServerID:         "srv-1",
					BootID:           "boot-1",
					TargetKind:       putReq.TargetKind,
					TargetID:         putReq.TargetID,
					BindingRev:       putReq.BindingRev,
					ModelScope:       putReq.ModelScope,
					Source:           putReq.Source,
					Reason:           putReq.Reason,
					ConstraintID:     putReq.ConstraintID,
					Action:           putReq.Action,
					WriterEpoch:      putReq.WriterEpoch,
					Revision:         putReq.Revision,
					TTLSeconds:       putReq.TTLSeconds,
					Active:           true,
					Status:           "active",
					Suppressed:       suppressed,
					SuppressedReason: reason,
					ExpiresAtUnixMS:  getNow().Add(time.Duration(putReq.TTLSeconds) * time.Second).UnixMilli(),
				}
				if suppressed {
					slotObj.Status = "suppressed"
				}
				cpaMu.Lock()
				storedSlots[slotID] = slotObj
				cpaMu.Unlock()
				_ = json.NewEncoder(w).Encode(slotObj)
				return
			}
			if r.Method == http.MethodDelete {
				if r.Header.Get(cpaext.HeaderWriterEpoch) == "" || r.Header.Get(cpaext.HeaderSlotRevision) == "" || r.Header.Get(cpaext.HeaderExpectedSlotRevision) == "" {
					http.Error(w, "missing lease delete headers", http.StatusBadRequest)
					return
				}
				cpaMu.Lock()
				deleteCount++
				delete(storedSlots, slotID)
				cpaMu.Unlock()
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, r)

		case r.URL.Path == cpaRuntimeOverridesPath && r.Method == http.MethodGet:
			cpaMu.Lock()
			list := make([]cpaext.RuntimeOverrideSlotDTO, 0, len(storedSlots))
			for _, sl := range storedSlots {
				list = append(list, sl)
			}
			cpaMu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideListResponseDTO{
				ServerID: "srv-1",
				BootID:   "boot-1",
				Slots:    list,
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-1", "conn-1", cpaSrv.URL, "mgmt-secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	store := newMemoryCodexStore()
	quotaRepo, outboxWorker := newWave1LeaseFixture(t, auth, getNow)

	svc := New(auth, store, outboxWorker, Options{
		SlotReader: quotaRepo,
		NowFunc:    getNow,
	})
	defer svc.Stop()

	// 配置自动降权策略 + 开启被动异常自动复核。
	ctx := context.Background()
	savedPolicy, err := svc.SavePolicy(ctx, codexcontract.ProbePolicyConfig{
		Action:                codexcontract.ProbeActionDeprioritize,
		AutoRecheckOnPassive:  true,
		HourlyBudgetPerTarget: 1,
		DefaultModel:          DefaultProbeModel,
		LeaseDurationSec:      600,
	}, "sess-admin-1")
	if err != nil {
		t.Fatalf("SavePolicy: %v", err)
	}
	if savedPolicy.Action != codexcontract.ProbeActionDeprioritize {
		t.Fatalf("saved policy action = %q", savedPolicy.Action)
	}

	// 1. 验证自定义 client top_p 不触发误报与自动复核。
	customObs := codexcontract.ResponseObservationRecord{
		ServerID:          "srv-1",
		BootID:            "boot-1",
		AttemptID:         "att-custom",
		TrafficKind:       cpaext.TrafficKindBusiness,
		TargetKind:        "auth",
		TargetID:          "acc-plus-1",
		AuthID:            "acc-plus-1",
		Model:             "gpt-6.3-astra",
		RequestTopP:       f64Ptr(0.7),
		RequestTopPSource: cpaext.TopPSourceClient,
		ResponseTopP:      f64Ptr(0.7),
		TopPComparable:    false,
		TopPAnomalous:     false,
		HTTPStatus:        200,
		ObservedAtMS:      getNow().UnixMilli(),
	}
	_ = store.RecordResponseObservation(ctx, customObs)
	svc.OnPassiveObservation(ctx, customObs)
	if _, runs, _ := svc.ListRuns(ctx, "acc-plus-1", 10); len(runs) != 0 {
		t.Fatalf("custom client top_p should not trigger passive recheck, got %d runs", len(runs))
	}

	// 2. 注入 1 条 HTTP 200 OK 的默认被动 top_p=0.98 异常，触发自动异步复核 -> 达成 Gate(a) + R06 抑制记录！
	passiveObs := codexcontract.ResponseObservationRecord{
		ServerID:          "srv-1",
		BootID:            "boot-1",
		AttemptID:         "att-anom-1",
		TrafficKind:       cpaext.TrafficKindBusiness,
		TargetKind:        "auth",
		TargetID:          "acc-plus-1",
		AuthID:            "acc-plus-1",
		Model:             "gpt-6.3-astra",
		RequestTopPSource: cpaext.TopPSourceDefault,
		ResponseTopP:      f64Ptr(0.98),
		TopPComparable:    true,
		TopPAnomalous:     true,
		HTTPStatus:        200,
		ObservedAtMS:      getNow().UnixMilli(),
	}
	_ = store.RecordResponseObservation(ctx, passiveObs)
	svc.OnPassiveObservation(ctx, passiveObs)

	// 等待异步复核完成。
	var firstRun codexcontract.ProbeRunRecord
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, runs, _ := svc.ListRuns(ctx, "acc-plus-1", 10)
		if len(runs) == 1 && runs[0].Status == RunStatusCompleted {
			firstRun = runs[0]
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if firstRun.RunID == "" {
		t.Fatalf("passive recheck did not complete within timeout")
	}

	if firstRun.Verdict != codexcontract.ProbeVerdictConfirmedDegraded {
		t.Fatalf("Gate(a) verdict = %q, want confirmed_degraded", firstRun.Verdict)
	}
	if firstRun.AudioStepStatus != codexcontract.AudioStatusDegraded {
		t.Fatalf("gpt-6.3-astra HTTP 400 audio_step_status = %q, want audio_degraded", firstRun.AudioStepStatus)
	}
	if firstRun.ActionTaken != ActionTakenSuppressedNoAlt {
		t.Fatalf("R06 action_taken = %q, want suppressed_no_alternative", firstRun.ActionTaken)
	}
	if firstRun.SuppressedReason != "no_healthy_alternative_in_group_default" {
		t.Fatalf("R06 suppressed_reason = %q", firstRun.SuppressedReason)
	}
	if firstRun.CFRayPop != "SJC" || firstRun.SafetyBufferingFastModel != "gpt-5.4-mini" {
		t.Fatalf("expected observation metadata preserved, got %+v", firstRun)
	}

	cpaMu.Lock()
	if lastAudioURI != DualToneWAVDataURI() {
		t.Fatalf("audio step did not send generated 16,044B dual-tone WAV data URI")
	}
	if len(putRequests) != 1 {
		t.Fatalf("expected 1 lease PUT request, got %d", len(putRequests))
	}
	if !putRequests[0].RequireAlternative || putRequests[0].Source != LeaseSourceCodexDegradation ||
		putRequests[0].Reason != LeaseReasonDegradationConfirm || putRequests[0].Action != providerquota.AutoActionDeprioritize ||
		putRequests[0].TTLSeconds <= 0 || putRequests[0].TTLSeconds > MaxLeaseDurationSec {
		t.Fatalf("unexpected lease PUT payload: %+v", putRequests[0])
	}
	cpaMu.Unlock()

	// 核验摘要徽章正确呈现 confirmed_degraded + suppressed_no_alternative。
	_, summaries, err := svc.ListTargetSummaries(ctx)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("ListTargetSummaries = (%d, %v)", len(summaries), err)
	}
	if summaries[0].Badge != codexcontract.DegradationBadgeConfirmed ||
		summaries[0].ActiveAction != ActionTakenSuppressedNoAlt ||
		summaries[0].SuppressedReason != "no_healthy_alternative_in_group_default" {
		t.Fatalf("unexpected summary: %+v", summaries[0])
	}

	// 同小时内再次手动触发应受每目标 1 轮/小时预算拦截。
	_, err = svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-plus-1"},
	}, "sess-admin-1")
	if !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("expected ErrBudgetExhausted in same hour, got %v", err)
	}

	// 3. 推进时钟 +1h，切换为健康响应（top_p == 1.0 且音频回复 BEEP），验证立即撤销降智租约！
	advance(65 * time.Minute)
	cpaMu.Lock()
	nextTextTopP = 1.0
	nextAudioStatus = 200
	nextAudioReply = "BEEP"
	r06Suppress = false
	cpaMu.Unlock()

	recRun, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
		Target: codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-plus-1"},
	}, "sess-admin-1")
	if err != nil {
		t.Fatalf("recovery RunSingleProbe failed: %v", err)
	}
	if recRun.Verdict != codexcontract.ProbeVerdictNormal {
		t.Fatalf("recovery verdict = %q, want normal", recRun.Verdict)
	}
	if recRun.AudioStepStatus != codexcontract.AudioStatusOK {
		t.Fatalf("recovery audio_step_status = %q, want ok", recRun.AudioStepStatus)
	}
	if recRun.ActionTaken != ActionTakenLeaseRevoked {
		t.Fatalf("recovery action_taken = %q, want lease_revoked", recRun.ActionTaken)
	}

	cpaMu.Lock()
	if deleteCount != 1 {
		t.Fatalf("expected 1 lease DELETE call on recovery, got %d", deleteCount)
	}
	cpaMu.Unlock()
}

func TestTwoConsecutiveDistinctRunsWithin3HTriggersCooldownSwitch(t *testing.T) {
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return now }

	var (
		cpaMu        sync.Mutex
		putCalls     []cpaext.RuntimeOverridePutRequestDTO
		pollAttempts atomic.Int32
	)

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-2")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-2",
				IdentityPersisted: true,
				BootID:            "boot-2",
				Capabilities:      []string{cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1, cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1},
			})
		case r.URL.Path == cpaRoutingTargetsPath:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-2", BootID: "boot-2",
				Targets: []cpaext.RoutingTargetDTO{
					{TargetKind: "provider", TargetID: "p-openai-relay", BindingRev: "brev-p2", Available: true},
				},
			})
		case r.URL.Path == cpaDiagnosticRunsPath && r.Method == http.MethodPost:
			var req cpaext.DiagnosticRunRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			// 模拟异步 202 pending -> 轮询 GET 返回终态！
			if req.Kind == cpaext.DiagnosticKindProbeText {
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
					ID:     "diag-" + req.RunID,
					RunID:  req.RunID,
					StepID: req.StepID,
					Kind:   req.Kind,
					Status: cpaext.DiagnosticStatusPending,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID:              "diag-audio",
				RunID:           req.RunID,
				StepID:          req.StepID,
				Kind:            req.Kind,
				Status:          cpaext.DiagnosticStatusSucceeded,
				InnerHTTPStatus: 200,
				ResponseText:    "SILENCE",
			})
		case strings.HasPrefix(r.URL.Path, cpaDiagnosticRunsPath+"/") && r.Method == http.MethodGet:
			pollAttempts.Add(1)
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID:              strings.TrimPrefix(r.URL.Path, cpaDiagnosticRunsPath+"/"),
				Status:          cpaext.DiagnosticStatusSucceeded,
				InnerHTTPStatus: 200, // 全程 HTTP 200 OK，零 5xx 错误
				ResponseText:    "OK",
				Observation: &cpaext.ResponseObservationDTO{
					SchemaVersion:     1,
					RequestTopPSource: cpaext.TopPSourceDefault,
					ResponseTopP:      f64Ptr(0.95),
				},
			})
		case r.URL.Path == "/v8/management/extensions/writer/claim":
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID:    "srv-2",
				BootID:      "boot-2",
				WriterID:    "cpamp-codex-probe-test",
				WriterEpoch: 1,
				TTLSeconds:  300,
				ExpiresAtMS: getNow().Add(300 * time.Second).UnixMilli(),
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesPath+"/"):
			var putReq cpaext.RuntimeOverridePutRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&putReq)
			cpaMu.Lock()
			putCalls = append(putCalls, putReq)
			cpaMu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
				SlotID:          strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesPath+"/"),
				ServerID:        "srv-2",
				BootID:          "boot-2",
				Action:          putReq.Action,
				TTLSeconds:      putReq.TTLSeconds,
				Active:          true,
				Suppressed:      false,
				ExpiresAtUnixMS: getNow().Add(time.Duration(putReq.TTLSeconds) * time.Second).UnixMilli(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-2", "conn-2", cpaSrv.URL, "mgmt-secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	store := newMemoryCodexStore()
	quotaRepo, outboxWorker := newWave1LeaseFixture(t, auth, getNow)

	svc := New(auth, store, outboxWorker, Options{
		SlotReader:             quotaRepo,
		NowFunc:                getNow,
		DiagnosticPollInterval: 5 * time.Millisecond,
	})
	defer svc.Stop()

	ctx := context.Background()
	_, err := svc.SavePolicy(ctx, codexcontract.ProbePolicyConfig{
		Action:                codexcontract.ProbeActionCooldownSwitch,
		HourlyBudgetPerTarget: 2,
		DefaultModel:          "gpt-5.4-mini", // 非音频模型：跳过音频步
		LeaseDurationSec:      600,
	}, "sess-1")
	if err != nil {
		t.Fatalf("SavePolicy: %v", err)
	}

	target := codexcontract.ProbeTargetSpec{
		TargetKind: "provider",
		TargetID:   "p-openai-relay",
		Model:      "gpt-5.4-mini",
	}

	// 第 1 次独立主动探针异常（无被动异常）-> suspected，不下发租约。
	run1, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{Target: target}, "sess-1")
	if err != nil {
		t.Fatalf("run1 failed: %v", err)
	}
	if run1.AudioStepStatus != codexcontract.AudioStatusSkipped {
		t.Fatalf("non-audio model should skip audio step, got %q", run1.AudioStepStatus)
	}
	if run1.Verdict != codexcontract.ProbeVerdictSuspected {
		t.Fatalf("run1 verdict = %q, want suspected", run1.Verdict)
	}
	if pollAttempts.Load() < 1 {
		t.Fatalf("expected async 202 polling to run at least once")
	}
	cpaMu.Lock()
	if len(putCalls) != 0 {
		t.Fatalf("first suspected run must not enqueue lease, got %d calls", len(putCalls))
	}
	cpaMu.Unlock()

	// 第 2 次独立主动探针异常（1 小时后，仍在 3h 窗内，distinct run_id）-> Gate(b) confirmed_degraded -> cooldown！
	now = now.Add(1 * time.Hour)
	run2, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{Target: target}, "sess-1")
	if err != nil {
		t.Fatalf("run2 failed: %v", err)
	}
	if run2.RunID == run1.RunID {
		t.Fatalf("run2 must have distinct run_id")
	}
	if run2.Verdict != codexcontract.ProbeVerdictConfirmedDegraded {
		t.Fatalf("run2 verdict = %q, want confirmed_degraded", run2.Verdict)
	}
	if run2.ActionTaken != ActionTakenCooldownSwitch {
		t.Fatalf("run2 action_taken = %q, want cooldown_switch", run2.ActionTaken)
	}

	cpaMu.Lock()
	if len(putCalls) != 1 {
		t.Fatalf("expected 1 lease PUT call on Gate(b), got %d", len(putCalls))
	}
	if putCalls[0].Action != providerquota.AutoActionCooldown || !putCalls[0].RequireAlternative || putCalls[0].ModelScope != "gpt-5.4-mini" {
		t.Fatalf("unexpected Gate(b) cooldown lease PUT: %+v", putCalls[0])
	}
	cpaMu.Unlock()
}

func TestQualityGateEdgeCasesAndAlertOnlyAndCoverageSync(t *testing.T) {
	nowMS := time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC).UnixMilli()
	threeHoursMS := int64(3 * time.Hour / time.Millisecond)

	// 1. 超过 3h 窗口的旧异常不满足连续 2 次确认条件。
	oldAnom := codexcontract.ProbeRunRecord{
		RunID:          "r-old",
		TargetKind:     "auth",
		TargetID:       "acc-1",
		Status:         RunStatusCompleted,
		TextStepStatus: TextStepStatusTopPAnomalous,
		TextTopPOk:     boolPtr(false),
		FinishedAtMS:   nowMS - threeHoursMS - 60_000,
	}
	curAnom := codexcontract.ProbeRunRecord{
		RunID:          "r-cur",
		TargetKind:     "auth",
		TargetID:       "acc-1",
		Status:         RunStatusCompleted,
		TextStepStatus: TextStepStatusTopPAnomalous,
		TextTopPOk:     boolPtr(false),
		StartedAtMS:    nowMS - 1000,
		FinishedAtMS:   nowMS,
	}
	out := EvaluateQualityGate(nowMS, curAnom, []codexcontract.ProbeRunRecord{oldAnom}, nil)
	if out.ConfirmedDegraded || out.Verdict != codexcontract.ProbeVerdictSuspected {
		t.Fatalf("anomaly outside 3h window must stay suspected, got %+v", out)
	}

	// 2. 相同 run_id 重复评估不得自我确认。
	sameID := curAnom
	out = EvaluateQualityGate(nowMS, curAnom, []codexcontract.ProbeRunRecord{sameID}, nil)
	if out.ConfirmedDegraded {
		t.Fatalf("duplicate run_id must not self-confirm")
	}

	// 3. 两次异常之间夹着一次健康探针 -> 非连续 -> suspected。
	anom1 := oldAnom
	anom1.RunID = "r-1"
	anom1.FinishedAtMS = nowMS - 2*int64(time.Hour/time.Millisecond)
	healthyMid := codexcontract.ProbeRunRecord{
		RunID:           "r-mid",
		TargetKind:      "auth",
		TargetID:        "acc-1",
		Status:          RunStatusCompleted,
		TextStepStatus:  TextStepStatusOK,
		TextTopPOk:      boolPtr(true),
		AudioCapable:    true,
		AudioStepStatus: codexcontract.AudioStatusOK,
		FinishedAtMS:    nowMS - 1*int64(time.Hour/time.Millisecond),
	}
	out = EvaluateQualityGate(nowMS, curAnom, []codexcontract.ProbeRunRecord{anom1, healthyMid}, nil)
	if out.ConfirmedDegraded || out.Verdict != codexcontract.ProbeVerdictSuspected {
		t.Fatalf("non-consecutive anomalies broken by healthy run must stay suspected, got %+v", out)
	}

	// 4. 健康恢复探针后又出现更新的被动异常 -> 阻止恢复。
	curHealthy := codexcontract.ProbeRunRecord{
		RunID:           "r-healthy",
		TargetKind:      "auth",
		TargetID:        "acc-1",
		Status:          RunStatusCompleted,
		TextStepStatus:  TextStepStatusOK,
		TextTopPOk:      boolPtr(true),
		AudioCapable:    true,
		AudioStepStatus: codexcontract.AudioStatusOK,
		StartedAtMS:     nowMS - 5000,
		FinishedAtMS:    nowMS,
	}
	newerObs := codexcontract.ResponseObservationRecord{
		TrafficKind:       cpaext.TrafficKindBusiness,
		TargetKind:        "auth",
		TargetID:          "acc-1",
		RequestTopPSource: cpaext.TopPSourceDefault,
		ResponseTopP:      f64Ptr(0.92),
		TopPComparable:    true,
		TopPAnomalous:     true,
		ObservedAtMS:      nowMS - 1000, // 晚于 StartedAtMS
	}
	out = EvaluateQualityGate(nowMS, curHealthy, nil, []codexcontract.ResponseObservationRecord{newerObs})
	if out.Recovered || out.Verdict != codexcontract.ProbeVerdictSuspected {
		t.Fatalf("newer passive anomaly after probe start must prevent recovery, got %+v", out)
	}

	// 5. Coverage 同步与 Trial Hold 写冻结期间暂停。
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-cov")
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-cov",
				IdentityPersisted: true,
				BootID:            "boot-cov",
				Capabilities:      []string{cpaext.CapDiagnosticRunV1},
			})
		case cpaCoveragePath:
			_ = json.NewEncoder(w).Encode(cpaext.CoverageResponseDTO{
				ServerID:   "srv-cov",
				BootID:     "boot-cov",
				CurrentSeq: 2,
				Windows: []cpaext.CoverageWindowDTO{
					{
						WindowStartUnixMS: nowMS - 60_000,
						WindowEndUnixMS:   nowMS,
						FirstSeq:          1,
						LastSeq:           2,
						ExpectedCount:     2,
						Complete:          true,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst", "conn", cpaSrv.URL, "secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	store := newMemoryCodexStore()
	_ = store.RecordResponseObservation(context.Background(), codexcontract.ResponseObservationRecord{
		ServerID:     "srv-cov",
		BootID:       "boot-cov",
		AttemptID:    "a1",
		TrafficKind:  cpaext.TrafficKindBusiness,
		ObservedAtMS: nowMS - 30_000,
	})
	_ = store.RecordResponseObservation(context.Background(), codexcontract.ResponseObservationRecord{
		ServerID:     "srv-cov",
		BootID:       "boot-cov",
		AttemptID:    "a2",
		TrafficKind:  cpaext.TrafficKindBusiness,
		ObservedAtMS: nowMS - 10_000,
	})

	svc := New(auth, store, nil, Options{NowFunc: func() time.Time { return time.UnixMilli(nowMS).UTC() }})
	defer svc.Stop()

	// 写冻结期调用 SyncCoverageOnce 必须静默跳过。
	middleware.EngageProcessStartupWriteFreeze()
	if err := svc.SyncCoverageOnce(context.Background()); err != nil {
		middleware.ReleaseProcessStartupWriteFreeze()
		t.Fatalf("SyncCoverageOnce under freeze: %v", err)
	}
	middleware.ReleaseProcessStartupWriteFreeze()
	if _, wins, _ := svc.ListCoverageWindows(context.Background(), 10); len(wins) != 0 {
		t.Fatalf("expected 0 coverage windows during write freeze, got %d", len(wins))
	}

	// 解除写冻结后同步成功并正确统计 ObservedCount == 2。
	if err := svc.SyncCoverageOnce(context.Background()); err != nil {
		t.Fatalf("SyncCoverageOnce failed: %v", err)
	}
	status, wins, err := svc.ListCoverageWindows(context.Background(), 10)
	if err != nil || status != "ok" || len(wins) != 1 || wins[0].ObservedCount != 2 || !wins[0].Complete {
		t.Fatalf("unexpected coverage windows: status=%q wins=%+v err=%v", status, wins, err)
	}
}

func TestAlertOnlyNeverMutatesLeaseAndBatchSkipsBudgetExhausted(t *testing.T) {
	now := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	var leasePuts atomic.Int32

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-alert")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-alert",
				IdentityPersisted: true,
				BootID:            "boot-alert",
				Capabilities:      []string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1},
			})
		case r.URL.Path == cpaRoutingTargetsPath:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-alert", BootID: "boot-alert",
				Targets: []cpaext.RoutingTargetDTO{
					{TargetKind: "key", TargetID: "k-1", BindingRev: "brev-k1", Available: true},
					{TargetKind: "provider", TargetID: "p-fresh", BindingRev: "brev-pf", Available: true},
				},
			})
		case r.URL.Path == cpaDiagnosticRunsPath:
			var req cpaext.DiagnosticRunRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID:              "d1",
				RunID:           req.RunID,
				StepID:          req.StepID,
				Kind:            req.Kind,
				Status:          cpaext.DiagnosticStatusSucceeded,
				InnerHTTPStatus: 200,
				ResponseText:    "SILENCE",
				Observation: &cpaext.ResponseObservationDTO{
					SchemaVersion:     1,
					RequestTopPSource: cpaext.TopPSourceDefault,
					ResponseTopP:      f64Ptr(0.97),
				},
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesPath):
			leasePuts.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst", "conn", cpaSrv.URL, "secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	store := newMemoryCodexStore()
	_, outboxWorker := newWave1LeaseFixture(t, auth, func() time.Time { return now })

	// 预先注入 1 条被动异常，使第 1 次主动探测即达成确认门禁。
	_ = store.RecordResponseObservation(context.Background(), codexcontract.ResponseObservationRecord{
		ServerID:          "srv-alert",
		BootID:            "boot-alert",
		AttemptID:         "att-1",
		TrafficKind:       cpaext.TrafficKindBusiness,
		TargetKind:        "key",
		TargetID:          "k-1",
		RequestTopPSource: cpaext.TopPSourceDefault,
		ResponseTopP:      f64Ptr(0.97),
		TopPComparable:    true,
		TopPAnomalous:     true,
		ObservedAtMS:      now.UnixMilli() - 10_000,
	})

	svc := New(auth, store, outboxWorker, Options{NowFunc: func() time.Time { return now }})
	defer svc.Stop()

	ctx := context.Background()
	// 默认策略为 alert_only，预算 1 轮/小时；对同一目标连续批量传 2 次，第 1 次确认但不写租约，第 2 次跳过不中断批次。
	items, err := svc.RunBatchProbe(ctx, codexcontract.ProbeBatchTriggerRequest{
		Targets: []codexcontract.ProbeTargetSpec{
			{TargetKind: "key", TargetID: "k-1", Model: "gpt-6.3-astra"},
			{TargetKind: "key", TargetID: "k-1", Model: "gpt-6.3-astra"},
		},
	}, "sess-batch")
	if err != nil {
		t.Fatalf("RunBatchProbe: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 batch items, got %d", len(items))
	}
	if items[0].Verdict != codexcontract.ProbeVerdictConfirmedDegraded || items[0].ActionTaken != ActionTakenAlertOnly {
		t.Fatalf("alert_only must record confirmed_degraded + alert_only, got %+v", items[0])
	}
	if items[1].Status != RunStatusSkipped || items[1].ActionTaken != ActionTakenBudgetExhausted {
		t.Fatalf("second duplicate target in batch should skip on budget exhausted, got %+v", items[1])
	}
	if leasePuts.Load() != 0 {
		t.Fatalf("alert_only must never call CPA runtime-overrides, got %d", leasePuts.Load())
	}

	// 验证 PreviewBudget 正确反映预算已耗尽。
	prev, err := svc.PreviewBudget(ctx, codexcontract.ProbeBudgetPreviewRequest{
		Targets: []codexcontract.ProbeTargetSpec{
			{TargetKind: "key", TargetID: "k-1", Model: "gpt-6.3-astra"},
			{TargetKind: "provider", TargetID: "p-fresh", Model: "gpt-5.4-mini"},
		},
	})
	if err != nil {
		t.Fatalf("PreviewBudget: %v", err)
	}
	if prev.EligibleCount != 1 || prev.BlockedCount != 1 || prev.TotalEstimatedSteps != 1 || prev.TotalEstimatedTokens != EstimatedTextProbeTokens {
		t.Fatalf("unexpected PreviewBudget result: %+v", prev)
	}
}

func TestAudioOnlyDegradation422TransportErrorIsolationPolicyFenceAndConcurrency(t *testing.T) {
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	var (
		cpaMu           sync.Mutex
		audioHTTPStatus = 422
		textHTTPStatus  = 200
		putCount        int
		fenceCount      int
		deleteCount     int
	)

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-audio")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-audio",
				IdentityPersisted: true,
				BootID:            "boot-audio",
				Capabilities:      []string{cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1, cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1},
			})
		case r.URL.Path == cpaRoutingTargetsPath:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-audio", BootID: "boot-audio",
				Targets: []cpaext.RoutingTargetDTO{
					{TargetKind: "auth", TargetID: "acc-audio", BindingRev: "brev-audio", Available: true},
				},
			})
		case r.URL.Path == cpaDiagnosticRunsPath:
			var req cpaext.DiagnosticRunRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			cpaMu.Lock()
			tCode := textHTTPStatus
			aCode := audioHTTPStatus
			cpaMu.Unlock()

			if req.Kind == cpaext.DiagnosticKindProbeText {
				st := cpaext.DiagnosticStatusSucceeded
				if tCode >= 400 {
					st = cpaext.DiagnosticStatusFailed
				}
				resp := cpaext.DiagnosticRunResponseDTO{
					ID:              req.RunID + "-text",
					RunID:           req.RunID,
					StepID:          req.StepID,
					Kind:            req.Kind,
					Status:          st,
					InnerHTTPStatus: tCode,
					ResponseText:    "OK",
				}
				if tCode == 200 {
					resp.Observation = &cpaext.ResponseObservationDTO{
						SchemaVersion:     1,
						RequestTopPSource: cpaext.TopPSourceDefault,
						ResponseTopP:      f64Ptr(1.0), // 文本 top_p 正常为 1.0！
					}
				}
				_ = json.NewEncoder(w).Encode(resp)
				return
			}

			st := cpaext.DiagnosticStatusSucceeded
			if aCode >= 400 {
				st = cpaext.DiagnosticStatusFailed
			}
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID:              req.RunID + "-audio",
				RunID:           req.RunID,
				StepID:          req.StepID,
				Kind:            req.Kind,
				Status:          st,
				InnerHTTPStatus: aCode,
				ErrorMessage:    "invalid_audio_payload",
			})
		case r.URL.Path == "/v8/management/extensions/writer/claim":
			_ = json.NewEncoder(w).Encode(cpaext.WriterClaimResponseDTO{
				ServerID:    "srv-audio",
				BootID:      "boot-audio",
				WriterID:    "cpamp-codex-probe-test",
				WriterEpoch: 2,
				TTLSeconds:  300,
				ExpiresAtMS: getNow().Add(300 * time.Second).UnixMilli(),
			})
		case r.URL.Path == "/v8/management/extensions/writer/fence":
			cpaMu.Lock()
			fenceCount++
			cpaMu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.WriterFenceResponseDTO{
				ServerID:       "srv-audio",
				BootID:         "boot-audio",
				FencedEpoch:    2,
				RevokedSlots:   1,
				FencedAtUnixMS: getNow().UnixMilli(),
			})
		case strings.HasPrefix(r.URL.Path, cpaRuntimeOverridesPath+"/"):
			cpaMu.Lock()
			if r.Method == http.MethodPut {
				putCount++
			} else if r.Method == http.MethodDelete {
				deleteCount++
			}
			cpaMu.Unlock()
			_ = json.NewEncoder(w).Encode(cpaext.RuntimeOverrideSlotDTO{
				SlotID:          strings.TrimPrefix(r.URL.Path, cpaRuntimeOverridesPath+"/"),
				ServerID:        "srv-audio",
				BootID:          "boot-audio",
				Active:          true,
				TTLSeconds:      300,
				ExpiresAtUnixMS: getNow().Add(300 * time.Second).UnixMilli(),
			})
		case r.URL.Path == cpaCoveragePath:
			_ = json.NewEncoder(w).Encode(cpaext.CoverageResponseDTO{
				ServerID:   "srv-audio",
				BootID:     "boot-audio",
				CurrentSeq: 0,
				Windows:    []cpaext.CoverageWindowDTO{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-a", "conn-a", cpaSrv.URL, "secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	store := newMemoryCodexStore()
	quotaRepo, outboxWorker := newWave1LeaseFixture(t, auth, getNow)

	svc := New(auth, store, outboxWorker, Options{
		SlotReader:           quotaRepo,
		NowFunc:              getNow,
		CoverageSyncInterval: 20 * time.Millisecond,
		ScheduleTick:         20 * time.Millisecond,
	})
	bgCtx, bgCancel := context.WithCancel(context.Background())
	svc.Start(bgCtx)
	defer func() {
		bgCancel()
		svc.Stop()
	}()

	ctx := context.Background()
	_, err := svc.SavePolicy(ctx, codexcontract.ProbePolicyConfig{
		Action:                codexcontract.ProbeActionDeprioritize,
		AutoRecheckOnPassive:  true,
		HourlyBudgetPerTarget: 5,
		DefaultModel:          DefaultProbeModel,
		LeaseDurationSec:      600,
	}, "sess-a")
	if err != nil {
		t.Fatalf("SavePolicy: %v", err)
	}

	target := codexcontract.ProbeTargetSpec{TargetKind: "auth", TargetID: "acc-audio", Model: DefaultProbeModel}

	// 1. 即使 text top_p == 1.0，gpt-6.3-astra 连续 2 次音频 422 拒收 -> confirmed_degraded -> 下发降权租约！
	r1, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{Target: target}, "sess-a")
	if err != nil || r1.AudioStepStatus != codexcontract.AudioStatusDegraded || r1.Verdict != codexcontract.ProbeVerdictSuspected {
		t.Fatalf("run1 unexpected: run=%+v err=%v", r1, err)
	}
	advance(10 * time.Minute)
	r2, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{Target: target}, "sess-a")
	if err != nil || r2.AudioStepStatus != codexcontract.AudioStatusDegraded || r2.Verdict != codexcontract.ProbeVerdictConfirmedDegraded {
		t.Fatalf("run2 unexpected: run=%+v err=%v", r2, err)
	}
	cpaMu.Lock()
	if putCount != 1 {
		cpaMu.Unlock()
		t.Fatalf("expected 1 lease PUT on audio-only 2x confirmed degradation, got %d", putCount)
	}
	cpaMu.Unlock()

	// 2. 上游出现 429 / 503 传输错误 -> transport_or_auth_error，绝不误撤已有租约也不误判降智！
	advance(10 * time.Minute)
	cpaMu.Lock()
	audioHTTPStatus = 429
	cpaMu.Unlock()
	r3, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{Target: target}, "sess-a")
	if err != nil || r3.Verdict != codexcontract.ProbeVerdictTransportOrAuthError {
		t.Fatalf("audio 429 must be transport_or_auth_error, got run=%+v err=%v", r3, err)
	}
	cpaMu.Lock()
	textHTTPStatus = 503
	cpaMu.Unlock()
	r4, err := svc.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{Target: target}, "sess-a")
	if err != nil || r4.Verdict != codexcontract.ProbeVerdictTransportOrAuthError || r4.AudioStepStatus != codexcontract.AudioStatusSkipped {
		t.Fatalf("text 503 must skip audio and return transport_or_auth_error, got run=%+v err=%v", r4, err)
	}
	cpaMu.Lock()
	if deleteCount != 0 {
		cpaMu.Unlock()
		t.Fatalf("transport errors must not revoke active lease, got deleteCount=%d", deleteCount)
	}
	cpaMu.Unlock()

	// 3. 并发被动异常回调 + 摘要读取 + 策略降级回 alert_only 触发安全封存 FenceAndDisable（验证无数据竞争）。
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.OnPassiveObservation(ctx, codexcontract.ResponseObservationRecord{
				ServerID:          "srv-audio",
				BootID:            "boot-audio",
				AttemptID:         newID("att"),
				TrafficKind:       cpaext.TrafficKindBusiness,
				TargetKind:        "auth",
				TargetID:          "acc-audio",
				RequestTopPSource: cpaext.TopPSourceDefault,
				ResponseTopP:      f64Ptr(0.91),
				TopPComparable:    true,
				TopPAnomalous:     true,
				ObservedAtMS:      getNow().UnixMilli(),
			})
			_, _, _ = svc.ListTargetSummaries(ctx)
		}()
	}
	wg.Wait()

	_, err = svc.SavePolicy(ctx, codexcontract.ProbePolicyConfig{
		Action:                codexcontract.ProbeActionAlertOnly,
		HourlyBudgetPerTarget: 1,
		DefaultModel:          DefaultProbeModel,
		LeaseDurationSec:      600,
	}, "sess-a")
	if err != nil {
		t.Fatalf("SavePolicy downgrade to alert_only: %v", err)
	}
	cpaMu.Lock()
	if fenceCount < 1 {
		cpaMu.Unlock()
		t.Fatalf("expected FenceAndDisable to be called when switching action back to alert_only")
	}
	cpaMu.Unlock()
}

func TestConcurrentOnPassiveObservationAndStopNoWaitGroupRace(t *testing.T) {
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(cpaext.HeaderServerID, "srv-stop")
		switch r.URL.Path {
		case cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-stop",
				IdentityPersisted: true,
				BootID:            "boot-stop",
				Capabilities:      []string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1},
			})
		case cpaRoutingTargetsPath:
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{ServerID: "srv-stop", BootID: "boot-stop"})
		case cpaDiagnosticRunsPath:
			var req cpaext.DiagnosticRunRequestDTO
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(cpaext.DiagnosticRunResponseDTO{
				ID:              "d-stop",
				RunID:           req.RunID,
				StepID:          req.StepID,
				Kind:            req.Kind,
				Status:          cpaext.DiagnosticStatusSucceeded,
				InnerHTTPStatus: 200,
				ResponseText:    "BEEP",
				Observation: &cpaext.ResponseObservationDTO{
					SchemaVersion:     1,
					RequestTopPSource: cpaext.TopPSourceDefault,
					ResponseTopP:      f64Ptr(1.0),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	auth := cpaext.NewStaticManagedAuthority("inst-stop", "conn-stop", cpaSrv.URL, "secret", 1, cpaSrv.Client()).WithWritePolicy(cpaext.AllGuardedWritePolicy())
	now := time.Date(2026, 12, 24, 19, 0, 0, 0, time.UTC)

	// 多轮并发撞击 Start + OnPassiveObservation + Stop，验证在 -race 下无 WaitGroup Add/Wait 竞态或 panic。
	for round := 0; round < 12; round++ {
		store := newMemoryCodexStore()
		_ = store.SaveProbePolicy(context.Background(), codexcontract.ProbePolicyConfig{
			ServerID:              "srv-stop",
			Action:                codexcontract.ProbeActionAlertOnly,
			AutoRecheckOnPassive:  true,
			HourlyBudgetPerTarget: 10,
			DefaultModel:          DefaultProbeModel,
			LeaseDurationSec:      600,
		})
		svc := New(auth, store, nil, Options{
			NowFunc:              func() time.Time { return now },
			CoverageSyncInterval: 5 * time.Millisecond,
			ScheduleTick:         5 * time.Millisecond,
		})

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.Start(ctx)
		}()

		for i := 0; i < 8; i++ {
			id := "acc-race-" + strconv.Itoa(i)
			wg.Add(1)
			go func(targetID string) {
				defer wg.Done()
				svc.OnPassiveObservation(ctx, codexcontract.ResponseObservationRecord{
					ServerID:          "srv-stop",
					BootID:            "boot-stop",
					AttemptID:         newID("att"),
					TrafficKind:       cpaext.TrafficKindBusiness,
					TargetKind:        "auth",
					TargetID:          targetID,
					RequestTopPSource: cpaext.TopPSourceDefault,
					ResponseTopP:      f64Ptr(0.92),
					TopPComparable:    true,
					TopPAnomalous:     true,
					ObservedAtMS:      now.UnixMilli(),
				})
			}(id)
		}

		// 与并发 Start/OnPassiveObservation 同时执行 Stop，并验证重复 Stop 安全。
		svc.Stop()
		svc.Stop()
		cancel()
		wg.Wait()

		// Stop 之后再次触发 Start 与 OnPassiveObservation 必须是安全空操作。
		svc.Start(context.Background())
		svc.OnPassiveObservation(context.Background(), codexcontract.ResponseObservationRecord{
			ServerID:          "srv-stop",
			BootID:            "boot-stop",
			AttemptID:         "att-after-stop",
			TrafficKind:       cpaext.TrafficKindBusiness,
			TargetKind:        "auth",
			TargetID:          "acc-after-stop",
			RequestTopPSource: cpaext.TopPSourceDefault,
			ResponseTopP:      f64Ptr(0.90),
			TopPComparable:    true,
			TopPAnomalous:     true,
			ObservedAtMS:      now.UnixMilli(),
		})
	}
}
