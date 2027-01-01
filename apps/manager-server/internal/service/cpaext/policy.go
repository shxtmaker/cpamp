package cpaext

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/sqliteutil"
)

const (
	// EnvExtWriteMode 控制全局扩展写入模式：observe（默认，失败关闭）或 guarded（受保护写）。
	EnvExtWriteMode = "CPAMP_EXT_WRITE_MODE"
	// EnvExtEnabledActions 控制 guarded 模式下允许的逗号分隔扩展写动作白名单。
	EnvExtEnabledActions = "CPAMP_EXT_ENABLED_ACTIONS"
)

// WriteMode 表示 Manager 扩展全局写入总闸模式。
type WriteMode string

const (
	// WriteModeObserve 为失败关闭的只读观测模式，保证全路径零远端扩展写请求。
	WriteModeObserve WriteMode = "observe"
	// WriteModeGuarded 为受保护写入模式，仅放行白名单内且通过全部前置门禁的写动作。
	WriteModeGuarded WriteMode = "guarded"
)

// ExtAction 表示受 Manager 写入总闸细粒度控制的扩展动作类别。
type ExtAction string

const (
	// 受 CPAMP_EXT_ENABLED_ACTIONS 白名单显式控制的 4 类自动/写动作：
	ActionQuotaAuto   ExtAction = "quota_auto"
	ActionProbeAuto   ExtAction = "probe_auto"
	ActionAutoRecover ExtAction = "auto_recover"
	ActionGroupWrite  ExtAction = "group_write"

	// 受控停用（封存撤销）、受控 OAuth 写入与只读对账显式建模，同样受写冻结、身份与世代校验约束：
	ActionControlledDisable ExtAction = "controlled_disable"
	ActionOAuthWrite        ExtAction = "oauth_write"
	ActionReconcile         ExtAction = "reconcile"
)

// WritePolicy 封装解析后的扩展全局写入模式与动作白名单（默认失败关闭为 observe + 空集合）。
type WritePolicy struct {
	Mode                   WriteMode
	EnabledActions         map[ExtAction]bool
	AllowControlledDisable bool
	InvalidMode            bool
	IgnoredActionTokens    []string
}

// DefaultWritePolicy 返回失败关闭的默认写入策略：observe 模式 + 空动作白名单。
func DefaultWritePolicy() WritePolicy {
	return WritePolicy{
		Mode:                   WriteModeObserve,
		EnabledActions:         map[ExtAction]bool{},
		AllowControlledDisable: false,
	}
}

// WritePolicyFromEnv 从环境变量 CPAMP_EXT_WRITE_MODE 与 CPAMP_EXT_ENABLED_ACTIONS 解析写入策略。
// 缺失、空值或任意非法值一律失败关闭为 observe + 空允许集。
func WritePolicyFromEnv() WritePolicy {
	return ParseWritePolicy(os.Getenv(EnvExtWriteMode), os.Getenv(EnvExtEnabledActions))
}

// ParseWritePolicy 严格解析写入模式与动作白名单：
// - 仅精确值 "guarded"（忽略首尾空白与大小写）进入 guarded 模式，其余一切值失败关闭为 observe；
// - 白名单仅接受 {quota_auto, probe_auto, auto_recover, group_write}，未知 token 安全忽略且绝不授予额外权限。
func ParseWritePolicy(modeRaw, actionsRaw string) WritePolicy {
	policy := DefaultWritePolicy()
	trimmedMode := strings.ToLower(strings.TrimSpace(modeRaw))
	switch trimmedMode {
	case "", string(WriteModeObserve):
		policy.Mode = WriteModeObserve
		policy.AllowControlledDisable = false
	case string(WriteModeGuarded):
		policy.Mode = WriteModeGuarded
		policy.AllowControlledDisable = true
	default:
		policy.Mode = WriteModeObserve
		policy.AllowControlledDisable = false
		policy.InvalidMode = true
	}

	if strings.TrimSpace(actionsRaw) != "" {
		for _, part := range strings.Split(actionsRaw, ",") {
			token := strings.ToLower(strings.TrimSpace(part))
			if token == "" {
				continue
			}
			switch ExtAction(token) {
			case ActionQuotaAuto, ActionProbeAuto, ActionAutoRecover, ActionGroupWrite:
				policy.EnabledActions[ExtAction(token)] = true
			default:
				policy.IgnoredActionTokens = append(policy.IgnoredActionTokens, token)
			}
		}
	}
	return policy
}

// GuardedWritePolicy 构造显式 guarded 模式策略，仅开放传入的合法白名单动作（自动允许受控停用）。
func GuardedWritePolicy(actions ...ExtAction) WritePolicy {
	policy := WritePolicy{
		Mode:                   WriteModeGuarded,
		EnabledActions:         make(map[ExtAction]bool, len(actions)),
		AllowControlledDisable: true,
	}
	for _, a := range actions {
		switch a {
		case ActionQuotaAuto, ActionProbeAuto, ActionAutoRecover, ActionGroupWrite:
			policy.EnabledActions[a] = true
		}
	}
	return policy
}

// AllGuardedWritePolicy 构造包含全部 4 项动作白名单的 guarded 策略（供测试 guarded 路径使用）。
func AllGuardedWritePolicy() WritePolicy {
	return GuardedWritePolicy(ActionQuotaAuto, ActionProbeAuto, ActionAutoRecover, ActionGroupWrite)
}

// Normalized 返回规范化且失败关闭的 WritePolicy 副本（零值结构体安全归约到 observe + 空集）。
func (p WritePolicy) Normalized() WritePolicy {
	out := WritePolicy{
		Mode:                WriteModeObserve,
		EnabledActions:      make(map[ExtAction]bool, len(p.EnabledActions)),
		InvalidMode:         p.InvalidMode,
		IgnoredActionTokens: append([]string(nil), p.IgnoredActionTokens...),
	}
	if strings.EqualFold(strings.TrimSpace(string(p.Mode)), string(WriteModeGuarded)) {
		out.Mode = WriteModeGuarded
		out.AllowControlledDisable = p.AllowControlledDisable
		for k, enabled := range p.EnabledActions {
			if !enabled {
				continue
			}
			switch k {
			case ActionQuotaAuto, ActionProbeAuto, ActionAutoRecover, ActionGroupWrite:
				out.EnabledActions[k] = true
			}
		}
	}
	return out
}

// AllowsAction 判定写入策略是否放行指定动作，并返回拒绝原因。
func (p WritePolicy) AllowsAction(action ExtAction) (bool, string) {
	norm := p.Normalized()
	if action == ActionReconcile {
		return true, ""
	}
	if norm.Mode != WriteModeGuarded {
		return false, ReasonWriteModeObserve
	}
	switch action {
	case ActionControlledDisable:
		if norm.AllowControlledDisable {
			return true, ""
		}
		return false, ReasonActionNotEnabled
	case ActionOAuthWrite:
		// 受控 OAuth 会话/导入由操作员显式发起，在 guarded 模式下放行且受完整身份/代次/冻结门禁约束；
		// observe 模式下已在上方统一阻断（零远端扩展写请求）。
		return true, ""
	case ActionQuotaAuto, ActionProbeAuto, ActionAutoRecover, ActionGroupWrite:
		if norm.EnabledActions[action] {
			return true, ""
		}
		return false, ReasonActionNotEnabled
	default:
		return false, ReasonActionNotEnabled
	}
}

// ComputeAllowedActions 结合写入模式、动作白名单、连接/可写态、写冻结/Trial Hold、
// 数据库就绪状态与 CPA 原始能力位，计算最终对外公布的有序 allowed_actions 列表。
func (p WritePolicy) ComputeAllowedActions(
	productComplete bool,
	schemaReady bool,
	writeFrozen bool,
	supported bool,
	identityOK bool,
	caps CapabilitiesDTO,
) []string {
	if !productComplete || !schemaReady || writeFrozen || !supported {
		return []string{}
	}
	allowed := make([]string, 0, 6)
	// 只读对账在安装完成、表就绪、非写冻结且 CPA 支持扩展时始终可用（observe 模式亦可执行只读核对）。
	allowed = append(allowed, string(ActionReconcile))

	norm := p.Normalized()
	if norm.Mode != WriteModeGuarded || !identityOK {
		sort.Strings(allowed)
		return allowed
	}

	if norm.AllowControlledDisable && caps.HasCapability(CapRuntimeLeaseV1) && caps.HasCapability(CapLeaseGuardV1) {
		allowed = append(allowed, string(ActionControlledDisable))
	}
	if caps.HasCapability(CapOAuthExtensionsV1) {
		allowed = append(allowed, string(ActionOAuthWrite))
	}
	if norm.EnabledActions[ActionQuotaAuto] && caps.HasCapability(CapQuotaReadV1) && caps.HasCapability(CapRuntimeLeaseV1) && caps.HasCapability(CapLeaseGuardV1) {
		allowed = append(allowed, string(ActionQuotaAuto))
	}
	if norm.EnabledActions[ActionProbeAuto] && caps.HasCapability(CapDiagnosticRunV1) && caps.HasCapability(CapDiagnosticBindingV1) {
		allowed = append(allowed, string(ActionProbeAuto))
	}
	if norm.EnabledActions[ActionAutoRecover] && caps.HasCapability(CapRuntimeLeaseV1) && caps.HasCapability(CapLeaseGuardV1) {
		allowed = append(allowed, string(ActionAutoRecover))
	}
	if norm.EnabledActions[ActionGroupWrite] && caps.HasCapability(CapGroupRoutingV1) && caps.HasCapability(CapGroupBindingGuardV1) {
		allowed = append(allowed, string(ActionGroupWrite))
	}
	sort.Strings(allowed)
	return allowed
}

// Uint64Ptr 返回 uint64 指针，用于在写前门禁中明确区分数值 0 与字段未提供（nil）。
func Uint64Ptr(v uint64) *uint64 {
	return &v
}

// WithSQLiteTxActive 标记当前 ctx 正在持有 SQLite 事务，禁止在其内调用 Authority.Do/DoGuardedWrite
// 或重入 ExternalSavedCredentialGate 门禁锁（底层共享 sqliteutil.WithTxActive）。
func WithSQLiteTxActive(ctx context.Context) context.Context {
	return sqliteutil.WithTxActive(ctx)
}

// IsSQLiteTxActive 返回当前 ctx 是否标记为正持有 SQLite 事务。
func IsSQLiteTxActive(ctx context.Context) bool {
	return sqliteutil.IsTxActive(ctx)
}

// WriteGuardSpec 描述一次严格扩展写操作在发送前必须全部满足的门禁条件。
type WriteGuardSpec struct {
	// Action 指定本次写操作所属动作类别（必填）。
	Action ExtAction
	// RequiredCapabilities 指定 CPA 必须具备的能力位列表。
	RequiredCapabilities []string
	// InstallationID 与 ConnectionID 为可选安装/连接锚点，非空时必须与实时姿态一致。
	InstallationID string
	ConnectionID   string
	// ExpectedServerID 与 ExpectedBootID 为已核验的权威实例标识；发送时强制写入安全请求头。
	ExpectedServerID string
	ExpectedBootID   string
	// ExpectedConnectionEpoch 为必填预期连接代次指针：nil 视为缺失前提并拒绝；
	// 指向 0 时严格校验代次必须为 0（0->1 转换将被拦截）。
	ExpectedConnectionEpoch *uint64
	// BindingRev 为可选目标绑定版本锚点。
	BindingRev string
	// ExpectedPolicyRev / ActualPolicyRev 同时非 nil 时严格校验策略代次（区分 0 与未提供）。
	ExpectedPolicyRev *uint64
	ActualPolicyRev   *uint64
	// RequirePersisted forces CPA server_id to be persisted (identity_persisted=true).
	RequirePersisted bool
	// StrictGuard attaches X-CPA-Guard: 1 after verifying headers and capabilities.
	StrictGuard bool
}

// GuardedWriteAuthority 由生产 *Authority 实现，提供统一的严格写前校验与受保护写入入口。
type GuardedWriteAuthority interface {
	GatewayExtensionAuthority
	WritePolicy() WritePolicy
	LastConfirmedAtMS() int64
	GuardWrite(ctx context.Context, spec WriteGuardSpec) (AuthoritySnapshot, error)
	DoGuardedWrite(ctx context.Context, spec WriteGuardSpec, req ManagementRequest) (ManagementResponse, error)
}

// SanitizeWriteHeaders clones caller headers and strips Authorization, Host,
// X-CPA-SERVER-ID, X-CPA-Boot-ID, and X-CPA-Guard so untrusted callers cannot
// spoof identity or guard flags. Verified server/boot IDs are then re-attached.
func SanitizeWriteHeaders(src http.Header, verifiedServerID, verifiedBootID string) http.Header {
	out := make(http.Header, len(src)+3)
	for k, vals := range src {
		if strings.EqualFold(k, "Authorization") ||
			strings.EqualFold(k, "Host") ||
			strings.EqualFold(k, HeaderServerID) ||
			strings.EqualFold(k, HeaderBootID) ||
			strings.EqualFold(k, HeaderGuard) {
			continue
		}
		for _, v := range vals {
			out.Add(k, v)
		}
	}
	if sid := strings.TrimSpace(verifiedServerID); sid != "" {
		out.Set(HeaderServerID, sid)
	}
	if bid := strings.TrimSpace(verifiedBootID); bid != "" {
		out.Set(HeaderBootID, bid)
	}
	return out
}

// SanitizeWriteHeadersWithGuard applies SanitizeWriteHeaders and attaches
// X-CPA-Guard: 1 when strictGuard is true.
func SanitizeWriteHeadersWithGuard(src http.Header, verifiedServerID, verifiedBootID string, strictGuard bool) http.Header {
	out := SanitizeWriteHeaders(src, verifiedServerID, verifiedBootID)
	if strictGuard {
		out.Set(HeaderGuard, HeaderGuardStrict)
	}
	return out
}

// IsGuardedWriteMode 判断权威实例当前是否处于 guarded 写入模式。
// 未实现策略查询的测试桩视为允许测试继续按其自身 WriteAllowed 语义裁决。
func IsGuardedWriteMode(auth GatewayExtensionAuthority) bool {
	if auth == nil {
		return false
	}
	if pa, ok := auth.(interface{ WritePolicy() WritePolicy }); ok {
		return pa.WritePolicy().Normalized().Mode == WriteModeGuarded
	}
	return true
}

// IsActionAllowedByPolicy 快速判定当前权威策略是否允许指定动作（不触发网络请求）。
func IsActionAllowedByPolicy(auth GatewayExtensionAuthority, action ExtAction) bool {
	if auth == nil {
		return false
	}
	if pa, ok := auth.(interface{ WritePolicy() WritePolicy }); ok {
		allowed, _ := pa.WritePolicy().AllowsAction(action)
		return allowed
	}
	return true
}

// GuardWrite 对任意 GatewayExtensionAuthority 执行统一写前校验（不发送写请求）。
// 当 auth 实现 GuardedWriteAuthority 时直接走 *Authority 的实时门禁；
// 对自定义测试替身或包装器同样强制执行 SQLite 事务、写冻结、写入模式/动作白名单、能力、身份与代次校验。
func GuardWrite(ctx context.Context, auth GatewayExtensionAuthority, spec WriteGuardSpec) (AuthoritySnapshot, error) {
	if IsSQLiteTxActive(ctx) {
		return AuthoritySnapshot{}, ErrSQLiteTxActive
	}
	if auth == nil {
		return AuthoritySnapshot{}, ErrAuthorityNotConfigured
	}
	if ga, ok := auth.(GuardedWriteAuthority); ok {
		return ga.GuardWrite(ctx, spec)
	}
	return fallbackGuardWrite(ctx, auth, spec)
}

// DoGuardedWrite 通过统一严格写前门禁发送扩展写请求，并在出站前强制附加已核验的
// X-CPA-SERVER-ID 与 X-CPA-Boot-ID 安全头。
func DoGuardedWrite(ctx context.Context, auth GatewayExtensionAuthority, spec WriteGuardSpec, req ManagementRequest) (ManagementResponse, error) {
	if IsSQLiteTxActive(ctx) {
		return ManagementResponse{}, ErrSQLiteTxActive
	}
	if auth == nil {
		return ManagementResponse{}, ErrAuthorityNotConfigured
	}
	if ga, ok := auth.(GuardedWriteAuthority); ok {
		return ga.DoGuardedWrite(ctx, spec, req)
	}
	snap, err := fallbackGuardWrite(ctx, auth, spec)
	if err != nil {
		return ManagementResponse{}, err
	}
	reqCopy := req
	reqCopy.Headers = SanitizeWriteHeadersWithGuard(req.Headers, firstNonEmptyString(snap.ServerID, spec.ExpectedServerID), firstNonEmptyString(snap.BootID, spec.ExpectedBootID), spec.StrictGuard)
	return auth.Do(ctx, reqCopy)
}

func fallbackGuardWrite(ctx context.Context, auth GatewayExtensionAuthority, spec WriteGuardSpec) (AuthoritySnapshot, error) {
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return AuthoritySnapshot{}, ErrWriteFrozen
	}
	if spec.Action == "" || spec.Action == ActionReconcile {
		return AuthoritySnapshot{}, ErrActionNotEnabled
	}
	if spec.ExpectedConnectionEpoch == nil {
		return AuthoritySnapshot{}, fmt.Errorf("%w: expected_connection_epoch is required", ErrMissingPrecondition)
	}
	if spec.ExpectedPolicyRev != nil && spec.ActualPolicyRev != nil && *spec.ExpectedPolicyRev != *spec.ActualPolicyRev {
		return AuthoritySnapshot{}, fmt.Errorf("%w: expected=%d actual=%d", ErrPolicyRevMismatch, *spec.ExpectedPolicyRev, *spec.ActualPolicyRev)
	}
	if pa, ok := auth.(interface{ WritePolicy() WritePolicy }); ok {
		allowed, reason := pa.WritePolicy().AllowsAction(spec.Action)
		if !allowed {
			if reason == ReasonWriteModeObserve {
				return AuthoritySnapshot{}, ErrWriteModeObserve
			}
			return AuthoritySnapshot{}, fmt.Errorf("%w: %s", ErrActionNotEnabled, spec.Action)
		}
	}
	if allowed, reason := auth.WriteAllowed(ctx); !allowed {
		switch strings.TrimSpace(reason) {
		case ReasonTrialHoldActive, TrialHoldUninitializedStatus:
			return AuthoritySnapshot{}, ErrWriteFrozen
		case ReasonWriteModeObserve:
			return AuthoritySnapshot{}, ErrWriteModeObserve
		case ReasonIdentityNotPersisted:
			return AuthoritySnapshot{}, ErrIdentityNotPersisted
		case ReasonServerIDMismatch:
			return AuthoritySnapshot{}, ErrServerIDMismatch
		default:
			return AuthoritySnapshot{}, fmt.Errorf("%w: %s", ErrWriteBlockedByPolicy, reason)
		}
	}
	snap, err := auth.Snapshot(ctx)
	if err != nil {
		return AuthoritySnapshot{}, err
	}
	if snap.WriteMode != "" {
		if snap.WriteMode != WriteModeGuarded {
			return snap, ErrWriteModeObserve
		}
		if len(snap.AllowedActions) > 0 && !snap.HasAllowedAction(spec.Action) {
			return snap, fmt.Errorf("%w: %s", ErrActionNotEnabled, spec.Action)
		}
	}
	if !snap.Writable {
		if snap.ReadOnlyReason == ReasonWriteModeObserve {
			return snap, ErrWriteModeObserve
		}
		if snap.ReadOnlyReason == ReasonTrialHoldActive || snap.ReadOnlyReason == TrialHoldUninitializedStatus {
			return snap, ErrWriteFrozen
		}
		if snap.ReadOnlyReason == ReasonIdentityNotPersisted {
			return snap, ErrIdentityNotPersisted
		}
		return snap, fmt.Errorf("%w: %s", ErrWriteBlockedByPolicy, snap.ReadOnlyReason)
	}
	if spec.RequirePersisted && (!snap.IdentityPersisted || strings.TrimSpace(snap.ServerID) == "") {
		return snap, ErrIdentityNotPersisted
	}
	if spec.InstallationID != "" && snap.InstallationID != "" && snap.InstallationID != spec.InstallationID {
		return snap, fmt.Errorf("%w: installation_id mismatch expected=%q actual=%q", ErrGenerationMismatch, spec.InstallationID, snap.InstallationID)
	}
	if spec.ConnectionID != "" && snap.ConnectionID != "" && snap.ConnectionID != spec.ConnectionID {
		return snap, fmt.Errorf("%w: connection_id mismatch expected=%q actual=%q", ErrGenerationMismatch, spec.ConnectionID, snap.ConnectionID)
	}
	expectedTuple := GenerationTuple{
		ServerID:           spec.ExpectedServerID,
		IdentityPersisted:  spec.RequirePersisted,
		BootID:             spec.ExpectedBootID,
		ConnectionEpoch:    *spec.ExpectedConnectionEpoch,
		HasConnectionEpoch: true,
	}
	actualTuple := GenerationTuple{
		ServerID:           snap.ServerID,
		IdentityPersisted:  snap.IdentityPersisted,
		BootID:             snap.BootID,
		ConnectionEpoch:    snap.ConnectionEpoch,
		HasConnectionEpoch: true,
	}
	if err := ValidateGeneration(expectedTuple, actualTuple, spec.RequirePersisted); err != nil {
		return snap, err
	}
	for _, capKey := range spec.RequiredCapabilities {
		if capKey != "" && !snap.Capabilities.HasCapability(capKey) {
			return snap, fmt.Errorf("%w: %s", ErrRequiredCapability, capKey)
		}
	}
	return snap, nil
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// IsWritePolicyError 判断错误是否由写入总闸（observe / 动作未启用 / 写冻结）拦截所致。
func IsWritePolicyError(err error) bool {
	return errors.Is(err, ErrWriteBlockedByPolicy) || errors.Is(err, ErrWriteFrozen)
}
