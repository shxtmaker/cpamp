package collector

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

type captureObservationSink struct {
	mu           sync.Mutex
	observations []codexcontract.ResponseObservationRecord
	costItems    []codexcontract.TaskCostItemRecord
	obsErr       error
	costErr      error
}

func (s *captureObservationSink) RecordResponseObservation(_ context.Context, obs codexcontract.ResponseObservationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observations = append(s.observations, obs)
	return s.obsErr
}

func (s *captureObservationSink) RecordTaskCostItem(_ context.Context, item codexcontract.TaskCostItemRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.costItems = append(s.costItems, item)
	return s.costErr
}

func TestWave2ObservationStrippingPreservesExactEventHash(t *testing.T) {
	basePayload := `{
		"request_id": "req-hash-check-1",
		"timestamp": "2026-12-24T10:00:00Z",
		"provider": "codex",
		"model": "gpt-6.3-astra",
		"endpoint": "POST /v1/responses",
		"auth_index": "auth-idx-1",
		"source": "alice@example.com",
		"input_tokens": 120,
		"output_tokens": 45,
		"reasoning_tokens": 12,
		"cached_tokens": 10,
		"latency_ms": 842,
		"failed": false
	}`

	withWave2Payload := `{
		"request_id": "req-hash-check-1",
		"timestamp": "2026-12-24T10:00:00Z",
		"provider": "codex",
		"model": "gpt-6.3-astra",
		"endpoint": "POST /v1/responses",
		"auth_index": "auth-idx-1",
		"source": "alice@example.com",
		"input_tokens": 120,
		"output_tokens": 45,
		"reasoning_tokens": 12,
		"cached_tokens": 10,
		"latency_ms": 842,
		"failed": false,
		"traffic_kind": "business",
		"logical_request_id": "log-req-1",
		"attempt_id": "att-1",
		"boot_id": "boot-1",
		"business_seq": 42,
		"response_observation": {
			"schema_version": 1,
			"transport": "sse",
			"request_top_p_source": "default",
			"response_top_p": 0.98,
			"response_model": "gpt-6.3-astra-2026",
			"service_tier": "default",
			"safety_buffering_enabled": true,
			"safety_buffering_faster_model": "gpt-fast",
			"cf_ray": "987654321-SJC",
			"observed_at_ms": 1798106400000
		}
	}`

	baselineEvent, err := usage.NormalizeRaw([]byte(basePayload))
	if err != nil {
		t.Fatalf("NormalizeRaw baseline: %v", err)
	}

	db := newTestStore(t)
	mgr := NewManager(testConfig(t, "auto"), db)
	sink := &captureObservationSink{}
	handler := &recordingUsageHandler{}
	var callbackObs []codexcontract.ResponseObservationRecord
	mgr.SetObservationSink(sink)
	mgr.SetUsageEventHandler(handler)
	mgr.SetObservationServerIDResolver(func() string { return "srv-wave2" })
	mgr.SetPassiveObservationHandler(func(_ context.Context, obs codexcontract.ResponseObservationRecord) {
		callbackObs = append(callbackObs, obs)
	})

	if err := mgr.processItemsForRunWithOutcome(context.Background(), RuntimeConfig{}, []string{withWave2Payload}, "src-1", "http", false, nil); err != nil {
		t.Fatalf("processItemsForRunWithOutcome: %v", err)
	}

	events, err := db.RecentEvents(context.Background(), 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("RecentEvents: len=%d err=%v", len(events), err)
	}
	if events[0].EventHash != baselineEvent.EventHash {
		t.Fatalf("EventHash mismatch: got %q, want %q", events[0].EventHash, baselineEvent.EventHash)
	}
	if len(handler.events) != 1 {
		t.Fatalf("HandleUsageEvents len=%d, want 1", len(handler.events))
	}
	if handler.events[0].EventHash != baselineEvent.EventHash {
		t.Fatalf("handler EventHash mismatch: got %q, want %q", handler.events[0].EventHash, baselineEvent.EventHash)
	}
	if handler.events[0].RawJSON != baselineEvent.RawJSON {
		t.Fatalf("RawJSON mismatch:\ngot:  %s\nwant: %s", handler.events[0].RawJSON, baselineEvent.RawJSON)
	}

	if len(sink.observations) != 1 || len(callbackObs) != 1 {
		t.Fatalf("observations=%d callbacks=%d, want 1/1", len(sink.observations), len(callbackObs))
	}
	obs := sink.observations[0]
	if obs.ServerID != "srv-wave2" || obs.BootID != "boot-1" || obs.AttemptID != "att-1" || obs.LogicalRequestID != "log-req-1" {
		t.Fatalf("unexpected observation identity: %#v", obs)
	}
	if !obs.TopPComparable || !obs.TopPAnomalous {
		t.Fatalf("expected TopPComparable=true TopPAnomalous=true for default top_p=0.98, got %#v", obs)
	}
	if obs.CFRayPop != "SJC" || obs.SafetyBufferingEnabled == nil || !*obs.SafetyBufferingEnabled {
		t.Fatalf("unexpected observation metadata: %#v", obs)
	}
	if len(sink.costItems) != 0 {
		t.Fatalf("business traffic should not emit TaskCostItem, got %d", len(sink.costItems))
	}
}

func TestWave2TopPComparabilityAndNonFatalSinkError(t *testing.T) {
	clientTopPPayload := `{
		"request_id": "req-client-topp",
		"timestamp": "2026-12-24T10:01:00Z",
		"provider": "codex",
		"model": "gpt-6.3-astra",
		"endpoint": "POST /v1/responses",
		"input_tokens": 10,
		"output_tokens": 5,
		"attempt_id": "att-client",
		"boot_id": "boot-1",
		"response_observation": {
			"schema_version": 1,
			"request_top_p": 0.5,
			"request_top_p_source": "client",
			"response_top_p": 0.5
		}
	}`
	normalDefaultPayload := `{
		"request_id": "req-default-ok",
		"timestamp": "2026-12-24T10:02:00Z",
		"provider": "codex",
		"model": "gpt-6.3-astra",
		"endpoint": "POST /v1/responses",
		"input_tokens": 10,
		"output_tokens": 5,
		"attempt_id": "att-default-ok",
		"boot_id": "boot-1",
		"response_observation": {
			"schema_version": 1,
			"response_top_p": 1.000000000001
		}
	}`
	payloadRuleTopPPayload := `{
		"request_id": "req-rule-topp",
		"timestamp": "2026-12-24T10:03:00Z",
		"provider": "codex",
		"model": "gpt-6.3-astra",
		"endpoint": "POST /v1/responses",
		"input_tokens": 10,
		"output_tokens": 5,
		"attempt_id": "att-rule",
		"boot_id": "boot-1",
		"response_observation": {
			"schema_version": 1,
			"request_top_p": 0.9,
			"request_top_p_source": "payload_rule",
			"response_top_p": 0.9
		}
	}`

	db := newTestStore(t)
	mgr := NewManager(testConfig(t, "auto"), db)
	// 模拟 Trial Hold / 表未就绪返回错误：绝不可阻塞主业务事件入库。
	sink := &captureObservationSink{obsErr: errors.New("trial hold uninitialized")}
	mgr.SetObservationSink(sink)

	if err := mgr.processItemsForRunWithOutcome(context.Background(), RuntimeConfig{}, []string{clientTopPPayload, normalDefaultPayload, payloadRuleTopPPayload}, "src-1", "http", false, nil); err != nil {
		t.Fatalf("processItemsForRunWithOutcome must stay non-fatal on sink error: %v", err)
	}

	events, err := db.RecentEvents(context.Background(), 10)
	if err != nil || len(events) != 3 {
		t.Fatalf("expected 3 business usage events despite sink error, got len=%d err=%v", len(events), err)
	}
	if len(sink.observations) != 3 {
		t.Fatalf("expected 3 observations, got %d", len(sink.observations))
	}
	// client 显式指定 top_p=0.5：不可比，不判异常。
	if sink.observations[0].TopPComparable || sink.observations[0].TopPAnomalous {
		t.Fatalf("client top_p should not be comparable/anomalous: %#v", sink.observations[0])
	}
	// 默认未传 top_p 且返回 1.0+1e-12（在 1e-9 容差内）：可比，正常。
	if !sink.observations[1].TopPComparable || sink.observations[1].TopPAnomalous {
		t.Fatalf("default top_p within 1e-9 of 1.0 should be comparable and non-anomalous: %#v", sink.observations[1])
	}
	// payload_rule 显式覆写 top_p=0.9：不可比，不判异常。
	if sink.observations[2].TopPComparable || sink.observations[2].TopPAnomalous {
		t.Fatalf("payload_rule top_p should not be comparable/anomalous: %#v", sink.observations[2])
	}
}

func TestWave2ActiveTrafficIsolatedFromBusinessUsageAndHandler(t *testing.T) {
	activationPayload := `{
		"request_id": "req-act-1",
		"timestamp": "2026-12-24T10:05:00Z",
		"provider": "codex",
		"model": "gpt-6.3-astra",
		"auth_index": "auth-1",
		"traffic_kind": "activation",
		"run_id": "run-act-1",
		"step_id": "activate",
		"attempt_id": "att-act-1",
		"boot_id": "boot-1",
		"input_tokens": 15,
		"output_tokens": 6,
		"latency_ms": 320,
		"failed": true,
		"fail_status_code": 429,
		"fail_body": "{\"error\":{\"type\":\"usage_limit_reached\",\"resets_in_seconds\":60}}"
	}`
	probePayload := `{
		"request_id": "req-probe-1",
		"timestamp": "2026-12-24T10:06:00Z",
		"provider": "codex",
		"model": "gpt-6.3-astra",
		"auth_index": "auth-1",
		"traffic_kind": "probe",
		"run_id": "run-probe-1",
		"step_id": "text",
		"attempt_id": "att-probe-1",
		"boot_id": "boot-1",
		"input_tokens": 14,
		"output_tokens": 7,
		"latency_ms": 410,
		"status_code": 200,
		"response_observation": {
			"schema_version": 1,
			"request_top_p_source": "default",
			"response_top_p": 0.98
		}
	}`

	db := newTestStore(t)
	mgr := NewManager(testConfig(t, "auto"), db)
	sink := &captureObservationSink{}
	handler := &recordingUsageHandler{}
	var passiveCallbacks int
	mgr.SetObservationSink(sink)
	mgr.SetUsageEventHandler(handler)
	mgr.SetObservationServerIDResolver(func() string { return "srv-wave2" })
	mgr.SetPassiveObservationHandler(func(_ context.Context, _ codexcontract.ResponseObservationRecord) {
		passiveCallbacks++
	})

	if err := mgr.processItemsForRunWithOutcome(context.Background(), RuntimeConfig{}, []string{activationPayload, probePayload}, "src-1", "http", false, nil); err != nil {
		t.Fatalf("processItemsForRunWithOutcome: %v", err)
	}

	// 主业务 usage_events 表必须 0 条，UsageEventHandler 必须 0 次触发，被动降智回调必须 0 次触发。
	count, _, err := db.Counts(context.Background())
	if err != nil || count != 0 {
		t.Fatalf("active traffic polluted usage_events: count=%d err=%v", count, err)
	}
	if len(handler.events) != 0 {
		t.Fatalf("active traffic reached HandleUsageEvents: len=%d", len(handler.events))
	}
	if passiveCallbacks != 0 {
		t.Fatalf("active activation/probe traffic must NOT trigger passive observation callback; got %d", passiveCallbacks)
	}

	// 主动成本表必须准确记录 2 条（activation + probe），且 probe 的 response_observation 也已落表。
	if len(sink.costItems) != 2 {
		t.Fatalf("costItems len=%d, want 2", len(sink.costItems))
	}
	if sink.costItems[0].TrafficKind != "activation" || sink.costItems[0].HTTPStatus != 429 || sink.costItems[0].TotalTokens != 21 {
		t.Fatalf("unexpected activation cost item: %#v", sink.costItems[0])
	}
	if sink.costItems[1].TrafficKind != "probe" || sink.costItems[1].HTTPStatus != 200 || sink.costItems[1].TotalTokens != 21 {
		t.Fatalf("unexpected probe cost item: %#v", sink.costItems[1])
	}
	if len(sink.observations) != 1 || !sink.observations[0].TopPAnomalous {
		t.Fatalf("expected 1 anomalous observation from probe payload, got %#v", sink.observations)
	}
}
