package codexprobe

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
)

const (
	// 默认探测模型与策略护栏常量。
	DefaultProbeModel            = "gpt-6.3-astra"
	DefaultHourlyBudgetPerTarget = 1
	MaxHourlyBudgetPerTarget     = 60
	DefaultScheduledIntervalMin  = 60
	MinScheduledIntervalMin      = 15
	DefaultLeaseDurationSec      = 600
	MinLeaseDurationSec          = 60
	MaxLeaseDurationSec          = providerquota.MaxLeaseTTLSeconds // 900s 硬上限

	// 质量确认门禁时间窗（3 小时）与 top_p 浮点容差。
	ConfirmationWindowMS = int64(3 * time.Hour / time.Millisecond)
	TopPEpsilon          = 1e-9

	// 单步探针预估 Token 消耗（用于预算预览）。
	EstimatedTextProbeTokens  = 21
	EstimatedAudioProbeTokens = 67

	// 文本探针细分步骤状态常量。
	TextStepStatusOK              = "ok"
	TextStepStatusTopPAnomalous   = "top_p_anomalous"
	TextStepStatusTopPMissing     = "top_p_missing"
	TextStepStatusYielded         = "yielded"
	TextStepStatusTransportOrAuth = codexcontract.ProbeVerdictTransportOrAuthError

	// 探针运行整体状态常量。
	RunStatusRunning   = "running"
	RunStatusCompleted = "completed"
	RunStatusSkipped   = "skipped"
	RunStatusFailed    = "failed"

	// 租约槽位归属常量（与额度冷却租约彻底隔离）。
	LeaseSourceCodexDegradation   = "codex_degradation"
	LeaseReasonDegradationConfirm = "gpt_degradation_confirmed"
	LeaseConstraintDegradation    = "gpt_quality_gate"

	// 处置动作记录常量。
	ActionTakenAlertOnly          = "alert_only"
	ActionTakenDeprioritize       = "deprioritize"
	ActionTakenCooldownSwitch     = "cooldown_switch"
	ActionTakenSuppressedNoAlt    = "suppressed_no_alternative"
	ActionTakenLeaseRevoked       = "lease_revoked"
	ActionTakenLeaseEnqueueFailed = "lease_enqueue_failed"
	ActionTakenBudgetExhausted    = "budget_exhausted"

	// 任务预算与步骤类型常量。
	TaskKindProbeText  = cpaext.DiagnosticKindProbeText
	TaskKindProbeAudio = cpaext.DiagnosticKindProbeAudio

	// CPA 管理接口路径常量。
	cpaDiagnosticRunsPath   = "/v8/management/extensions/diagnostic-runs"
	cpaCoveragePath         = "/v8/management/extensions/coverage"
	cpaRoutingTargetsPath   = "/v8/management/routing/targets"
	cpaRuntimeOverridesPath = "/v8/management/routing/runtime-overrides"
)

var (
	// ErrInvalidRequest 表示探针请求或策略配置参数非法。
	ErrInvalidRequest = errors.New("codexprobe: invalid request")
	// ErrBudgetExhausted 表示目标当前小时窗口的探针预算已耗尽。
	ErrBudgetExhausted = errors.New("codexprobe: hourly probe budget exhausted")
	// ErrNotFound 表示请求的探针运行记录不存在。
	ErrNotFound = errors.New("codexprobe: probe run not found")
	// ErrTrialHoldUninitialized 表示 Wave 2 扩展表在 60s Trial Hold 期间尚未创建。
	ErrTrialHoldUninitialized = errors.New("codexprobe: wave2 schema not initialized (trial hold)")
	// ErrWriteFrozen 表示当前处于 60s Trial Hold 或启动写冻结，禁止写入与主动探针。
	ErrWriteFrozen = errors.New("codexprobe: writes are frozen during trial hold")
	// ErrWriteNotAllowed 表示网关权威当前处于只读态，拒绝写入或主动探针。
	ErrWriteNotAllowed = errors.New("codexprobe: gateway authority write not allowed")
)

// WriteNotAllowedError 携带权威拒绝写入的具体只读原因。
type WriteNotAllowedError struct {
	Reason string
}

func (e *WriteNotAllowedError) Error() string {
	if e == nil || e.Reason == "" {
		return ErrWriteNotAllowed.Error()
	}
	return fmt.Sprintf("%s: %s", ErrWriteNotAllowed.Error(), e.Reason)
}

func (e *WriteNotAllowedError) Unwrap() error {
	return ErrWriteNotAllowed
}

// LeaseOutbox 冻结对接 Wave 1 providerquota.LeaseOutboxWorker 的窄接口，
// 避免强耦合具体实现并确保 *providerquota.LeaseOutboxWorker 可直接注入。
type LeaseOutbox interface {
	EnqueuePut(ctx context.Context, snap cpaext.AuthoritySnapshot, in providerquota.LeasePutInput) (extquota.LeaseSlotRecord, extquota.LeaseOutboxRecord, error)
	EnqueueDelete(ctx context.Context, snap cpaext.AuthoritySnapshot, in providerquota.LeaseDeleteInput) (extquota.LeaseSlotRecord, extquota.LeaseOutboxRecord, error)
	FlushOutbox(ctx context.Context, serverID, currentBootID string) (int, error)
}

// LeaseSlotReader 为可选窄接口（*extquota.Repository 直接实现），用于在 FlushOutbox 后
// 读取已同步的 R06 suppressed 状态及检测当前活跃的 codex_degradation 租约槽。
type LeaseSlotReader interface {
	GetLeaseSlot(ctx context.Context, serverID, slotID string) (extquota.LeaseSlotRecord, error)
	ListLeaseSlots(ctx context.Context, serverID string, activeOnly bool) ([]extquota.LeaseSlotRecord, error)
}

// leaseFencer 为可选窄接口（*providerquota.LeaseOutboxWorker 实现），用于在策略切回
// alert_only 时安全封存并撤销历史 codex_degradation 租约。
type leaseFencer interface {
	FenceAndDisable(ctx context.Context, snap cpaext.AuthoritySnapshot, req providerquota.FenceRequest) (providerquota.FenceResult, error)
	UnfenceScope(source, targetKind, targetID string)
}

// Options 配置 ProbeService 的可选运行参数与测试注入钩子。
type Options struct {
	// SlotReader 可选注入 Wave 1 *extquota.Repository，用于读取 FlushOutbox 后的 R06 抑制字段。
	SlotReader LeaseSlotReader
	// NowFunc 自定义时钟（单测可注入确定性虚拟时钟）。
	NowFunc func() time.Time
	// CoverageSyncInterval 后台覆盖率窗口同步间隔，默认 60s。
	CoverageSyncInterval time.Duration
	// ScheduleTick 后台定时巡检检查间隔，默认 30s。
	ScheduleTick time.Duration
	// DiagnosticPollInterval 诊断接口返回 202 pending/running 时的轮询间隔，默认 150ms。
	DiagnosticPollInterval time.Duration
	// DiagnosticPollMaxAttempts 诊断异步结果最大轮询次数，默认 40。
	DiagnosticPollMaxAttempts int
}

// DefaultProbePolicy 返回默认降智检测策略（默认 alert_only、默认每目标 1 轮/小时、默认模型 gpt-6.3-astra）。
func DefaultProbePolicy(serverID string) codexcontract.ProbePolicyConfig {
	return codexcontract.ProbePolicyConfig{
		ServerID:              strings.TrimSpace(serverID),
		Action:                codexcontract.ProbeActionAlertOnly,
		AutoRecheckOnPassive:  false,
		ScheduledEnabled:      false,
		ScheduledIntervalMin:  DefaultScheduledIntervalMin,
		HourlyBudgetPerTarget: DefaultHourlyBudgetPerTarget,
		DefaultModel:          DefaultProbeModel,
		AudioCapableModels:    []string{DefaultProbeModel},
		LeaseDurationSec:      DefaultLeaseDurationSec,
	}
}

// NormalizeAndValidatePolicy 校验并规范化降智检测策略配置。
func NormalizeAndValidatePolicy(policy *codexcontract.ProbePolicyConfig, serverID string) error {
	if policy == nil {
		return fmt.Errorf("%w: policy is nil", ErrInvalidRequest)
	}
	if strings.TrimSpace(policy.ServerID) == "" && strings.TrimSpace(serverID) != "" {
		policy.ServerID = strings.TrimSpace(serverID)
	}
	action := strings.ToLower(strings.TrimSpace(policy.Action))
	if action == "" {
		action = codexcontract.ProbeActionAlertOnly
	}
	switch action {
	case codexcontract.ProbeActionAlertOnly,
		codexcontract.ProbeActionDeprioritize,
		codexcontract.ProbeActionCooldownSwitch:
		policy.Action = action
	default:
		return fmt.Errorf("%w: unsupported probe action %q", ErrInvalidRequest, policy.Action)
	}

	if policy.HourlyBudgetPerTarget <= 0 {
		policy.HourlyBudgetPerTarget = DefaultHourlyBudgetPerTarget
	} else if policy.HourlyBudgetPerTarget > MaxHourlyBudgetPerTarget {
		return fmt.Errorf("%w: hourly_budget_per_target must be <= %d", ErrInvalidRequest, MaxHourlyBudgetPerTarget)
	}

	if policy.ScheduledIntervalMin <= 0 {
		policy.ScheduledIntervalMin = DefaultScheduledIntervalMin
	} else if policy.ScheduledEnabled && policy.ScheduledIntervalMin < MinScheduledIntervalMin {
		return fmt.Errorf("%w: scheduled_interval_min must be >= %d when scheduled_enabled is true", ErrInvalidRequest, MinScheduledIntervalMin)
	}

	if policy.LeaseDurationSec <= 0 {
		policy.LeaseDurationSec = DefaultLeaseDurationSec
	} else if policy.LeaseDurationSec < MinLeaseDurationSec || policy.LeaseDurationSec > MaxLeaseDurationSec {
		return fmt.Errorf("%w: lease_duration_sec must be between %d and %d", ErrInvalidRequest, MinLeaseDurationSec, MaxLeaseDurationSec)
	}

	policy.DefaultModel = strings.TrimSpace(policy.DefaultModel)
	if policy.DefaultModel == "" {
		policy.DefaultModel = DefaultProbeModel
	}

	if len(policy.AudioCapableModels) > 0 {
		seen := make(map[string]bool, len(policy.AudioCapableModels))
		cleaned := make([]string, 0, len(policy.AudioCapableModels))
		for _, m := range policy.AudioCapableModels {
			trimmed := strings.TrimSpace(m)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if seen[key] {
				continue
			}
			seen[key] = true
			cleaned = append(cleaned, trimmed)
		}
		policy.AudioCapableModels = cleaned
	} else if policy.AudioCapableModels == nil {
		policy.AudioCapableModels = []string{DefaultProbeModel}
	}

	return nil
}

// ValidateTargetSpec 校验单个降智探针目标参数（支持 auth / provider / key）。
func ValidateTargetSpec(target *codexcontract.ProbeTargetSpec) error {
	if target == nil {
		return fmt.Errorf("%w: target is required", ErrInvalidRequest)
	}
	target.TargetKind = strings.ToLower(strings.TrimSpace(target.TargetKind))
	target.TargetID = strings.TrimSpace(target.TargetID)
	target.BindingRev = strings.TrimSpace(target.BindingRev)
	target.DisplayName = strings.TrimSpace(target.DisplayName)
	target.Model = strings.TrimSpace(target.Model)

	switch target.TargetKind {
	case "auth", "provider", "key":
	default:
		return fmt.Errorf("%w: target_kind must be one of auth, provider, key (got %q)", ErrInvalidRequest, target.TargetKind)
	}
	if target.TargetID == "" {
		return fmt.Errorf("%w: target_id is required", ErrInvalidRequest)
	}
	return nil
}
