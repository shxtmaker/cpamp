package collector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

// wave2ExtensionKeys 定义仅由 Wave 2 采集路径消费、必须在 usage.NormalizeRaw 之前
// 精确剥离的扩展字段白名单，保证原生业务事件的 EventHash 与 RawJSON 100% 一致。
var wave2ExtensionKeys = []string{
	"response_observation",
	"traffic_kind",
	"logical_request_id",
	"attempt_id",
	"boot_id",
	"business_seq",
}

// SetObservationSink 注入可选的 Wave 2 观测与主动成本写入接口（避免循环依赖）。
func (m *Manager) SetObservationSink(sink codexcontract.ObservationSink) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.observationSink = sink
	m.mu.Unlock()
}

// SetPassiveObservationHandler 注入可选的被动流观测回调（例如触发 codexprobe 质量评估）。
func (m *Manager) SetPassiveObservationHandler(fn func(context.Context, codexcontract.ResponseObservationRecord)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onPassiveObservation = fn
	m.mu.Unlock()
}

// SetObservationServerIDResolver 注入可选的 CPA server_id 解析器，在原始载荷未携带 server_id 时补齐。
func (m *Manager) SetObservationServerIDResolver(fn func() string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.observationServerIDFn = fn
	m.mu.Unlock()
}

func (m *Manager) wave2Hooks() (
	codexcontract.ObservationSink,
	func(context.Context, codexcontract.ResponseObservationRecord),
	func() string,
) {
	if m == nil {
		return nil, nil, nil
	}
	m.mu.Lock()
	sink := m.observationSink
	cb := m.onPassiveObservation
	srvFn := m.observationServerIDFn
	m.mu.Unlock()
	return sink, cb, srvFn
}

// processWave2Payload 在 usage.NormalizeRaw 之前按白名单解析并剥离 Wave 2 扩展字段：
//   - 若载荷存在 response_observation：构造 ResponseObservationRecord（计算 TopPComparable 与 TopPAnomalous）
//     并异步/非致命写入 ObservationSink 与被动回调（Trial Hold / 表未就绪时绝不阻塞主业务采集）；
//   - 若 traffic_kind 为 "activation" 或 "probe"：将主动任务成本写入 RecordTaskCostItem，返回 activeTask=true，
//     由调用方直接跳过入队 batch.events，彻底隔离主业务账单与限流封号逻辑；
//   - 若为普通业务事件：仅删除 6 个 Wave 2 扩展字段并保留全部原生字段原始字节，保证 EventHash 100% 零变化。
func (m *Manager) processWave2Payload(ctx context.Context, _ RuntimeConfig, payload string) (cleaned string, activeTask bool) {
	if !containsAnyWave2Key(payload) {
		return payload, false
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &fields); err != nil || fields == nil {
		return payload, false
	}

	hasAny := false
	for _, key := range wave2ExtensionKeys {
		if _, ok := fields[key]; ok {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return payload, false
	}

	trafficKindRaw := unmarshalJSONString(fields["traffic_kind"])
	trafficKind := strings.ToLower(strings.TrimSpace(trafficKindRaw))
	logicalRequestID := unmarshalJSONString(fields["logical_request_id"])
	attemptID := unmarshalJSONString(fields["attempt_id"])
	bootID := unmarshalJSONString(fields["boot_id"])
	obsRaw, hasObs := fields["response_observation"]

	isActive := trafficKind == cpaext.TrafficKindActivation || trafficKind == cpaext.TrafficKindProbe
	sink, passiveCB, serverIDFn := m.wave2Hooks()

	resolveServerID := func() string {
		if srv := unmarshalJSONString(fields["server_id"]); srv != "" {
			return srv
		}
		if serverIDFn != nil {
			return strings.TrimSpace(serverIDFn())
		}
		return ""
	}

	// 1. 提取并发送 response_observation（非致命：Trial Hold / 表未就绪不影响主采集）。
	// 注意：仅真实业务流量触发被动降智观测回调（passiveCB）；activation/probe 主动流量绝不误触发被动回调。
	if hasObs && !isJSONNull(obsRaw) {
		var dto cpaext.ResponseObservationDTO
		if err := json.Unmarshal(obsRaw, &dto); err == nil {
			rec := buildResponseObservationRecord(
				payload, fields, dto, resolveServerID(), bootID, attemptID, logicalRequestID, trafficKind, m.nowMS(),
			)
			if sink != nil {
				_ = sink.RecordResponseObservation(ctx, rec)
			}
			if passiveCB != nil && !isActive {
				passiveCB(ctx, rec)
			}
		}
	}

	// 2. 主动任务流量（activation / probe）仅记录独立任务成本表，绝不进入主业务 usage_events 或 HandleUsageEvents。
	if isActive {
		if sink != nil {
			costItem := buildTaskCostItemRecord(
				payload, fields, resolveServerID(), bootID, attemptID, trafficKind, m.nowMS(),
			)
			_ = sink.RecordTaskCostItem(ctx, costItem)
		}
		return "", true
	}

	// 3. 白名单剥离 Wave 2 扩展字段，其余原生字段保持 json.RawMessage 原样无损重建。
	for _, key := range wave2ExtensionKeys {
		delete(fields, key)
	}
	rebuilt, err := json.Marshal(fields)
	if err != nil {
		return payload, false
	}
	return string(rebuilt), false
}

func containsAnyWave2Key(payload string) bool {
	return strings.Contains(payload, `"response_observation"`) ||
		strings.Contains(payload, `"traffic_kind"`) ||
		strings.Contains(payload, `"logical_request_id"`) ||
		strings.Contains(payload, `"attempt_id"`) ||
		strings.Contains(payload, `"boot_id"`) ||
		strings.Contains(payload, `"business_seq"`)
}

func buildResponseObservationRecord(
	rawPayload string,
	fields map[string]json.RawMessage,
	dto cpaext.ResponseObservationDTO,
	serverID, bootID, attemptID, logicalRequestID, trafficKind string,
	nowMS int64,
) codexcontract.ResponseObservationRecord {
	if trafficKind == "" {
		trafficKind = cpaext.TrafficKindBusiness
	}
	reqSource := strings.ToLower(strings.TrimSpace(dto.RequestTopPSource))
	topPComparable := reqSource == "" || reqSource == cpaext.TopPSourceDefault
	if reqSource == "" {
		reqSource = cpaext.TopPSourceDefault
	}
	topPAnomalous := topPComparable && dto.ResponseTopP != nil && math.Abs(*dto.ResponseTopP-1.0) >= 1e-9

	schemaVersion := dto.SchemaVersion
	if schemaVersion <= 0 {
		schemaVersion = 1
	}

	authID := firstRawString(fields, "auth_id", "authId")
	authIndex := firstRawString(fields, "auth_index", "authIndex", "AuthIndex")
	provider := firstRawString(fields, "provider", "type", "auth_type", "authType")
	model := firstRawString(fields, "resolved_model", "resolvedModel", "model", "requested_model", "requestedModel")
	responseModel := strings.TrimSpace(dto.ResponseModel)
	if responseModel == "" {
		responseModel = firstRawString(fields, "response_model", "responseModel")
	}
	serviceTier := strings.TrimSpace(dto.ServiceTier)
	if serviceTier == "" {
		serviceTier = firstRawString(fields, "response_service_tier", "responseServiceTier", "service_tier", "serviceTier")
	}

	targetKind := firstRawString(fields, "target_kind", "targetKind")
	targetID := firstRawString(fields, "target_id", "targetId")
	if targetID == "" {
		switch {
		case authID != "":
			targetKind = "auth"
			targetID = authID
		case authIndex != "":
			targetKind = "auth"
			targetID = authIndex
		case provider != "":
			targetKind = "provider"
			targetID = provider
		}
	}

	if attemptID == "" {
		attemptID = firstNonEmptyStr(logicalRequestID, firstRawString(fields, "request_id", "requestId", "id"))
	}
	if attemptID == "" {
		sum := sha256.Sum256([]byte(rawPayload))
		attemptID = "obs-" + hex.EncodeToString(sum[:12])
	}

	cfRay := strings.TrimSpace(dto.CFRay)
	cfRayPop := strings.TrimSpace(dto.CFRayPop)
	if cfRayPop == "" && cfRay != "" {
		if idx := strings.LastIndex(cfRay, "-"); idx >= 0 && idx+1 < len(cfRay) {
			cfRayPop = strings.TrimSpace(cfRay[idx+1:])
		}
	}

	httpStatus := extractHTTPStatus(fields)
	observedAtMS := dto.ObservedAtUnixMS
	if observedAtMS <= 0 {
		observedAtMS = extractTimestampMS(fields, nowMS)
	}

	return codexcontract.ResponseObservationRecord{
		ServerID:                 serverID,
		BootID:                   bootID,
		AttemptID:                attemptID,
		LogicalRequestID:         logicalRequestID,
		TrafficKind:              trafficKind,
		TargetKind:               targetKind,
		TargetID:                 targetID,
		AuthID:                   authID,
		AuthIndex:                authIndex,
		Provider:                 provider,
		Model:                    model,
		ResponseModel:            responseModel,
		Transport:                strings.TrimSpace(dto.Transport),
		SchemaVersion:            schemaVersion,
		RequestTopP:              cloneFloat64Ptr(dto.RequestTopP),
		RequestTopPSource:        reqSource,
		ResponseTopP:             cloneFloat64Ptr(dto.ResponseTopP),
		TopPComparable:           topPComparable,
		TopPAnomalous:            topPAnomalous,
		ServiceTier:              serviceTier,
		SafetyBufferingEnabled:   cloneBoolPtr(dto.SafetyBufferingEnabled),
		SafetyBufferingFastModel: strings.TrimSpace(dto.SafetyBufferingFastModel),
		CFRay:                    cfRay,
		CFRayPop:                 cfRayPop,
		HTTPStatus:               httpStatus,
		ObservedAtMS:             observedAtMS,
	}
}

func buildTaskCostItemRecord(
	rawPayload string,
	fields map[string]json.RawMessage,
	serverID, bootID, attemptID, trafficKind string,
	nowMS int64,
) codexcontract.TaskCostItemRecord {
	runID := firstRawString(fields, "run_id", "runId")
	stepID := firstRawString(fields, "step_id", "stepId")
	authID := firstRawString(fields, "auth_id", "authId")
	authIndex := firstRawString(fields, "auth_index", "authIndex", "AuthIndex")
	provider := firstRawString(fields, "provider", "type", "auth_type", "authType")
	targetKind := firstRawString(fields, "target_kind", "targetKind")
	targetID := firstRawString(fields, "target_id", "targetId")
	if targetID == "" {
		switch {
		case authID != "":
			targetKind = "auth"
			targetID = authID
		case authIndex != "":
			targetKind = "auth"
			targetID = authIndex
		case provider != "":
			targetKind = "provider"
			targetID = provider
		}
	}

	inputTokens := extractTokenInt(fields, "input_tokens", "inputTokens", "prompt_tokens", "promptTokens")
	outputTokens := extractTokenInt(fields, "output_tokens", "outputTokens", "completion_tokens", "completionTokens")
	reasoningTokens := extractTokenInt(fields, "reasoning_tokens", "reasoningTokens")
	totalTokens := extractTokenInt(fields, "total_tokens", "totalTokens", "total")
	if totalTokens <= 0 {
		totalTokens = inputTokens + outputTokens
	}

	itemID := firstNonEmptyStr(attemptID, firstRawString(fields, "request_id", "requestId", "id"))
	if itemID == "" {
		sum := sha256.Sum256([]byte(rawPayload))
		itemID = "cost-" + hex.EncodeToString(sum[:12])
	}

	return codexcontract.TaskCostItemRecord{
		ItemID:          itemID,
		ServerID:        serverID,
		BootID:          bootID,
		TrafficKind:     trafficKind,
		RunID:           runID,
		StepID:          stepID,
		AttemptID:       attemptID,
		TargetKind:      targetKind,
		TargetID:        targetID,
		Model:           firstRawString(fields, "resolved_model", "resolvedModel", "model", "requested_model", "requestedModel"),
		InputTokens:     inputTokens,
		OutputTokens:    outputTokens,
		ReasoningTokens: reasoningTokens,
		TotalTokens:     totalTokens,
		LatencyMS:       firstRawInt(fields, "latency_ms", "latencyMs", "duration_ms", "durationMs"),
		HTTPStatus:      extractHTTPStatus(fields),
		CreatedAtMS:     extractTimestampMS(fields, nowMS),
	}
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed == "" || trimmed == "null"
}

func unmarshalJSONString(raw json.RawMessage) string {
	if isJSONNull(raw) {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	return ""
}

func firstRawString(fields map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		if raw, ok := fields[k]; ok {
			if s := unmarshalJSONString(raw); s != "" {
				return s
			}
		}
	}
	return ""
}

func firstRawInt(fields map[string]json.RawMessage, keys ...string) int64 {
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok || isJSONNull(raw) {
			continue
		}
		if v, ok := parseRawInt64(raw); ok {
			return v
		}
	}
	return 0
}

func extractTokenInt(fields map[string]json.RawMessage, keys ...string) int64 {
	for _, parent := range []string{"tokens", "usage"} {
		raw, ok := fields[parent]
		if !ok || isJSONNull(raw) {
			continue
		}
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(raw, &nested); err == nil {
			if v := firstRawInt(nested, keys...); v != 0 {
				return v
			}
		}
	}
	return firstRawInt(fields, keys...)
}

func extractHTTPStatus(fields map[string]json.RawMessage) int {
	if s := firstRawInt(fields, "status_code", "statusCode", "http_status", "httpStatus", "fail_status_code", "failStatusCode"); s > 0 {
		return int(s)
	}
	if failRaw, ok := fields["fail"]; ok && !isJSONNull(failRaw) {
		var failMap map[string]json.RawMessage
		if err := json.Unmarshal(failRaw, &failMap); err == nil {
			if s := firstRawInt(failMap, "status_code", "statusCode"); s > 0 {
				return int(s)
			}
		}
	}
	var failed bool
	if raw, ok := fields["failed"]; ok {
		_ = json.Unmarshal(raw, &failed)
	}
	if failed {
		return 0
	}
	return 200
}

func extractTimestampMS(fields map[string]json.RawMessage, fallbackMS int64) int64 {
	for _, k := range []string{"timestamp", "time", "created_at", "createdAt"} {
		raw, ok := fields[k]
		if !ok || isJSONNull(raw) {
			continue
		}
		if v, ok := parseRawInt64(raw); ok && v > 0 {
			if v < 10_000_000_000 {
				v *= 1000
			}
			return v
		}
		if s := unmarshalJSONString(raw); s != "" {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
				if n < 10_000_000_000 {
					n *= 1000
				}
				return n
			}
			for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
				if parsed, err := time.Parse(layout, s); err == nil {
					return parsed.UnixMilli()
				}
			}
		}
	}
	if fallbackMS > 0 {
		return fallbackMS
	}
	return time.Now().UTC().UnixMilli()
}

func parseRawInt64(raw json.RawMessage) (int64, bool) {
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, true
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return int64(f), true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func cloneFloat64Ptr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}
