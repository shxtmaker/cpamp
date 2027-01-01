// Package providerquota 实现多维额度与积分归一化采集引擎、AES-256-GCM 独立凭据加密、
// Singleflight/并发限速/429 退避调度、分来源真值表评估、滞回防抖与 Lease Outbox 续撤器。
// 本包与 internal/worker/rate_limit_auto_disable.go 严格物理隔离，绝不触碰原生冷却或禁用标志。
package providerquota

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

const (
	KindBalance = "balance"
	KindCredits = "credits"
	KindWindow  = "window"
	KindTokens  = "tokens"
	KindCost    = "cost"

	PoolPrimary = "primary"
	PoolAddon   = "addon"
	PoolBonus   = "bonus"
	PoolPaid    = "paid"
	PoolShared  = "shared"
	PoolKey     = "key"
	PoolTool    = "tool"

	MetricStatusNormal    = "normal"
	MetricStatusWarning   = "warning"
	MetricStatusExhausted = "exhausted"
	MetricStatusUnknown   = "unknown"
	MetricStatusUnlimited = "unlimited"

	SnapshotStatusOK                     = "ok"
	SnapshotStatusStale                  = "stale"
	SnapshotStatusError                  = "error"
	SnapshotStatusBindingUnverified      = "binding_unverified"
	SnapshotStatusUnconfigured           = "unconfigured"
	SnapshotStatusUnsupported            = "unsupported"
	SnapshotStatusTrialHoldUninitialized = "trial_hold_uninitialized"

	AutoActionNone         = "none"
	AutoActionCooldown     = "cooldown"
	AutoActionDeprioritize = "deprioritize"

	SourceAuto              = "auto"
	SourceDisabled          = "disabled"
	SourceDeepSeek          = "deepseek"
	SourceSiliconFlow       = "siliconflow"
	SourceMoonshot          = "moonshot"
	SourceOpenRouter        = "openrouter"
	SourceOpenRouterAccount = "openrouter-account"
	SourceOpenCode          = "opencode"
	SourceOpenCodeAllowance = "opencode-allowance"
	SourceCommandCode       = "commandcode"
	SourceFireworks         = "fireworks"
	SourceOpenDesign        = "opendesign"
	SourceNewAPIToken       = "newapi-token"
	SourceNewAPIUser        = "newapi-user"
	SourceZhipu             = "zhipu"
	SourceSubscription      = "subscription"

	MinPollIntervalSec     = 30
	DefaultPollIntervalSec = 300
	MaxPollIntervalSec     = 3600

	DefaultConsecutiveSamples = 2
)

var (
	ErrInvalidConfig     = errors.New("providerquota: invalid quota configuration")
	ErrUnsupportedSource = errors.New("providerquota: unsupported quota source")
	ErrSchemaMismatch    = errors.New("providerquota: upstream quota schema mismatch")
	ErrBindingUnverified = errors.New("providerquota: target binding_rev unverified or missing")
)

// QuotaMetricItem 为归一化多维额度/积分指标，与 apps/web/src/types/extensions.ts 对齐。
// 注意区分 nil（未知）、"0"（实测零值）与 Unlimited=true（显式无限）。
type QuotaMetricItem struct {
	Key               string   `json:"key"`
	Label             string   `json:"label,omitempty"`
	Kind              string   `json:"kind"`
	Pool              string   `json:"pool,omitempty"`
	Currency          string   `json:"currency,omitempty"`
	Unit              string   `json:"unit,omitempty"`
	Period            string   `json:"period,omitempty"`
	Total             *string  `json:"total,omitempty"`
	Used              *string  `json:"used,omitempty"`
	Remaining         *string  `json:"remaining,omitempty"`
	UsedPercent       *float64 `json:"used_percent,omitempty"`
	Unlimited         bool     `json:"unlimited,omitempty"`
	ResetAtMS         *int64   `json:"reset_at_ms,omitempty"`
	ResetAfterSeconds *int64   `json:"reset_after_seconds,omitempty"`
	ExpiresAtMS       *int64   `json:"expires_at_ms,omitempty"`
	ModelScope        string   `json:"model_scope,omitempty"`
	Status            string   `json:"status"`
	Note              string   `json:"note,omitempty"`
}

// ProviderQuotaKeyBreakdown 描述多 Key 提供商下单个 Key 的独立快照状态。
type ProviderQuotaKeyBreakdown struct {
	TargetID  string            `json:"target_id"`
	Label     string            `json:"label"`
	AuthIndex string            `json:"auth_index,omitempty"`
	Status    string            `json:"status"`
	Stale     bool              `json:"stale,omitempty"`
	Metrics   []QuotaMetricItem `json:"metrics"`
}

// LeaseBadge 展示当前目标关联的活跃运行时租约徽章。
type LeaseBadge struct {
	Action           string `json:"action"`
	Source           string `json:"source"`
	Reason           string `json:"reason"`
	ExpiresAtMS      int64  `json:"expires_at_ms,omitempty"`
	Suppressed       bool   `json:"suppressed,omitempty"`
	SuppressedReason string `json:"suppressed_reason,omitempty"`
}

// ProviderQuotaSnapshot 为面向前端抽屉卡片与列表摘要的完整额度快照 DTO。
type ProviderQuotaSnapshot struct {
	TargetKind     string                      `json:"target_kind"`
	TargetID       string                      `json:"target_id"`
	BindingRev     string                      `json:"binding_rev,omitempty"`
	Source         string                      `json:"source"`
	Status         string                      `json:"status"`
	Stale          bool                        `json:"stale"`
	CanSumKeys     *bool                       `json:"can_sum_keys,omitempty"`
	CheckedAtMS    int64                       `json:"checked_at_ms,omitempty"`
	LastSuccessMS  int64                       `json:"last_success_at_ms,omitempty"`
	NextRefreshMS  int64                       `json:"next_refresh_at_ms,omitempty"`
	ErrorCode      string                      `json:"error_code,omitempty"`
	ErrorMessage   string                      `json:"error_message,omitempty"`
	Note           string                      `json:"note,omitempty"`
	CompactSummary string                      `json:"compact_summary,omitempty"`
	LeaseBadge     *LeaseBadge                 `json:"lease_badge,omitempty"`
	Metrics        []QuotaMetricItem           `json:"metrics"`
	KeyBreakdowns  []ProviderQuotaKeyBreakdown `json:"key_breakdowns,omitempty"`
}

// ThresholdConfig 定义耗尽判定阈值、滞回恢复阈值与连续样本防抖次数。
type ThresholdConfig struct {
	MinRemaining               string   `json:"min_remaining,omitempty"`
	MaxUsedPercent             *float64 `json:"max_used_percent,omitempty"`
	RecoveryRemaining          string   `json:"recovery_remaining,omitempty"`
	RecoveryUsedPercent        *float64 `json:"recovery_used_percent,omitempty"`
	ConsecutiveSamples         int      `json:"consecutive_samples,omitempty"`
	AllowSingleSampleHardBlock bool     `json:"allow_single_sample_hard_block,omitempty"`
	Currency                   string   `json:"currency,omitempty"`
}

// ProviderQuotaConfig is the quota configuration DTO exposed by the API and service layer
// (never carries plaintext credentials).
type ProviderQuotaConfig struct {
	TargetKind       string           `json:"target_kind"`
	TargetID         string           `json:"target_id"`
	Source           string           `json:"source"`
	ScopeKey         string           `json:"scope_key,omitempty"`
	Enabled          bool             `json:"enabled"`
	PollIntervalSec  int              `json:"poll_interval_sec"`
	AutoAction       string           `json:"auto_action"`
	Threshold        *ThresholdConfig `json:"threshold,omitempty"`
	HasSecret        bool             `json:"has_secret,omitempty"`
	SecretUpdatedAt  int64            `json:"secret_updated_at_ms,omitempty"`
	SecretRefID      string           `json:"secret_ref_id,omitempty"`
	CustomEndpoint   string           `json:"custom_endpoint,omitempty"`
	AccountID        string           `json:"account_id,omitempty"`
	WorkspaceID      string           `json:"workspace_id,omitempty"`
	ExtraConfig      map[string]any   `json:"extra_config,omitempty"`
	PolicyRev        uint64           `json:"policy_rev,omitempty"`
	PreviousSource   string           `json:"previous_source,omitempty"`
	PreviousScopeKey string           `json:"previous_scope_key,omitempty"`
}

// SaveConfigResult captures the persisted config together with any source-replacement
// disable and fencing outcomes.
type SaveConfigResult struct {
	Config          ProviderQuotaConfig   `json:"config"`
	Fence           *FenceResult          `json:"fence,omitempty"`
	FencePending    bool                  `json:"fence_pending"`
	DisabledConfigs []ProviderQuotaConfig `json:"disabled_configs,omitempty"`
}

// SecretMetadata 仅回显独立查账凭据的配置状态与更新时间，绝不输出明文。
type SecretMetadata struct {
	SecretRefID       string `json:"secret_ref_id"`
	TargetID          string `json:"target_id,omitempty"`
	Source            string `json:"source"`
	HasSecret         bool   `json:"has_secret"`
	SecretUpdatedAtMS int64  `json:"secret_updated_at_ms"`
}

// FetchResult captures one normalized quota collection result.
// ObservedAtMS carries the upstream observation timestamp when known (0 if the
// source does not provide one); CollectedAtMS records when Manager completed
// the HTTP round-trip; JobID and SampleID uniquely identify the sample without
// faking timestamps or treating cached/replayed responses as fresh evidence.
type FetchResult struct {
	Source            string
	TargetKind        string
	TargetID          string
	BindingRev        string
	JobID             string
	SampleID          string
	ObservedAtMS      int64
	CollectedAtMS     int64
	InnerHTTPStatus   int
	RetryAfterSeconds int
	Complete          bool
	HardBlock         bool
	CanSumKeys        bool
	WalletID          string
	ErrorCode         string
	ErrorMessage      string
	Metrics           []QuotaMetricItem
	Metadata          map[string]any
}

// ValidateConfig 校验配置字段与轮询范围（30-3600s，默认 300s）。
func ValidateConfig(cfg *ProviderQuotaConfig) error {
	if cfg == nil {
		return fmt.Errorf("%w: config is nil", ErrInvalidConfig)
	}
	cfg.TargetKind = strings.TrimSpace(cfg.TargetKind)
	cfg.TargetID = strings.TrimSpace(cfg.TargetID)
	cfg.Source = strings.ToLower(strings.TrimSpace(cfg.Source))
	cfg.AutoAction = strings.ToLower(strings.TrimSpace(cfg.AutoAction))
	cfg.PreviousSource = strings.ToLower(strings.TrimSpace(cfg.PreviousSource))
	cfg.PreviousScopeKey = strings.TrimSpace(cfg.PreviousScopeKey)
	if cfg.TargetKind == "" {
		cfg.TargetKind = "provider"
	}
	switch cfg.TargetKind {
	case "provider", "key", "oauth_pool", "auth":
	default:
		return fmt.Errorf("%w: unsupported target_kind %q", ErrInvalidConfig, cfg.TargetKind)
	}
	if cfg.TargetID == "" {
		return fmt.Errorf("%w: target_id is required", ErrInvalidConfig)
	}
	if cfg.Source == "" {
		cfg.Source = SourceDisabled
	}
	if !IsKnownSource(cfg.Source) {
		return fmt.Errorf("%w: %q", ErrUnsupportedSource, cfg.Source)
	}
	// Disabled source always normalizes polling off and auto_action to none.
	if cfg.Source == SourceDisabled {
		cfg.Enabled = false
		cfg.AutoAction = AutoActionNone
	}
	if cfg.PollIntervalSec == 0 {
		cfg.PollIntervalSec = DefaultPollIntervalSec
	}
	if cfg.PollIntervalSec < MinPollIntervalSec || cfg.PollIntervalSec > MaxPollIntervalSec {
		return fmt.Errorf("%w: poll_interval_sec must be between %d and %d", ErrInvalidConfig, MinPollIntervalSec, MaxPollIntervalSec)
	}
	if cfg.AutoAction == "" {
		cfg.AutoAction = AutoActionNone
	}
	switch cfg.AutoAction {
	case AutoActionNone, AutoActionCooldown, AutoActionDeprioritize:
	default:
		return fmt.Errorf("%w: unsupported auto_action %q", ErrInvalidConfig, cfg.AutoAction)
	}
	if cfg.Threshold != nil {
		if cfg.Threshold.MinRemaining != "" {
			if _, err := ParseDecimal(cfg.Threshold.MinRemaining); err != nil {
				return fmt.Errorf("%w: invalid threshold.min_remaining: %v", ErrInvalidConfig, err)
			}
		}
		if cfg.Threshold.RecoveryRemaining != "" {
			if _, err := ParseDecimal(cfg.Threshold.RecoveryRemaining); err != nil {
				return fmt.Errorf("%w: invalid threshold.recovery_remaining: %v", ErrInvalidConfig, err)
			}
		}
		if cfg.Threshold.MaxUsedPercent != nil && (*cfg.Threshold.MaxUsedPercent < 0 || *cfg.Threshold.MaxUsedPercent > 100) {
			return fmt.Errorf("%w: threshold.max_used_percent must be within [0,100]", ErrInvalidConfig)
		}
		if cfg.Threshold.RecoveryUsedPercent != nil && (*cfg.Threshold.RecoveryUsedPercent < 0 || *cfg.Threshold.RecoveryUsedPercent > 100) {
			return fmt.Errorf("%w: threshold.recovery_used_percent must be within [0,100]", ErrInvalidConfig)
		}
		if cfg.Threshold.ConsecutiveSamples < 0 || cfg.Threshold.ConsecutiveSamples > 10 {
			return fmt.Errorf("%w: threshold.consecutive_samples must be within [0,10]", ErrInvalidConfig)
		}
	}
	if cfg.Source == SourceOpenDesign && strings.TrimSpace(cfg.WorkspaceID) == "" {
		return fmt.Errorf("%w: opendesign requires workspace_id", ErrInvalidConfig)
	}
	if cfg.CustomEndpoint != "" {
		if _, err := ValidateCustomEndpointURL(cfg.CustomEndpoint); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
	}
	if len(cfg.ExtraConfig) > 0 {
		for k := range cfg.ExtraConfig {
			lower := strings.ToLower(strings.TrimSpace(k))
			if lower == "test_origin" || strings.HasPrefix(lower, "test_") || strings.HasPrefix(lower, "__") {
				return fmt.Errorf("%w: extra_config key %q is forbidden", ErrInvalidConfig, k)
			}
		}
	}
	return nil
}

// IsKnownSource 判断来源标识是否属于已支持的 4 大类或订阅扩展。
func IsKnownSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case SourceAuto, SourceDisabled,
		SourceDeepSeek, SourceSiliconFlow, SourceMoonshot,
		SourceOpenRouter, SourceOpenRouterAccount,
		SourceOpenCode, SourceOpenCodeAllowance,
		SourceCommandCode, SourceFireworks, SourceOpenDesign,
		SourceNewAPIToken, SourceNewAPIUser, SourceZhipu,
		SourceSubscription:
		return true
	default:
		_, ok := LookupSubscriptionProvider(source)
		return ok
	}
}

// IsPollableSource reports whether source is a valid active polling adapter
// (strictly excluding "disabled", empty, and unrecognized source identifiers).
func IsPollableSource(source string) bool {
	norm := strings.ToLower(strings.TrimSpace(source))
	if norm == "" || norm == SourceDisabled {
		return false
	}
	return IsKnownSource(norm)
}

// IsSharedWalletSource 判断来源是否属于同账户多 Key 共享钱包（汇总时禁止重复相加）。
func IsSharedWalletSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case SourceDeepSeek, SourceSiliconFlow, SourceMoonshot,
		SourceOpenRouterAccount, SourceNewAPIUser, SourceZhipu,
		SourceOpenDesign, SourceSubscription:
		return true
	default:
		_, ok := LookupSubscriptionProvider(source)
		return ok
	}
}

// --- 十进制定点精确算术辅助函数（基于 math/big.Rat，零浮点误差） ---

// ParseDecimal 解析十进制定点数字字符串为 *big.Rat。
func ParseDecimal(raw string) (*big.Rat, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty decimal string")
	}
	if strings.Contains(trimmed, "/") {
		return nil, fmt.Errorf("invalid decimal string %q", raw)
	}
	r, ok := new(big.Rat).SetString(trimmed)
	if !ok {
		return nil, fmt.Errorf("invalid decimal string %q", raw)
	}
	return r, nil
}

// FormatDecimal 将 *big.Rat 格式化为去尾零的规范十进制定点字符串（最多保留 8 位小数）。
func FormatDecimal(r *big.Rat) string {
	if r == nil {
		return ""
	}
	if r.Sign() == 0 {
		return "0"
	}
	s := r.FloatString(8)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	if s == "-0" || s == "" {
		return "0"
	}
	return s
}

// DecimalPtr 返回规范十进制字符串指针。
func DecimalPtr(r *big.Rat) *string {
	if r == nil {
		return nil
	}
	s := FormatDecimal(r)
	return &s
}

// MustDecimalPtrFromString 解析字符串并返回规范十进制指针，无效返回 nil。
func DecimalPtrFromString(raw string) *string {
	r, err := ParseDecimal(raw)
	if err != nil {
		return nil
	}
	return DecimalPtr(r)
}

// DecimalAdd 精确计算 a + b。
func DecimalAdd(a, b *big.Rat) *big.Rat {
	out := new(big.Rat)
	if a != nil {
		out.Add(out, a)
	}
	if b != nil {
		out.Add(out, b)
	}
	return out
}

// DecimalSub 精确计算 a - b。
func DecimalSub(a, b *big.Rat) *big.Rat {
	out := new(big.Rat)
	if a != nil {
		out.Set(a)
	}
	if b != nil {
		out.Sub(out, b)
	}
	return out
}

// DecimalZero 返回零值 *big.Rat。
func DecimalZero() *big.Rat {
	return big.NewRat(0, 1)
}
