// Package codexcontract 冻结 Wave 2 Codex Plus 5h 智能激活与 GPT 降智检测
// 在仓储层（extcodex）、业务服务层（codexactivation / codexprobe）、采集器
// （collector）与 HTTP 控制器（controller/extcodex）之间共享的领域模型与接口。
package codexcontract

import "context"

// 定时模式常量（四种模式）。
const (
	ScheduleModeTimePoints  = "time_points"
	ScheduleModeInterval    = "interval"
	ScheduleModeCron        = "cron"
	ScheduleModeResetFollow = "reset_follow"
)

// 单账号策略模式常量。
const (
	AccountPolicyInherit  = "inherit"
	AccountPolicyCustom   = "custom"
	AccountPolicyDisabled = "disabled"
)

// Codex 5h 窗口识别状态机常量（对应 v2.2 第 5.2 节状态 A/B/C）。
const (
	WindowStateActiveInProgress    = "active_in_progress"
	WindowStateActiveConfirmedZero = "active_confirmed_zero"
	WindowStateUnactivatedReady    = "unactivated_ready"
	WindowStateUnknown             = "unknown"
	WindowStateSkipped             = "skipped"
)

// 激活执行状态常量。
const (
	ActivationStatusDispatching = "dispatching"
	ActivationStatusConfirmed   = "confirmed"
	ActivationStatusUncertain   = "uncertain"
	ActivationStatusSkipped     = "skipped"
	ActivationStatusYielded     = "yielded"
	ActivationStatusFailed      = "failed"
)

// 降智检测处置策略与判定结果常量。
const (
	ProbeActionAlertOnly      = "alert_only"
	ProbeActionDeprioritize   = "deprioritize"
	ProbeActionCooldownSwitch = "cooldown_switch"

	ProbeVerdictNormal               = "normal"
	ProbeVerdictSuspected            = "suspected"
	ProbeVerdictConfirmedDegraded    = "confirmed_degraded"
	ProbeVerdictTransportOrAuthError = "transport_or_auth_error"
	ProbeVerdictUnknown              = "unknown"

	AudioStatusOK                 = "ok"
	AudioStatusDegraded           = "audio_degraded"
	AudioStatusUnsupported        = "audio_unsupported"
	AudioStatusSkipped            = "skipped"
	AudioStatusTransportOrAuthErr = "transport_or_auth_error"

	DegradationBadgeNormal    = "normal"
	DegradationBadgeSuspected = "suspected"
	DegradationBadgeConfirmed = "confirmed_degraded"
	DegradationBadgeUnknown   = "unknown"
)

// ScheduleConfig 描述四种定时模式的统一参数载荷。
type ScheduleConfig struct {
	Timezone        string   `json:"timezone,omitempty"`
	TimePoints      []string `json:"time_points,omitempty"`
	WeekdaysOnly    bool     `json:"weekdays_only,omitempty"`
	IntervalMinutes int      `json:"interval_minutes,omitempty"`
	AnchorTime      string   `json:"anchor_time,omitempty"`
	CronExpression  string   `json:"cron_expression,omitempty"`
	PostResetDelayS int      `json:"post_reset_delay_sec,omitempty"`
}

// QuietHoursConfig 描述免打扰静默时段（reset_follow 顺延至活跃起点）。
type QuietHoursConfig struct {
	Enabled  bool   `json:"enabled"`
	Start    string `json:"start,omitempty"`
	End      string `json:"end,omitempty"`
	Timezone string `json:"timezone,omitempty"`
}

// ActivationSettings 描述全局 Codex Plus 5h 智能激活配置。
type ActivationSettings struct {
	ServerID                  string           `json:"server_id"`
	EmergencyStop             bool             `json:"emergency_stop"`
	Enabled                   bool             `json:"enabled"`
	AllowedPlanTypes          []string         `json:"allowed_plan_types"`
	DefaultScheduleMode       string           `json:"default_schedule_mode"`
	DefaultScheduleConfig     ScheduleConfig   `json:"default_schedule_config"`
	DefaultDailyBudget        int              `json:"default_daily_budget"`
	WeeklyUsageCeilingPercent float64          `json:"weekly_usage_ceiling_percent"`
	QuietHours                QuietHoursConfig `json:"quiet_hours"`
	Model                     string           `json:"model"`
	ReasoningEffort           string           `json:"reasoning_effort"`
	PostResetDelaySec         int              `json:"post_reset_delay_sec"`
	PolicyRev                 uint64           `json:"policy_rev"`
	UpdatedAtMS               int64            `json:"updated_at_ms"`
}

// AccountPolicy 描述单账号 Codex 激活覆盖策略与已确认周期锚点。
type AccountPolicy struct {
	ServerID                  string           `json:"server_id"`
	AccountID                 string           `json:"account_id"`
	WorkspaceID               string           `json:"workspace_id,omitempty"`
	AuthIndex                 string           `json:"auth_index,omitempty"`
	DisplayName               string           `json:"display_name,omitempty"`
	PlanType                  string           `json:"plan_type,omitempty"`
	Mode                      string           `json:"mode"`
	ScheduleMode              string           `json:"schedule_mode,omitempty"`
	ScheduleConfig            ScheduleConfig   `json:"schedule_config,omitempty"`
	DailyBudget               int              `json:"daily_budget,omitempty"`
	WeeklyUsageCeilingPercent float64          `json:"weekly_usage_ceiling_percent,omitempty"`
	QuietHours                QuietHoursConfig `json:"quiet_hours,omitempty"`
	LastConfirmedResetAtMS    int64            `json:"last_confirmed_reset_at_ms,omitempty"`
	LastWindowState           string           `json:"last_window_state,omitempty"`
	LastCheckedAtMS           int64            `json:"last_checked_at_ms,omitempty"`
	PolicyRev                 uint64           `json:"policy_rev"`
	UpdatedAtMS               int64            `json:"updated_at_ms"`
}

// ActivationLog 记录一次 Codex 激活预检、跳过或发送全生命周期日志。
type ActivationLog struct {
	LogID               string   `json:"log_id"`
	ServerID            string   `json:"server_id"`
	BillingDomain       string   `json:"billing_domain"`
	AccountID           string   `json:"account_id"`
	WorkspaceID         string   `json:"workspace_id,omitempty"`
	WindowScope         string   `json:"window_scope"`
	CycleBucket         string   `json:"cycle_bucket,omitempty"`
	DedupeKey           string   `json:"dedupe_key,omitempty"`
	RunID               string   `json:"run_id,omitempty"`
	StepID              string   `json:"step_id,omitempty"`
	TriggerSource       string   `json:"trigger_source"`
	ScheduleMode        string   `json:"schedule_mode,omitempty"`
	WindowState         string   `json:"window_state"`
	Status              string   `json:"status"`
	SkipReason          string   `json:"skip_reason,omitempty"`
	ErrorCode           string   `json:"error_code,omitempty"`
	ErrorMessage        string   `json:"error_message,omitempty"`
	ObservedUsedPercent *float64 `json:"observed_used_percent,omitempty"`
	ObservedResetAtMS   int64    `json:"observed_reset_at_ms,omitempty"`
	ConfirmedResetAtMS  int64    `json:"confirmed_reset_at_ms,omitempty"`
	WeeklyUsedPercent   *float64 `json:"weekly_used_percent,omitempty"`
	LatencyMS           int64    `json:"latency_ms,omitempty"`
	InputTokens         int64    `json:"input_tokens,omitempty"`
	OutputTokens        int64    `json:"output_tokens,omitempty"`
	CreatedAtMS         int64    `json:"created_at_ms"`
	UpdatedAtMS         int64    `json:"updated_at_ms"`
}

// ActivationSchedulePreviewRequest 请求预览定时计划或预算影响。
type ActivationSchedulePreviewRequest struct {
	ScheduleMode       string           `json:"schedule_mode"`
	ScheduleConfig     ScheduleConfig   `json:"schedule_config"`
	QuietHours         QuietHoursConfig `json:"quiet_hours,omitempty"`
	DailyBudget        int              `json:"daily_budget,omitempty"`
	AllowedPlanTypes   []string         `json:"allowed_plan_types,omitempty"`
	ConfirmedResetAtMS int64            `json:"confirmed_reset_at_ms,omitempty"`
	Count              int              `json:"count,omitempty"`
}

// ActivationSchedulePreviewResponse 返回未来触发时刻列表与预算影响预览。
type ActivationSchedulePreviewResponse struct {
	PreviewID            string   `json:"preview_id"`
	Valid                bool     `json:"valid"`
	Errors               []string `json:"errors,omitempty"`
	Warnings             []string `json:"warnings,omitempty"`
	NextFireTimesMS      []int64  `json:"next_fire_times_ms"`
	NextFireTimesISO     []string `json:"next_fire_times_iso"`
	EligibleAccounts     int      `json:"eligible_accounts"`
	EstimatedDailyCalls  int      `json:"estimated_daily_calls"`
	EstimatedDailyTokens int64    `json:"estimated_daily_tokens"`
}

// ActivationTriggerRequest 手动触发单个或多个 Codex 账号预检/激活或 uncertain 对账。
type ActivationTriggerRequest struct {
	AccountIDs    []string `json:"account_ids,omitempty"`
	ReconcileOnly bool     `json:"reconcile_only,omitempty"`
	PreviewID     string   `json:"preview_id,omitempty"`
}

// ActivationTriggerResponse 返回手动触发或对账结果摘要。
type ActivationTriggerResponse struct {
	Status  string          `json:"status"`
	Results []ActivationLog `json:"results"`
}

// ProbePolicyConfig 描述 GPT 降智主动/被动检测与处置策略。
type ProbePolicyConfig struct {
	ServerID              string   `json:"server_id"`
	Action                string   `json:"action"` // alert_only | deprioritize | cooldown_switch
	AutoRecheckOnPassive  bool     `json:"auto_recheck_on_passive"`
	ScheduledEnabled      bool     `json:"scheduled_enabled"`
	ScheduledIntervalMin  int      `json:"scheduled_interval_min"`
	HourlyBudgetPerTarget int      `json:"hourly_budget_per_target"`
	DefaultModel          string   `json:"default_model"`
	AudioCapableModels    []string `json:"audio_capable_models,omitempty"`
	LeaseDurationSec      int      `json:"lease_duration_sec"`
	PolicyRev             uint64   `json:"policy_rev"`
	UpdatedAtMS           int64    `json:"updated_at_ms"`
}

// ProbeTargetSpec 描述单个降智探针目标。
type ProbeTargetSpec struct {
	TargetKind   string `json:"target_kind"` // auth | provider | key
	TargetID     string `json:"target_id"`
	BindingRev   string `json:"binding_rev,omitempty"`
	DisplayName  string `json:"display_name,omitempty"`
	Model        string `json:"model,omitempty"`
	AudioCapable *bool  `json:"audio_capable,omitempty"`
}

// ProbeTriggerRequest 触发单目标主动双探针。
type ProbeTriggerRequest struct {
	Target        ProbeTargetSpec `json:"target"`
	TriggerSource string          `json:"trigger_source,omitempty"`
	PreviewID     string          `json:"preview_id,omitempty"`
}

// ProbeBatchTriggerRequest 触发多目标批量主动双探针。
type ProbeBatchTriggerRequest struct {
	Targets       []ProbeTargetSpec `json:"targets"`
	TriggerSource string            `json:"trigger_source,omitempty"`
	PreviewID     string            `json:"preview_id,omitempty"`
}

// ProbeBudgetPreviewRequest 预览单测或批量测试的预算与 Token 消耗。
type ProbeBudgetPreviewRequest struct {
	Targets []ProbeTargetSpec `json:"targets"`
}

// ProbeBudgetPreviewTarget 描述单个目标的预算预览。
type ProbeBudgetPreviewTarget struct {
	TargetKind      string `json:"target_kind"`
	TargetID        string `json:"target_id"`
	Model           string `json:"model"`
	AudioCapable    bool   `json:"audio_capable"`
	HourlyUsed      int    `json:"hourly_used"`
	HourlyLimit     int    `json:"hourly_limit"`
	CanRun          bool   `json:"can_run"`
	BlockedReason   string `json:"blocked_reason,omitempty"`
	EstimatedSteps  int    `json:"estimated_steps"`
	EstimatedTokens int64  `json:"estimated_tokens"`
}

// ProbeBudgetPreviewResponse 返回预算消耗预览。
type ProbeBudgetPreviewResponse struct {
	PreviewID            string                     `json:"preview_id"`
	EligibleCount        int                        `json:"eligible_count"`
	BlockedCount         int                        `json:"blocked_count"`
	TotalEstimatedSteps  int                        `json:"total_estimated_steps"`
	TotalEstimatedTokens int64                      `json:"total_estimated_tokens"`
	Targets              []ProbeBudgetPreviewTarget `json:"targets"`
}

// ProbeRunRecord 表示一次完整主动双探针自测报告记录。
type ProbeRunRecord struct {
	RunID                    string   `json:"run_id"`
	ServerID                 string   `json:"server_id"`
	BootID                   string   `json:"boot_id,omitempty"`
	TargetKind               string   `json:"target_kind"`
	TargetID                 string   `json:"target_id"`
	BindingRev               string   `json:"binding_rev,omitempty"`
	DisplayName              string   `json:"display_name,omitempty"`
	Model                    string   `json:"model"`
	TriggerSource            string   `json:"trigger_source"`
	Status                   string   `json:"status"`
	Verdict                  string   `json:"verdict"`
	TextStepStatus           string   `json:"text_step_status"`
	TextTopP                 *float64 `json:"text_top_p,omitempty"`
	TextTopPOk               *bool    `json:"text_top_p_ok,omitempty"`
	TextLatencyMS            int64    `json:"text_latency_ms"`
	TextInputTokens          int64    `json:"text_input_tokens"`
	TextOutputTokens         int64    `json:"text_output_tokens"`
	AudioCapable             bool     `json:"audio_capable"`
	AudioStepStatus          string   `json:"audio_step_status"`
	AudioReply               string   `json:"audio_reply,omitempty"`
	AudioHTTPStatus          int      `json:"audio_http_status,omitempty"`
	AudioLatencyMS           int64    `json:"audio_latency_ms"`
	AudioInputTokens         int64    `json:"audio_input_tokens"`
	AudioOutputTokens        int64    `json:"audio_output_tokens"`
	ResponseModel            string   `json:"response_model,omitempty"`
	ServiceTier              string   `json:"service_tier,omitempty"`
	SafetyBufferingEnabled   *bool    `json:"safety_buffering_enabled,omitempty"`
	SafetyBufferingFastModel string   `json:"safety_buffering_faster_model,omitempty"`
	CFRay                    string   `json:"cf_ray,omitempty"`
	CFRayPop                 string   `json:"cf_ray_pop,omitempty"`
	ActionTaken              string   `json:"action_taken,omitempty"`
	SuppressedReason         string   `json:"suppressed_reason,omitempty"`
	DetailJSON               string   `json:"detail_json,omitempty"`
	StartedAtMS              int64    `json:"started_at_ms"`
	FinishedAtMS             int64    `json:"finished_at_ms,omitempty"`
	UpdatedAtMS              int64    `json:"updated_at_ms"`
}

// TargetDegradationSummary 描述账号或提供商的当前降智状态徽章摘要。
type TargetDegradationSummary struct {
	TargetKind               string   `json:"target_kind"`
	TargetID                 string   `json:"target_id"`
	BindingRev               string   `json:"binding_rev,omitempty"`
	DisplayName              string   `json:"display_name,omitempty"`
	Model                    string   `json:"model,omitempty"`
	Badge                    string   `json:"badge"` // normal | suspected | confirmed_degraded | unknown
	BadgeReason              string   `json:"badge_reason,omitempty"`
	PassiveAnomalyCount      int      `json:"passive_anomaly_count"`
	ActiveAnomalyCount3H     int      `json:"active_anomaly_count_3h"`
	LatestTopP               *float64 `json:"latest_top_p,omitempty"`
	LatestAudioStatus        string   `json:"latest_audio_status,omitempty"`
	ServiceTier              string   `json:"service_tier,omitempty"`
	SafetyBufferingEnabled   *bool    `json:"safety_buffering_enabled,omitempty"`
	SafetyBufferingFastModel string   `json:"safety_buffering_faster_model,omitempty"`
	CFRayPop                 string   `json:"cf_ray_pop,omitempty"`
	ActiveAction             string   `json:"active_action,omitempty"`
	SuppressedReason         string   `json:"suppressed_reason,omitempty"`
	LatestRunID              string   `json:"latest_run_id,omitempty"`
	LastObservedAtMS         int64    `json:"last_observed_at_ms,omitempty"`
	LastProbedAtMS           int64    `json:"last_probed_at_ms,omitempty"`
}

// ResponseObservationRecord 表示持久化于 ext_cpa_response_observations 的观测行。
type ResponseObservationRecord struct {
	ServerID                 string   `json:"server_id"`
	BootID                   string   `json:"boot_id"`
	AttemptID                string   `json:"attempt_id"`
	LogicalRequestID         string   `json:"logical_request_id,omitempty"`
	TrafficKind              string   `json:"traffic_kind"`
	TargetKind               string   `json:"target_kind,omitempty"`
	TargetID                 string   `json:"target_id,omitempty"`
	AuthID                   string   `json:"auth_id,omitempty"`
	AuthIndex                string   `json:"auth_index,omitempty"`
	Provider                 string   `json:"provider,omitempty"`
	Model                    string   `json:"model,omitempty"`
	ResponseModel            string   `json:"response_model,omitempty"`
	Transport                string   `json:"transport,omitempty"`
	SchemaVersion            int      `json:"schema_version"`
	RequestTopP              *float64 `json:"request_top_p,omitempty"`
	RequestTopPSource        string   `json:"request_top_p_source"`
	ResponseTopP             *float64 `json:"response_top_p,omitempty"`
	TopPComparable           bool     `json:"top_p_comparable"`
	TopPAnomalous            bool     `json:"top_p_anomalous"`
	ServiceTier              string   `json:"service_tier,omitempty"`
	SafetyBufferingEnabled   *bool    `json:"safety_buffering_enabled,omitempty"`
	SafetyBufferingFastModel string   `json:"safety_buffering_faster_model,omitempty"`
	CFRay                    string   `json:"cf_ray,omitempty"`
	CFRayPop                 string   `json:"cf_ray_pop,omitempty"`
	HTTPStatus               int      `json:"http_status"`
	ObservedAtMS             int64    `json:"observed_at_ms"`
}

// CoverageWindowRecord 表示持久化于 ext_cpa_coverage_windows 的业务覆盖窗口行。
type CoverageWindowRecord struct {
	ServerID      string `json:"server_id"`
	BootID        string `json:"boot_id"`
	WindowStartMS int64  `json:"window_start_ms"`
	WindowEndMS   int64  `json:"window_end_ms"`
	FirstSeq      uint64 `json:"first_seq"`
	LastSeq       uint64 `json:"last_seq"`
	ExpectedCount uint64 `json:"expected_count"`
	ObservedCount uint64 `json:"observed_count"`
	Complete      bool   `json:"complete"`
	UpdatedAtMS   int64  `json:"updated_at_ms"`
}

// TaskBudgetRecord 表示任务预算桶计数行。
type TaskBudgetRecord struct {
	ServerID    string `json:"server_id"`
	TaskKind    string `json:"task_kind"`
	TargetID    string `json:"target_id"`
	BucketKey   string `json:"bucket_key"`
	UsedCount   int    `json:"used_count"`
	LimitCount  int    `json:"limit_count"`
	UpdatedAtMS int64  `json:"updated_at_ms"`
}

// TaskStepRecord 表示单步主动任务状态行。
type TaskStepRecord struct {
	ServerID        string `json:"server_id"`
	RunID           string `json:"run_id"`
	StepID          string `json:"step_id"`
	TaskKind        string `json:"task_kind"`
	TargetKind      string `json:"target_kind"`
	TargetID        string `json:"target_id"`
	BindingRev      string `json:"binding_rev,omitempty"`
	TemplateVersion string `json:"template_version,omitempty"`
	Status          string `json:"status"`
	InnerHTTPStatus int    `json:"inner_http_status,omitempty"`
	ErrorCode       string `json:"error_code,omitempty"`
	ErrorMessage    string `json:"error_message,omitempty"`
	ResultJSON      string `json:"result_json,omitempty"`
	StartedAtMS     int64  `json:"started_at_ms"`
	FinishedAtMS    int64  `json:"finished_at_ms,omitempty"`
	UpdatedAtMS     int64  `json:"updated_at_ms"`
}

// TaskCostItemRecord 表示独立于主业务计费账单的主动任务成本明细。
type TaskCostItemRecord struct {
	ItemID          string `json:"item_id"`
	ServerID        string `json:"server_id"`
	BootID          string `json:"boot_id,omitempty"`
	TrafficKind     string `json:"traffic_kind"`
	RunID           string `json:"run_id,omitempty"`
	StepID          string `json:"step_id,omitempty"`
	AttemptID       string `json:"attempt_id,omitempty"`
	TargetKind      string `json:"target_kind,omitempty"`
	TargetID        string `json:"target_id,omitempty"`
	Model           string `json:"model,omitempty"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	ReasoningTokens int64  `json:"reasoning_tokens"`
	TotalTokens     int64  `json:"total_tokens"`
	LatencyMS       int64  `json:"latency_ms"`
	HTTPStatus      int    `json:"http_status"`
	CreatedAtMS     int64  `json:"created_at_ms"`
}

// AuditEventRecord 表示 Wave 2 写入 ext_cpa_audit_events 的审计事件。
type AuditEventRecord struct {
	EventID      string `json:"event_id"`
	ServerID     string `json:"server_id"`
	Category     string `json:"category"`
	Action       string `json:"action"`
	ActorSession string `json:"actor_session,omitempty"`
	TargetID     string `json:"target_id,omitempty"`
	DetailJSON   string `json:"detail_json,omitempty"`
	CreatedAtMS  int64  `json:"created_at_ms"`
}

// ClaimActivationDispatchInput 描述 SQLite IMMEDIATE 事务内原子抢占激活周期与日预算的参数。
type ClaimActivationDispatchInput struct {
	Log         ActivationLog
	DailyBucket string
	DailyLimit  int
}

// ClaimActivationDispatchResult 描述原子抢占的结果。
type ClaimActivationDispatchResult struct {
	Claimed         bool
	DuplicateCycle  bool
	BudgetExhausted bool
	DailyUsed       int
	ExistingLog     *ActivationLog
}

// ObservationSink 供 collector 在剥离主计费明细中的 response_observation 与
// activation/probe 主动成本项后写入 Wave 2 独立表。
type ObservationSink interface {
	RecordResponseObservation(ctx context.Context, obs ResponseObservationRecord) error
	RecordTaskCostItem(ctx context.Context, item TaskCostItemRecord) error
}

// Store 冻结 Wave 2 SQLite 仓储接口（由 internal/repository/extcodex 实现）。
// 全部只读方法在 60s Trial Hold 写冻结且表未就绪时必须优雅返回 (empty, trialHold=true, nil) 而非 SQL 500。
type Store interface {
	ObservationSink
	IsSchemaReady(ctx context.Context) (bool, error)

	// Activation Settings & Probe Policy
	GetActivationSettings(ctx context.Context, serverID string) (ActivationSettings, bool, error)
	SaveActivationSettings(ctx context.Context, settings ActivationSettings) error
	GetProbePolicy(ctx context.Context, serverID string) (ProbePolicyConfig, bool, error)
	SaveProbePolicy(ctx context.Context, policy ProbePolicyConfig) error

	// Account Policies
	ListAccountPolicies(ctx context.Context, serverID string) ([]AccountPolicy, bool, error)
	GetAccountPolicy(ctx context.Context, serverID, accountID string) (AccountPolicy, bool, error)
	UpsertAccountPolicy(ctx context.Context, policy AccountPolicy) error
	UpdateAccountConfirmedAnchor(ctx context.Context, serverID, accountID, windowState string, confirmedResetAtMS, checkedAtMS int64) error

	// Activation Logs & Atomic Dispatch Claim
	ClaimActivationDispatch(ctx context.Context, input ClaimActivationDispatchInput) (ClaimActivationDispatchResult, error)
	UpdateActivationLog(ctx context.Context, log ActivationLog) error
	InsertActivationSkipLog(ctx context.Context, log ActivationLog) error
	ListActivationLogs(ctx context.Context, serverID, accountID string, limit int) ([]ActivationLog, bool, error)
	FindLatestConfirmedResetAtMS(ctx context.Context, serverID, accountID string) (int64, bool, error)
	ListUncertainActivationLogs(ctx context.Context, serverID string, limit int) ([]ActivationLog, bool, error)

	// Task Budgets & Steps
	GetTaskBudget(ctx context.Context, serverID, taskKind, targetID, bucketKey string) (TaskBudgetRecord, bool, error)
	ReserveTaskBudget(ctx context.Context, serverID, taskKind, targetID, bucketKey string, limit int, nowMS int64) (claimed bool, used int, err error)
	UpsertTaskStep(ctx context.Context, step TaskStepRecord) error
	GetTaskStep(ctx context.Context, serverID, runID, stepID string) (TaskStepRecord, bool, error)

	// Probe Runs, Observations & Coverage Windows
	UpsertProbeRun(ctx context.Context, run ProbeRunRecord) error
	GetProbeRun(ctx context.Context, serverID, runID string) (ProbeRunRecord, bool, error)
	ListProbeRuns(ctx context.Context, serverID, targetID string, sinceMS int64, limit int) ([]ProbeRunRecord, bool, error)
	ListResponseObservations(ctx context.Context, serverID, targetID string, sinceMS int64, limit int) ([]ResponseObservationRecord, bool, error)
	UpsertCoverageWindow(ctx context.Context, win CoverageWindowRecord) error
	ListCoverageWindows(ctx context.Context, serverID, bootID string, limit int) ([]CoverageWindowRecord, bool, error)

	// Audit Events
	InsertAuditEvent(ctx context.Context, ev AuditEventRecord) error
}

// ActivationService 冻结 Codex Plus 5h 智能激活服务接口（由 internal/service/codexactivation 实现）。
type ActivationService interface {
	GetSettings(ctx context.Context) (status string, settings ActivationSettings, err error)
	SaveSettings(ctx context.Context, settings ActivationSettings, actorSession string) (ActivationSettings, error)
	PreviewSchedule(ctx context.Context, req ActivationSchedulePreviewRequest) (ActivationSchedulePreviewResponse, error)
	ListAccountPolicies(ctx context.Context) (status string, items []AccountPolicy, err error)
	SaveAccountPolicy(ctx context.Context, policy AccountPolicy, actorSession string) (AccountPolicy, error)
	ListLogs(ctx context.Context, accountID string, limit int) (status string, items []ActivationLog, err error)
	TriggerManual(ctx context.Context, req ActivationTriggerRequest, actorSession string) (ActivationTriggerResponse, error)
	Start(ctx context.Context)
	Stop()
}

// ProbeService 冻结 GPT 降智主被动检测与处置服务接口（由 internal/service/codexprobe 实现）。
type ProbeService interface {
	GetPolicy(ctx context.Context) (status string, policy ProbePolicyConfig, err error)
	SavePolicy(ctx context.Context, policy ProbePolicyConfig, actorSession string) (ProbePolicyConfig, error)
	PreviewBudget(ctx context.Context, req ProbeBudgetPreviewRequest) (ProbeBudgetPreviewResponse, error)
	RunSingleProbe(ctx context.Context, req ProbeTriggerRequest, actorSession string) (ProbeRunRecord, error)
	RunBatchProbe(ctx context.Context, req ProbeBatchTriggerRequest, actorSession string) ([]ProbeRunRecord, error)
	ListRuns(ctx context.Context, targetID string, limit int) (status string, items []ProbeRunRecord, err error)
	GetRun(ctx context.Context, runID string) (status string, item *ProbeRunRecord, err error)
	ListTargetSummaries(ctx context.Context) (status string, items []TargetDegradationSummary, err error)
	ListObservations(ctx context.Context, targetID string, limit int) (status string, items []ResponseObservationRecord, err error)
	ListCoverageWindows(ctx context.Context, limit int) (status string, items []CoverageWindowRecord, err error)
	OnPassiveObservation(ctx context.Context, obs ResponseObservationRecord)
	Start(ctx context.Context)
	Stop()
}
