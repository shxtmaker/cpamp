package cpaext

// 本文件冻结 Wave 2 与 CLIProxyAPI /v8/management/extensions/diagnostic-runs、
// /v8/management/extensions/coverage 及主计费明细 response_observation 对齐的通信 DTO。

const (
	// 服务端不可伪造流量分类常量。
	TrafficKindBusiness   = "business"
	TrafficKindActivation = "activation"
	TrafficKindProbe      = "probe"

	// 诊断任务类型与受控模板版本常量。
	DiagnosticKindActivation            = "activation"
	DiagnosticKindProbeText             = "probe_text"
	DiagnosticKindProbeAudio            = "probe_audio"
	DiagnosticTemplateCodexActivationV1 = "codex_activation_v1"
	DiagnosticTemplateCodexProbeTextV1  = "codex_probe_text_v1"
	DiagnosticTemplateCodexProbeAudioV1 = "codex_probe_audio_v1"

	// 诊断执行状态常量。
	DiagnosticStatusPending   = "pending"
	DiagnosticStatusRunning   = "running"
	DiagnosticStatusSucceeded = "succeeded"
	DiagnosticStatusFailed    = "failed"
	DiagnosticStatusYielded   = "yielded"
	DiagnosticStatusConflict  = "conflict"

	// 请求 top_p 来源常量。
	TopPSourceDefault     = "default"
	TopPSourceClient      = "client"
	TopPSourcePayloadRule = "payload_rule"
)

// ResponseObservationDTO 对应 CLIProxyAPI usage.ResponseObservation（版本化 v1）。
type ResponseObservationDTO struct {
	SchemaVersion            int      `json:"schema_version"`
	Transport                string   `json:"transport,omitempty"`
	RequestTopP              *float64 `json:"request_top_p,omitempty"`
	RequestTopPSource        string   `json:"request_top_p_source,omitempty"`
	ResponseTopP             *float64 `json:"response_top_p,omitempty"`
	ResponseModel            string   `json:"response_model,omitempty"`
	ServiceTier              string   `json:"service_tier,omitempty"`
	SafetyBufferingEnabled   *bool    `json:"safety_buffering_enabled,omitempty"`
	SafetyBufferingFastModel string   `json:"safety_buffering_faster_model,omitempty"`
	CFRay                    string   `json:"cf_ray,omitempty"`
	CFRayPop                 string   `json:"cf_ray_pop,omitempty"`
	ResponseID               string   `json:"response_id,omitempty"`
	Status                   string   `json:"status,omitempty"`
	Truncated                bool     `json:"truncated,omitempty"`
	ObservedAtUnixMS         int64    `json:"observed_at_ms,omitempty"`
}

// DiagnosticRunRequestDTO 对应 CPA POST /v8/management/extensions/diagnostic-runs 请求。
type DiagnosticRunRequestDTO struct {
	RunID           string `json:"run_id"`
	StepID          string `json:"step_id"`
	Kind            string `json:"kind"`
	TemplateVersion string `json:"template_version"`
	TargetKind      string `json:"target_kind"`
	TargetID        string `json:"target_id"`
	BindingRev      string `json:"binding_rev,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
	AudioDataURI    string `json:"audio_data_uri,omitempty"`
	YieldOnInFlight bool   `json:"yield_on_in_flight,omitempty"`
}

// DiagnosticRunUsageDTO 对应单步受控诊断请求的 Token 用量。
type DiagnosticRunUsageDTO struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ReasoningTokens int64 `json:"reasoning_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

// DiagnosticRunResponseDTO 对应 CPA POST/GET /v8/management/extensions/diagnostic-runs 响应。
type DiagnosticRunResponseDTO struct {
	ID                 string                  `json:"id"`
	RunID              string                  `json:"run_id"`
	StepID             string                  `json:"step_id"`
	ServerID           string                  `json:"server_id"`
	BootID             string                  `json:"boot_id"`
	Kind               string                  `json:"kind"`
	TemplateVersion    string                  `json:"template_version"`
	TrafficKind        string                  `json:"traffic_kind"`
	TargetKind         string                  `json:"target_kind"`
	TargetID           string                  `json:"target_id"`
	BindingRev         string                  `json:"binding_rev,omitempty"`
	BindingDrifted     bool                    `json:"binding_drifted,omitempty"`
	ObservedBindingRev string                  `json:"observed_binding_rev,omitempty"`
	AuthID             string                  `json:"auth_id,omitempty"`
	Model              string                  `json:"model,omitempty"`
	Status             string                  `json:"status"`
	YieldedReason      string                  `json:"yielded_reason,omitempty"`
	InnerHTTPStatus    int                     `json:"inner_http_status,omitempty"`
	ErrorCode          string                  `json:"error_code,omitempty"`
	ErrorMessage       string                  `json:"error_message,omitempty"`
	ResponseText       string                  `json:"response_text,omitempty"`
	LatencyMS          int64                   `json:"latency_ms,omitempty"`
	Usage              *DiagnosticRunUsageDTO  `json:"usage,omitempty"`
	Observation        *ResponseObservationDTO `json:"observation,omitempty"`
	StartedAtUnixMS    int64                   `json:"started_at_ms"`
	FinishedAtMS       int64                   `json:"finished_at_ms,omitempty"`
}

// CoverageWindowDTO 对应 CPA GET /v8/management/extensions/coverage 单个已完成窗口。
type CoverageWindowDTO struct {
	WindowStartUnixMS int64  `json:"window_start_ms"`
	WindowEndUnixMS   int64  `json:"window_end_ms"`
	FirstSeq          uint64 `json:"first_seq"`
	LastSeq           uint64 `json:"last_seq"`
	ExpectedCount     uint64 `json:"expected_count"`
	Complete          bool   `json:"complete"`
}

// CoverageResponseDTO 对应 CPA GET /v8/management/extensions/coverage 响应。
type CoverageResponseDTO struct {
	ServerID          string              `json:"server_id"`
	BootID            string              `json:"boot_id"`
	CurrentSeq        uint64              `json:"current_seq"`
	GeneratedAtUnixMS int64               `json:"generated_at_ms"`
	Windows           []CoverageWindowDTO `json:"windows"`
}
