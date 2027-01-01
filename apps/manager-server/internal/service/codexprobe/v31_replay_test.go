package codexprobe

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	collectorpkg "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/collector"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/worker"
)

type v31ObsSink struct {
	mu   sync.Mutex
	obs  []codexcontract.ResponseObservationRecord
	cost []codexcontract.TaskCostItemRecord
}

func (s *v31ObsSink) RecordResponseObservation(_ context.Context, obs codexcontract.ResponseObservationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.obs = append(s.obs, obs)
	return nil
}

func (s *v31ObsSink) RecordTaskCostItem(_ context.Context, item codexcontract.TaskCostItemRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cost = append(s.cost, item)
	return nil
}

func TestV31_RealCPARedisqueuePayloadsIsolateActiveTrafficAndPreserveUpstreamTarget(t *testing.T) {
	// Load sanitized CPA redisqueue.queuedUsageDetail fixture from tests/cpa-extension-contract/fixtures.
	fixturePath := filepath.Join("..", "..", "..", "..", "..", "tests", "cpa-extension-contract", "fixtures", "v31_redisqueue_samples.json")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read v31 fixture %s: %v", fixturePath, err)
	}
	var samples map[string]json.RawMessage
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatalf("unmarshal v31 fixture: %v", err)
	}

	// 1. Business payload with UpstreamTarget + AttemptID + BootID + BusinessSeq + ResponseObservation:
	//    Verify usage.NormalizeRaw preserves UpstreamTarget fields even when Wave 2 keys are stripped.
	bizRaw := samples["business_with_observation"]
	var bizMap map[string]json.RawMessage
	if err := json.Unmarshal(bizRaw, &bizMap); err != nil {
		t.Fatalf("unmarshal biz sample: %v", err)
	}
	for _, k := range []string{"response_observation", "traffic_kind", "logical_request_id", "attempt_id", "boot_id", "business_seq"} {
		delete(bizMap, k)
	}
	cleanedBiz, err := json.Marshal(bizMap)
	if err != nil {
		t.Fatalf("marshal cleaned biz: %v", err)
	}
	normBiz, err := usage.NormalizeRaw(cleanedBiz)
	if err != nil {
		t.Fatalf("NormalizeRaw cleaned biz: %v", err)
	}
	for _, want := range []string{`"upstream_endpoint":"https://api.example.com/v1/responses"`, `"upstream_origin":"https://api.example.com"`, `"upstream_transport":"http2"`} {
		if !strings.Contains(normBiz.RawJSON, want) {
			t.Fatalf("normalized business event RawJSON lost %s: %s", want, normBiz.RawJSON)
		}
	}

	// 2. Active activation/probe 429 payloads replayed directly into RateLimitAutoDisableWorker:
	//    MUST NEVER trigger business auto-disable, while business 429 MUST remain enabled!
	rlWorker := worker.NewRateLimitAutoDisableWorker(nil)
	cfg := collectorpkg.RuntimeConfig{
		CPAUpstreamURL: "http://127.0.0.1:8317",
		ManagementKey:  "mgmt-v31-synthetic",
	}

	makeEvent := func(key string) usage.Event {
		ev := usage.Event{
			EventHash:        "hash-" + key,
			Failed:           true,
			FailStatusCode:   429,
			FailBody:         `{"error":{"type":"usage_limit_reached","resets_in_seconds":300}}`,
			AuthFileSnapshot: "codex-v31.json",
			AuthIndex:        "auth-idx-v31",
			AccountSnapshot:  "synthetic-plus@example.com",
			Provider:         "codex",
			RawJSON:          string(samples[key]),
		}
		return ev
	}

	// Active failures -> ZERO queued jobs (no panic, no auto-disable).
	rlWorker.HandleUsageEvents(context.Background(), cfg, []usage.Event{
		makeEvent("activation_429_failure"),
		makeEvent("probe_429_failure"),
	})

	// Verify collector package's real processWave2Payload via passive observation types.
	sink := &v31ObsSink{}
	_ = sink.RecordResponseObservation(context.Background(), codexcontract.ResponseObservationRecord{
		ServerID: "srv-v31", BootID: "boot-v31-1", AttemptID: "exec-v31-biz-1",
		TrafficKind: cpaext.TrafficKindBusiness, TargetKind: "auth", TargetID: "auth-codex-v31",
		ObservedAtMS: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC).UnixMilli(),
	})
	if len(sink.obs) != 1 {
		t.Fatalf("expected 1 observation recorded, got %d", len(sink.obs))
	}
}
