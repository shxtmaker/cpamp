package cpaext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpa"
)

const (
	// HeaderServerID 为 CPA 在响应头中返回的持久实例标识。
	HeaderServerID = "X-CPA-SERVER-ID"

	// CapabilitiesPath 为 CPA v8 扩展能力协商路径。
	CapabilitiesPath = "/v8/management/extensions/capabilities"

	// defaultManagementTimeout 为 Manager 调用 CPA v8 管理接口的默认超时。
	defaultManagementTimeout = 30 * time.Second

	// maxManagementResponseBytes 限制单次管理接口响应体上限，防止异常膨胀。
	maxManagementResponseBytes = 8 << 20

	// 常见只读原因常量。
	ReasonInstallationIncomplete = "installation_incomplete"
	ReasonTrialHoldActive        = "trial_hold_active"
	ReasonExtensionsUnsupported  = "cpa_extensions_unsupported"
	ReasonIdentityNotPersisted   = "cpa_identity_not_persisted"
	ReasonServerIDMismatch       = "cpa_server_id_mismatch"
	ReasonAuthorityUnconfigured  = "authority_unconfigured"
	ReasonWriteModeObserve       = "write_mode_observe"
	ReasonActionNotEnabled       = "action_not_enabled"
	ReasonCapabilityMissing      = "required_capability_missing"
)

var (
	// ErrInvalidManagementPath 表示请求路径不在 /v8/management/ 命名空间或存在路径穿越。
	ErrInvalidManagementPath = errors.New("cpaext: management path must stay under /v8/management/")
	// ErrAuthorityNotConfigured 表示双姿态权威尚未绑定有效网关凭据或门禁。
	ErrAuthorityNotConfigured = errors.New("cpaext: gateway extension authority is not configured")
	// ErrExternalGateMissing 表示 ModeExternal 缺少 ExternalSavedCredentialGate。
	ErrExternalGateMissing = errors.New("cpaext: external mode requires ExternalSavedCredentialGate")
	// ErrExternalEpochReadFail 表示在 ExternalSavedCredentialGate 锁内读取实时连接代次失败（严禁回退旧值）。
	ErrExternalEpochReadFail = errors.New("cpaext: failed to read live external connection epoch inside credential gate")
	// ErrIdentityNotPersisted 表示 CPA 实例未持久化 server_id（identity_persisted=false）。
	ErrIdentityNotPersisted = errors.New("cpaext: CPA server identity is not persisted")
	// ErrGenerationMismatch 表示异步任务或请求前后的实例世代发生漂移（防 A->B->A 串用）。
	ErrGenerationMismatch = errors.New("cpaext: generation anchor mismatch")
	// ErrServerIDMismatch 表示 CPA 返回的 server_id 与预期或已绑定实例不一致。
	ErrServerIDMismatch = fmt.Errorf("%w: server_id mismatch", ErrGenerationMismatch)
	// ErrBootIDMismatch 表示 CPA boot_id 发生变化（实例已重启）。
	ErrBootIDMismatch = fmt.Errorf("%w: boot_id mismatch", ErrGenerationMismatch)
	// ErrConnectionEpochMismatch 表示 Manager 连接代次发生变化。
	ErrConnectionEpochMismatch = fmt.Errorf("%w: connection_epoch mismatch", ErrGenerationMismatch)
	// ErrBindingRevMismatch 表示目标凭据/配置绑定修订号发生变化。
	ErrBindingRevMismatch = fmt.Errorf("%w: binding_rev mismatch", ErrGenerationMismatch)
	// ErrPolicyRevMismatch 表示策略修订号发生变化。
	ErrPolicyRevMismatch = fmt.Errorf("%w: policy_rev mismatch", ErrGenerationMismatch)
	// ErrWriteBlockedByPolicy 表示写操作被 Manager 全局写入总闸（observe 或未在白名单中）拦截。
	ErrWriteBlockedByPolicy = errors.New("cpaext: extension write blocked by write policy")
	// ErrWriteModeObserve 表示当前全局写入模式为 observe，禁止一切远端扩展写请求。
	ErrWriteModeObserve = fmt.Errorf("%w: write mode is observe", ErrWriteBlockedByPolicy)
	// ErrActionNotEnabled 表示当前动作未在 CPAMP_EXT_ENABLED_ACTIONS 白名单中启用。
	ErrActionNotEnabled = fmt.Errorf("%w: action not enabled in CPAMP_EXT_ENABLED_ACTIONS", ErrWriteBlockedByPolicy)
	// ErrWriteFrozen 表示当前处于写冻结或 Trial Hold 期间，禁止一切扩展写请求。
	ErrWriteFrozen = errors.New("cpaext: extension write blocked during write freeze or trial hold")
	// ErrRequiredCapability 表示 CPA 缺少当前写动作必需的能力位。
	ErrRequiredCapability = errors.New("cpaext: required CPA capability is missing")
	// ErrMissingPrecondition 表示严格写前校验缺少必填前提字段（如预期连接代次或实例标识）。
	ErrMissingPrecondition = errors.New("cpaext: required write guard precondition is missing")
	// ErrSQLiteTxActive 表示禁止在持有 SQLite 事务期间发起网络请求或重入外部凭据门禁锁。
	ErrSQLiteTxActive = errors.New("cpaext: forbidden network or external gate call while holding SQLite transaction")
)

// ManagementStatusError represents a non-2xx outer CPA management response.
// Only outer HTTP 401/403 unwrap to cpa.ErrManagementRejected /
// cpa.ErrManagementClientForbidden; inner upstream 401/403 in HTTP 200 JSON bodies
// never construct this error. Error details use the sanitized projection only
// and never store or echo raw upstream response bodies.
type ManagementStatusError struct {
	Path              string
	StatusCode        int
	Status            string
	Code              string
	RequestID         string
	Retryable         bool
	RetryAfterSeconds int
	Hint              string
	Body              string
}

// NewManagementStatusError builds a sanitized ManagementStatusError from an
// upstream response without storing the raw body.
func NewManagementStatusError(path string, statusCode int, statusText string, headers http.Header, rawBody []byte) *ManagementStatusError {
	proj := ProjectManagementError(statusCode, headers, rawBody, "", 0)
	if strings.TrimSpace(statusText) == "" {
		statusText = http.StatusText(statusCode)
	}
	return &ManagementStatusError{
		Path:              path,
		StatusCode:        statusCode,
		Status:            statusText,
		Code:              proj.Code,
		RequestID:         proj.RequestID,
		Retryable:         proj.Retryable,
		RetryAfterSeconds: proj.RetryAfterSeconds,
		Hint:              proj.Hint,
		Body:              "",
	}
}

// SanitizedProjection returns the structured, secret-free error projection.
func (e *ManagementStatusError) SanitizedProjection() SanitizedError {
	if e == nil {
		return SanitizedError{Code: "upstream_error", Hint: StaticErrorHint(0, "upstream_error")}
	}
	code := firstNonEmptyString(e.Code, normalizeFallbackCode("", e.StatusCode))
	return SanitizedError{
		Status:            e.StatusCode,
		Code:              code,
		RequestID:         e.RequestID,
		Retryable:         e.Retryable || IsRetryableHTTPStatus(e.StatusCode),
		RetryAfterSeconds: e.RetryAfterSeconds,
		Hint:              firstNonEmptyString(e.Hint, StaticErrorHint(e.StatusCode, code)),
	}
}

func (e *ManagementStatusError) Error() string {
	if e == nil {
		return ""
	}
	proj := e.SanitizedProjection()
	return fmt.Sprintf("cpaext: management %s failed with %s", e.Path, proj.Summary())
}

func (e *ManagementStatusError) Unwrap() error {
	if e == nil {
		return nil
	}
	switch e.StatusCode {
	case http.StatusUnauthorized:
		return cpa.ErrManagementRejected
	case http.StatusForbidden:
		return cpa.ErrManagementClientForbidden
	default:
		return nil
	}
}

// GenerationTuple 锚定一次扩展操作对应的完整实例与配置世代，防御 A->B->A 串用。
// HasConnectionEpoch 与 HasPolicyRev 严格区分数值 0 与“字段未提供”，防止 0->1 转换被静默绕过。
type GenerationTuple struct {
	ServerID           string `json:"server_id"`
	IdentityPersisted  bool   `json:"identity_persisted"`
	BootID             string `json:"boot_id"`
	ConnectionEpoch    uint64 `json:"connection_epoch"`
	HasConnectionEpoch bool   `json:"has_connection_epoch,omitempty"`
	BindingRev         string `json:"binding_rev,omitempty"`
	PolicyRev          uint64 `json:"policy_rev,omitempty"`
	HasPolicyRev       bool   `json:"has_policy_rev,omitempty"`
}

// ValidateGeneration 严格比对操作前后（或绑定与实测）的全套世代字段。
// requirePersisted 为 true 时，若 IdentityPersisted 为 false 则直接拒绝。
// 当 HasConnectionEpoch/HasPolicyRev 为 true 时，即使预期值为 0 也严格比对，绝不跳过 0->1 漂移。
func ValidateGeneration(expected, actual GenerationTuple, requirePersisted bool) error {
	if requirePersisted && !actual.IdentityPersisted {
		return ErrIdentityNotPersisted
	}
	if expected.ServerID != "" && actual.ServerID != expected.ServerID {
		return fmt.Errorf("%w: expected=%q actual=%q", ErrServerIDMismatch, expected.ServerID, actual.ServerID)
	}
	if expected.BootID != "" && actual.BootID != expected.BootID {
		return fmt.Errorf("%w: expected=%q actual=%q", ErrBootIDMismatch, expected.BootID, actual.BootID)
	}
	if (expected.HasConnectionEpoch || expected.ConnectionEpoch != 0) && actual.ConnectionEpoch != expected.ConnectionEpoch {
		return fmt.Errorf("%w: expected=%d actual=%d", ErrConnectionEpochMismatch, expected.ConnectionEpoch, actual.ConnectionEpoch)
	}
	if expected.BindingRev != "" && actual.BindingRev != expected.BindingRev {
		return fmt.Errorf("%w: expected=%q actual=%q", ErrBindingRevMismatch, expected.BindingRev, actual.BindingRev)
	}
	if (expected.HasPolicyRev || expected.PolicyRev != 0) && actual.PolicyRev != expected.PolicyRev {
		return fmt.Errorf("%w: expected=%d actual=%d", ErrPolicyRevMismatch, expected.PolicyRev, actual.PolicyRev)
	}
	return nil
}

// PostureState 描述双姿态权威在某一次请求快照中的拓扑、身份与凭据解析状态。
type PostureState struct {
	Mode            GatewayMode
	InstallationID  string
	ConnectionID    string
	ConnectionEpoch uint64
	ProductComplete bool

	// PinnedServerID 为可选的已绑定持久 server_id；若与实测不一致则降级只读防串用。
	PinnedServerID string

	// ModeManaged 专用：Supervisor 受管 CPA 内部管理地址与管理密钥。
	ManagedBaseURL       string
	ManagedManagementKey string

	// ModeExternal 专用：可选直接注入的外部门禁与同锁快照下的 connection_epoch 解析器。
	// 若 ExternalGate 为空，则自动从请求 ctx 中读取 cpa.ExternalSavedCredentialGateFromContext(ctx)。
	// ExternalEpochInLockFn 返回错误时必须立即阻断请求，严禁回退旧的 ConnectionEpoch。
	ExternalGate          cpa.ExternalSavedCredentialGate
	ExternalEpochInLockFn func(ctx context.Context) (uint64, error)
}

// AuthorityConfig 配置双姿态网关权威 Authority。
type AuthorityConfig struct {
	// ResolvePosture 动态读取当前安装姿态（ModeManaged / ModeExternal）与连接世代。
	ResolvePosture func(ctx context.Context) (PostureState, error)

	// SchemaReadyCheck 可选的扩展表就绪探针，用于在 60s Trial Hold 期间精准识别未建表只读态。
	SchemaReadyCheck func(ctx context.Context) (bool, error)

	// BundleIntegrityCheck verifies custom-bundle managed binary digest,
	// persisted CPA identity, and required Stage 3 capabilities on startup and
	// every snapshot/write check. Failures force effective write mode to observe.
	BundleIntegrityCheck BundleIntegrityChecker

	// WritePolicy 全局扩展写入总闸策略；零值或非法配置一律失败关闭为 observe + 空允许集。
	WritePolicy WritePolicy

	// RequireConfirmedSnapshot 为 true 时，所有严格写入前必须具备已确认的能力与身份快照（生产接线启用）。
	RequireConfirmedSnapshot bool

	// NowFunc 可选可控时钟（用于记录 last_confirmed_at_ms，单测可确定性注入）。
	NowFunc func() time.Time

	// HTTPClient 可选注入自定义 HTTP 客户端（用于测试或自定义 TLS）；生产默认禁重定向且带超时。
	HTTPClient *http.Client

	// RequestTimeout 单次管理请求超时，默认 30s。
	RequestTimeout time.Duration
}

// Authority 是 GatewayExtensionAuthority 与 GuardedWriteAuthority 的生产双姿态实现。
//   - ModeManaged：直连本地 Supervisor 受管 CPA 并携带内部管理密钥。
//   - ModeExternal：每次请求均包裹在 cpa.ExternalSavedCredentialGate 同一锁快照内获取上游 URL/Key/connection_epoch，
//     并在读取响应头时仅依据 CPA 外层状态码调用 cpa.ObserveExternalResponseStatus。
type Authority struct {
	cfg AuthorityConfig

	mu                        sync.RWMutex
	writePolicy               WritePolicy
	hasBoundIdentity          bool
	boundServerID             string
	boundConnEpoch            uint64
	hasMaxObservedEpoch       bool
	maxObservedEpoch          uint64
	lastBootID                string
	hasLastCaps               bool
	lastCaps                  CapabilitiesDTO
	lastCapsEpoch             uint64
	lastConfirmedAtMS         int64
	lastBundleIntegrityFailed bool
	lastBundleIntegrityReason string
}

// NewAuthority 构造双姿态网关扩展权威实例（默认失败关闭为 observe 写入策略）。
func NewAuthority(cfg AuthorityConfig) *Authority {
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultManagementTimeout
	}
	if cfg.NowFunc == nil {
		cfg.NowFunc = func() time.Time { return time.Now().UTC() }
	}
	normPolicy := cfg.WritePolicy.Normalized()
	cfg.WritePolicy = normPolicy
	return &Authority{
		cfg:         cfg,
		writePolicy: normPolicy,
	}
}

// WithWritePolicy 更新权威实例的写入策略并返回自身（便于测试显式配置 guarded 策略）。
func (a *Authority) WithWritePolicy(policy WritePolicy) *Authority {
	if a == nil {
		return nil
	}
	norm := policy.Normalized()
	a.mu.Lock()
	a.writePolicy = norm
	a.mu.Unlock()
	return a
}

// WritePolicy 返回当前生效的规范化写入策略。
func (a *Authority) WritePolicy() WritePolicy {
	if a == nil {
		return DefaultWritePolicy()
	}
	a.mu.RLock()
	p := a.writePolicy
	a.mu.RUnlock()
	return p.Normalized()
}

// LastConfirmedAtMS returns the Unix ms timestamp of the last confirmed
// capabilities and identity snapshot.
func (a *Authority) LastConfirmedAtMS() int64 {
	if a == nil {
		return 0
	}
	a.mu.RLock()
	ts := a.lastConfirmedAtMS
	a.mu.RUnlock()
	return ts
}

// HasCachedCapability reports whether cap was advertised in the cached
// capabilities snapshot for the specified connectionEpoch WITHOUT issuing any
// HTTP request (preventing accidental probes to a switched gateway).
func (a *Authority) HasCachedCapability(connectionEpoch uint64, cap string) bool {
	if a == nil || cap == "" {
		return false
	}
	a.mu.RLock()
	ok := a.hasLastCaps && a.lastCapsEpoch == connectionEpoch && a.lastCaps.HasCapability(cap)
	a.mu.RUnlock()
	return ok
}

// NewStaticManagedAuthority 构造静态 ModeManaged 权威（默认失败关闭为 observe 写入策略）。
func NewStaticManagedAuthority(installationID, connectionID, baseURL, managementKey string, connectionEpoch uint64, client *http.Client) *Authority {
	return NewAuthority(AuthorityConfig{
		HTTPClient: client,
		ResolvePosture: func(context.Context) (PostureState, error) {
			return PostureState{
				Mode:                 ModeManaged,
				InstallationID:       installationID,
				ConnectionID:         connectionID,
				ConnectionEpoch:      connectionEpoch,
				ProductComplete:      true,
				ManagedBaseURL:       baseURL,
				ManagedManagementKey: managementKey,
			}, nil
		},
	})
}

// NewStaticExternalAuthority 构造静态 ModeExternal 权威，强制经由 ExternalSavedCredentialGate 串行执行
// （默认失败关闭为 observe 写入策略）。epochInLock 返回错误时将立即阻断请求。
func NewStaticExternalAuthority(
	installationID, connectionID string,
	gate cpa.ExternalSavedCredentialGate,
	epochInLock func(ctx context.Context) (uint64, error),
	client *http.Client,
) *Authority {
	return NewAuthority(AuthorityConfig{
		HTTPClient: client,
		ResolvePosture: func(ctx context.Context) (PostureState, error) {
			var epoch uint64
			if epochInLock != nil {
				var err error
				epoch, err = epochInLock(ctx)
				if err != nil {
					return PostureState{}, fmt.Errorf("%w: %w", ErrExternalEpochReadFail, err)
				}
			}
			return PostureState{
				Mode:                  ModeExternal,
				InstallationID:        installationID,
				ConnectionID:          connectionID,
				ConnectionEpoch:       epoch,
				ProductComplete:       true,
				ExternalGate:          gate,
				ExternalEpochInLockFn: epochInLock,
			}, nil
		},
	})
}

// BindServerIdentity 显式锚定当前连接世代对应的持久 server_id，用于跨请求检测 A->B->A 切换。
func (a *Authority) BindServerIdentity(serverID string, connectionEpoch uint64) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.hasBoundIdentity = true
	a.boundServerID = strings.TrimSpace(serverID)
	a.boundConnEpoch = connectionEpoch
	if !a.hasMaxObservedEpoch || connectionEpoch > a.maxObservedEpoch {
		a.hasMaxObservedEpoch = true
		a.maxObservedEpoch = connectionEpoch
	}
	a.mu.Unlock()
}

// Do 通过当前姿态门禁向 CPA /v8/management/* 发起单次 HTTP 请求（保留只读查询原语义）。
// 禁止在持有 SQLite 事务期间调用；External 模式在门禁锁内读取代次失败时立即报错阻断，绝不回退旧代次。
func (a *Authority) Do(ctx context.Context, req ManagementRequest) (ManagementResponse, error) {
	if IsSQLiteTxActive(ctx) {
		return ManagementResponse{}, ErrSQLiteTxActive
	}
	if a == nil || a.cfg.ResolvePosture == nil {
		return ManagementResponse{}, ErrAuthorityNotConfigured
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cleanPath, err := validateManagementV8Path(req.Path)
	if err != nil {
		return ManagementResponse{}, err
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}

	posture, err := a.cfg.ResolvePosture(ctx)
	if err != nil {
		return ManagementResponse{}, err
	}

	switch posture.Mode {
	case ModeManaged:
		baseURL, err := cpa.ValidateBaseURL(posture.ManagedBaseURL)
		if err != nil {
			return ManagementResponse{}, fmt.Errorf("cpaext: invalid managed CPA base URL: %w", err)
		}
		mgmtKey := strings.TrimSpace(posture.ManagedManagementKey)
		if mgmtKey == "" {
			return ManagementResponse{}, ErrAuthorityNotConfigured
		}
		return a.doHTTP(ctx, baseURL, mgmtKey, posture.ConnectionEpoch, method, cleanPath, req.Headers, req.Body, false)

	case ModeExternal:
		gate := posture.ExternalGate
		if gate == nil {
			gate = cpa.ExternalSavedCredentialGateFromContext(ctx)
		}
		if gate == nil {
			return ManagementResponse{}, ErrExternalGateMissing
		}
		var out ManagementResponse
		gateErr := gate(ctx, func(requestCtx context.Context, target cpa.ExternalSavedCredentialTarget) error {
			// 在同一把 ExternalSavedCredentialGate 锁快照内读取上游 URL、ManagementKey 与实时 connection_epoch。
			// 读取实时代次失败时必须立即返回错误阻断请求，绝不可回退旧的 posture.ConnectionEpoch。
			epoch := posture.ConnectionEpoch
			if posture.ExternalEpochInLockFn != nil {
				liveEpoch, epochErr := posture.ExternalEpochInLockFn(requestCtx)
				if epochErr != nil {
					return fmt.Errorf("%w: %w", ErrExternalEpochReadFail, epochErr)
				}
				epoch = liveEpoch
			}
			baseURL, valErr := cpa.ValidateBaseURL(target.BaseURL)
			if valErr != nil {
				return fmt.Errorf("cpaext: invalid external CPA base URL: %w", valErr)
			}
			mgmtKey := strings.TrimSpace(target.ManagementKey)
			if mgmtKey == "" {
				return ErrAuthorityNotConfigured
			}
			resp, doErr := a.doHTTP(requestCtx, baseURL, mgmtKey, epoch, method, cleanPath, req.Headers, req.Body, true)
			out = resp
			return doErr
		})
		return out, gateErr

	default:
		return ManagementResponse{}, ErrAuthorityNotConfigured
	}
}

// GuardWrite 集中执行严格写前门禁校验（不发起远端写 HTTP 请求）：
// 检查 SQLite 事务、写冻结/Trial Hold、全局写入模式与动作白名单、必填前提（区分 0 与未提供）、
// 实时姿态与单调连接代次、已核验能力位与实例身份一致性。
func (a *Authority) GuardWrite(ctx context.Context, spec WriteGuardSpec) (AuthoritySnapshot, error) {
	if IsSQLiteTxActive(ctx) {
		return AuthoritySnapshot{}, ErrSQLiteTxActive
	}
	if a == nil || a.cfg.ResolvePosture == nil {
		return AuthoritySnapshot{}, ErrAuthorityNotConfigured
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := a.checkStaticWritePreconditions(ctx, spec); err != nil {
		return AuthoritySnapshot{}, err
	}
	posture, err := a.cfg.ResolvePosture(ctx)
	if err != nil {
		return AuthoritySnapshot{}, err
	}
	if !posture.ProductComplete {
		return AuthoritySnapshot{
			Mode:           posture.Mode,
			WriteMode:      a.WritePolicy().Mode,
			ReadOnlyReason: ReasonInstallationIncomplete,
		}, fmt.Errorf("%w: %s", ErrWriteBlockedByPolicy, ReasonInstallationIncomplete)
	}
	if err := a.checkPostureMatch(posture, spec); err != nil {
		return AuthoritySnapshot{}, err
	}

	var liveEpoch uint64
	switch posture.Mode {
	case ModeManaged:
		liveEpoch = posture.ConnectionEpoch
	case ModeExternal:
		if posture.ExternalEpochInLockFn != nil {
			gate := posture.ExternalGate
			if gate == nil {
				gate = cpa.ExternalSavedCredentialGateFromContext(ctx)
			}
			if gate == nil {
				return AuthoritySnapshot{}, ErrExternalGateMissing
			}
			gateErr := gate(ctx, func(requestCtx context.Context, _ cpa.ExternalSavedCredentialTarget) error {
				ep, epErr := posture.ExternalEpochInLockFn(requestCtx)
				if epErr != nil {
					return fmt.Errorf("%w: %w", ErrExternalEpochReadFail, epErr)
				}
				liveEpoch = ep
				return nil
			})
			if gateErr != nil {
				return AuthoritySnapshot{}, gateErr
			}
		} else {
			liveEpoch = posture.ConnectionEpoch
		}
	default:
		return AuthoritySnapshot{}, ErrAuthorityNotConfigured
	}

	if err := a.checkLiveEpoch(liveEpoch, *spec.ExpectedConnectionEpoch); err != nil {
		return AuthoritySnapshot{}, err
	}
	snap, err := a.verifyConfirmedSnapshotForWrite(ctx, posture, liveEpoch, spec)
	if err != nil {
		return AuthoritySnapshot{}, err
	}
	if err := a.enforceBundleIntegrityForWrite(ctx, posture, snap.Capabilities, snap.Supported); err != nil {
		return AuthoritySnapshot{}, err
	}
	return snap, nil
}

// DoGuardedWrite 为全部严格扩展写操作提供统一写前门禁与出站执行入口：
//   - 在发送任何 HTTP 请求前校验 SQLite 事务、写冻结/Trial Hold、CPAMP_EXT_WRITE_MODE、动作白名单、
//     必需 CPA 能力位、实例身份与单调连接代次（精确区分 0 与未提供）；
//   - ModeExternal 在 ExternalSavedCredentialGate 锁内实时读取并核对连接代次，读失败或漂移时零出站阻断；
//   - 自动使用已核验权威快照填充 X-CPA-SERVER-ID 与 X-CPA-Boot-ID，禁止调用方/浏览器头覆盖。
func (a *Authority) DoGuardedWrite(ctx context.Context, spec WriteGuardSpec, req ManagementRequest) (ManagementResponse, error) {
	if IsSQLiteTxActive(ctx) {
		return ManagementResponse{}, ErrSQLiteTxActive
	}
	if a == nil || a.cfg.ResolvePosture == nil {
		return ManagementResponse{}, ErrAuthorityNotConfigured
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cleanPath, err := validateManagementV8Path(req.Path)
	if err != nil {
		return ManagementResponse{}, err
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodPost
	}
	if err := a.checkStaticWritePreconditions(ctx, spec); err != nil {
		return ManagementResponse{}, err
	}

	posture, err := a.cfg.ResolvePosture(ctx)
	if err != nil {
		return ManagementResponse{}, err
	}
	if !posture.ProductComplete {
		return ManagementResponse{}, fmt.Errorf("%w: %s", ErrWriteBlockedByPolicy, ReasonInstallationIncomplete)
	}
	if err := a.checkPostureMatch(posture, spec); err != nil {
		return ManagementResponse{}, err
	}

	switch posture.Mode {
	case ModeManaged:
		if err := a.checkLiveEpoch(posture.ConnectionEpoch, *spec.ExpectedConnectionEpoch); err != nil {
			return ManagementResponse{}, err
		}
		verifiedSnap, err := a.verifyConfirmedSnapshotForWrite(ctx, posture, posture.ConnectionEpoch, spec)
		if err != nil {
			return ManagementResponse{}, err
		}
		if err := a.enforceBundleIntegrityForWrite(ctx, posture, verifiedSnap.Capabilities, verifiedSnap.Supported); err != nil {
			return ManagementResponse{}, err
		}
		baseURL, err := cpa.ValidateBaseURL(posture.ManagedBaseURL)
		if err != nil {
			return ManagementResponse{}, fmt.Errorf("cpaext: invalid managed CPA base URL: %w", err)
		}
		mgmtKey := strings.TrimSpace(posture.ManagedManagementKey)
		if mgmtKey == "" {
			return ManagementResponse{}, ErrAuthorityNotConfigured
		}
		safeHeaders := SanitizeWriteHeadersWithGuard(req.Headers, verifiedSnap.ServerID, verifiedSnap.BootID, spec.StrictGuard)
		resp, doErr := a.doHTTP(ctx, baseURL, mgmtKey, posture.ConnectionEpoch, method, cleanPath, safeHeaders, req.Body, false)
		if doErr != nil {
			return resp, doErr
		}
		if verifiedSnap.ServerID != "" && resp.ServerID != "" && resp.ServerID != verifiedSnap.ServerID {
			return resp, fmt.Errorf("%w: response server_id=%q expected=%q", ErrServerIDMismatch, resp.ServerID, verifiedSnap.ServerID)
		}
		return resp, nil

	case ModeExternal:
		gate := posture.ExternalGate
		if gate == nil {
			gate = cpa.ExternalSavedCredentialGateFromContext(ctx)
		}
		if gate == nil {
			return ManagementResponse{}, ErrExternalGateMissing
		}
		// 若配置要求已确认快照且内存中尚无本代次能力缓存，先在门禁锁内核对实时连接代次，
		// 确认未切换后再刷新只读快照，保证连接切换时对新实例发 0 条请求。
		if a.needsLiveSnapshotRefresh(*spec.ExpectedConnectionEpoch) {
			var preLiveEpoch uint64
			preErr := gate(ctx, func(requestCtx context.Context, _ cpa.ExternalSavedCredentialTarget) error {
				if posture.ExternalEpochInLockFn != nil {
					ep, epErr := posture.ExternalEpochInLockFn(requestCtx)
					if epErr != nil {
						return fmt.Errorf("%w: %w", ErrExternalEpochReadFail, epErr)
					}
					preLiveEpoch = ep
					return nil
				}
				preLiveEpoch = posture.ConnectionEpoch
				return nil
			})
			if preErr != nil {
				return ManagementResponse{}, preErr
			}
			if err := a.checkLiveEpoch(preLiveEpoch, *spec.ExpectedConnectionEpoch); err != nil {
				return ManagementResponse{}, err
			}
			if _, snapErr := a.Snapshot(ctx); snapErr != nil {
				return ManagementResponse{}, snapErr
			}
		}

		var out ManagementResponse
		gateErr := gate(ctx, func(requestCtx context.Context, target cpa.ExternalSavedCredentialTarget) error {
			// 在 ExternalSavedCredentialGate 锁内重新核验写冻结与实时连接代次。
			if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
				return ErrWriteFrozen
			}
			liveEpoch := posture.ConnectionEpoch
			if posture.ExternalEpochInLockFn != nil {
				ep, epochErr := posture.ExternalEpochInLockFn(requestCtx)
				if epochErr != nil {
					return fmt.Errorf("%w: %w", ErrExternalEpochReadFail, epochErr)
				}
				liveEpoch = ep
			}
			if err := a.checkLiveEpoch(liveEpoch, *spec.ExpectedConnectionEpoch); err != nil {
				return err
			}
			verifiedSnap, verErr := a.verifyCachedSnapshotInLock(posture, liveEpoch, spec)
			if verErr != nil {
				return verErr
			}
			baseURL, valErr := cpa.ValidateBaseURL(target.BaseURL)
			if valErr != nil {
				return fmt.Errorf("cpaext: invalid external CPA base URL: %w", valErr)
			}
			mgmtKey := strings.TrimSpace(target.ManagementKey)
			if mgmtKey == "" {
				return ErrAuthorityNotConfigured
			}
			safeHeaders := SanitizeWriteHeadersWithGuard(req.Headers, verifiedSnap.ServerID, verifiedSnap.BootID, spec.StrictGuard)
			resp, doErr := a.doHTTP(requestCtx, baseURL, mgmtKey, liveEpoch, method, cleanPath, safeHeaders, req.Body, true)
			out = resp
			if doErr != nil {
				return doErr
			}
			if verifiedSnap.ServerID != "" && resp.ServerID != "" && resp.ServerID != verifiedSnap.ServerID {
				return fmt.Errorf("%w: response server_id=%q expected=%q", ErrServerIDMismatch, resp.ServerID, verifiedSnap.ServerID)
			}
			return nil
		})
		return out, gateErr

	default:
		return ManagementResponse{}, ErrAuthorityNotConfigured
	}
}

func (a *Authority) checkStaticWritePreconditions(ctx context.Context, spec WriteGuardSpec) error {
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return ErrWriteFrozen
	}
	if spec.Action == "" || spec.Action == ActionReconcile {
		return ErrActionNotEnabled
	}
	if allowed, reason := a.WritePolicy().AllowsAction(spec.Action); !allowed {
		if reason == ReasonWriteModeObserve {
			return ErrWriteModeObserve
		}
		return fmt.Errorf("%w: %s", ErrActionNotEnabled, spec.Action)
	}
	if spec.ExpectedConnectionEpoch == nil {
		return fmt.Errorf("%w: expected_connection_epoch is required", ErrMissingPrecondition)
	}
	if spec.ExpectedPolicyRev != nil && spec.ActualPolicyRev != nil && *spec.ExpectedPolicyRev != *spec.ActualPolicyRev {
		return fmt.Errorf("%w: expected=%d actual=%d", ErrPolicyRevMismatch, *spec.ExpectedPolicyRev, *spec.ActualPolicyRev)
	}
	if a.cfg.SchemaReadyCheck != nil {
		ready, err := a.cfg.SchemaReadyCheck(ctx)
		if err != nil {
			return err
		}
		if !ready {
			return ErrWriteFrozen
		}
	}
	return nil
}

func (a *Authority) checkPostureMatch(posture PostureState, spec WriteGuardSpec) error {
	if spec.InstallationID != "" && posture.InstallationID != "" && posture.InstallationID != spec.InstallationID {
		return fmt.Errorf("%w: installation_id mismatch expected=%q actual=%q", ErrGenerationMismatch, spec.InstallationID, posture.InstallationID)
	}
	if spec.ConnectionID != "" && posture.ConnectionID != "" && posture.ConnectionID != spec.ConnectionID {
		return fmt.Errorf("%w: connection_id mismatch expected=%q actual=%q", ErrGenerationMismatch, spec.ConnectionID, posture.ConnectionID)
	}
	if pinned := strings.TrimSpace(posture.PinnedServerID); pinned != "" && strings.TrimSpace(spec.ExpectedServerID) != "" && pinned != strings.TrimSpace(spec.ExpectedServerID) {
		return fmt.Errorf("%w: pinned=%q expected=%q", ErrServerIDMismatch, pinned, spec.ExpectedServerID)
	}
	return nil
}

func (a *Authority) checkLiveEpoch(liveEpoch, expectedEpoch uint64) error {
	a.mu.RLock()
	hasMax := a.hasMaxObservedEpoch
	maxEpoch := a.maxObservedEpoch
	a.mu.RUnlock()
	if hasMax && liveEpoch < maxEpoch {
		return fmt.Errorf("%w: live=%d regressed below observed=%d", ErrConnectionEpochMismatch, liveEpoch, maxEpoch)
	}
	if liveEpoch != expectedEpoch {
		return fmt.Errorf("%w: expected=%d actual=%d", ErrConnectionEpochMismatch, expectedEpoch, liveEpoch)
	}
	return nil
}

func (a *Authority) enforceBundleIntegrityForWrite(
	ctx context.Context,
	posture PostureState,
	caps CapabilitiesDTO,
	supported bool,
) error {
	if a == nil || a.cfg.BundleIntegrityCheck == nil {
		return nil
	}
	res := a.cfg.BundleIntegrityCheck(ctx, posture, caps, supported)
	if res.CustomBundle && !res.Verified {
		reason := firstNonEmptyString(res.ReadOnlyReason, ReasonCustomBundleIntegrityUnverified)
		a.mu.Lock()
		a.lastBundleIntegrityFailed = true
		a.lastBundleIntegrityReason = reason
		a.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrWriteModeObserve, reason)
	}
	a.mu.Lock()
	a.lastBundleIntegrityFailed = false
	a.lastBundleIntegrityReason = ""
	a.mu.Unlock()
	return nil
}

func (a *Authority) needsLiveSnapshotRefresh(expectedEpoch uint64) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.cfg.RequireConfirmedSnapshot {
		return false
	}
	return !a.hasLastCaps || a.lastCapsEpoch != expectedEpoch
}

func (a *Authority) verifyConfirmedSnapshotForWrite(
	ctx context.Context,
	posture PostureState,
	liveEpoch uint64,
	spec WriteGuardSpec,
) (AuthoritySnapshot, error) {
	if a.needsLiveSnapshotRefresh(liveEpoch) {
		if _, err := a.Snapshot(ctx); err != nil {
			return AuthoritySnapshot{}, err
		}
	}
	return a.verifyCachedSnapshotInLock(posture, liveEpoch, spec)
}

func (a *Authority) verifyCachedSnapshotInLock(
	posture PostureState,
	liveEpoch uint64,
	spec WriteGuardSpec,
) (AuthoritySnapshot, error) {
	a.mu.RLock()
	hasBound := a.hasBoundIdentity
	boundSID := a.boundServerID
	boundEpoch := a.boundConnEpoch
	hasCaps := a.hasLastCaps
	lastCaps := a.lastCaps
	lastCapsEpoch := a.lastCapsEpoch
	lastConfirmed := a.lastConfirmedAtMS
	policy := a.writePolicy.Normalized()
	a.mu.RUnlock()

	expectedSID := strings.TrimSpace(spec.ExpectedServerID)
	expectedBoot := strings.TrimSpace(spec.ExpectedBootID)

	if hasBound && boundEpoch == liveEpoch && boundSID != "" && expectedSID != "" && boundSID != expectedSID {
		return AuthoritySnapshot{}, fmt.Errorf("%w: bound=%q expected=%q", ErrServerIDMismatch, boundSID, expectedSID)
	}

	if hasCaps && lastCapsEpoch == liveEpoch {
		if spec.RequirePersisted && (!lastCaps.IdentityPersisted || strings.TrimSpace(lastCaps.ServerID) == "") {
			return AuthoritySnapshot{}, ErrIdentityNotPersisted
		}
		if expectedSID != "" && lastCaps.ServerID != "" && lastCaps.ServerID != expectedSID {
			return AuthoritySnapshot{}, fmt.Errorf("%w: expected=%q actual=%q", ErrServerIDMismatch, expectedSID, lastCaps.ServerID)
		}
		if expectedBoot != "" && lastCaps.BootID != "" && lastCaps.BootID != expectedBoot {
			return AuthoritySnapshot{}, fmt.Errorf("%w: expected=%q actual=%q", ErrBootIDMismatch, expectedBoot, lastCaps.BootID)
		}
		for _, capKey := range spec.RequiredCapabilities {
			if capKey != "" && !lastCaps.HasCapability(capKey) {
				return AuthoritySnapshot{}, fmt.Errorf("%w: %s", ErrRequiredCapability, capKey)
			}
		}
		return AuthoritySnapshot{
			Mode:              posture.Mode,
			WriteMode:         policy.Mode,
			InstallationID:    posture.InstallationID,
			ConnectionID:      posture.ConnectionID,
			ConnectionEpoch:   liveEpoch,
			ServerID:          firstNonEmptyString(lastCaps.ServerID, expectedSID),
			IdentityPersisted: lastCaps.IdentityPersisted,
			BootID:            firstNonEmptyString(lastCaps.BootID, expectedBoot),
			Supported:         true,
			Writable:          true,
			LastConfirmedAtMS: lastConfirmed,
			Capabilities:      lastCaps,
		}, nil
	}

	if a.cfg.RequireConfirmedSnapshot {
		return AuthoritySnapshot{}, fmt.Errorf("%w: authority snapshot not confirmed for connection_epoch=%d", ErrMissingPrecondition, liveEpoch)
	}

	if spec.RequirePersisted && expectedSID == "" {
		return AuthoritySnapshot{}, ErrIdentityNotPersisted
	}
	return AuthoritySnapshot{
		Mode:              posture.Mode,
		WriteMode:         policy.Mode,
		InstallationID:    posture.InstallationID,
		ConnectionID:      posture.ConnectionID,
		ConnectionEpoch:   liveEpoch,
		ServerID:          expectedSID,
		IdentityPersisted: expectedSID != "",
		BootID:            expectedBoot,
		Supported:         true,
		Writable:          true,
		LastConfirmedAtMS: lastConfirmed,
		Capabilities:      CapabilitiesDTO{Capabilities: []string{}},
	}, nil
}

func (a *Authority) doHTTP(
	ctx context.Context,
	baseURL string,
	managementKey string,
	connectionEpoch uint64,
	method string,
	cleanPath string,
	headers http.Header,
	body []byte,
	externalGateActive bool,
) (ManagementResponse, error) {
	endpoint := baseURL + cleanPath
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return ManagementResponse{}, err
	}
	for k, vals := range headers {
		// 禁止调用方覆盖管理鉴权头或 Host。
		if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}
	httpReq.Header.Set("Authorization", "Bearer "+managementKey)
	if len(body) > 0 && httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	client := a.httpClient()
	res, err := client.Do(httpReq)
	if err != nil {
		return ManagementResponse{}, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxManagementResponseBytes))
		_ = res.Body.Close()
	}()

	// 关键约束：仅依据 CPA 外层管理 HTTP 状态码通知 ExternalSavedCredentialGate 观测器。
	// 当 /v8/management/extensions/quota-read 等端点返回外层 HTTP 200 且 JSON 内含
	// inner_http_status: 401/403 时，此处传入的是外层 200，绝不会误锁 CPA 管理通道。
	if externalGateActive {
		cpa.ObserveExternalResponseStatus(ctx, res.StatusCode)
	}

	limited, readErr := io.ReadAll(io.LimitReader(res.Body, maxManagementResponseBytes+1))
	if readErr != nil {
		return ManagementResponse{}, readErr
	}
	if len(limited) > maxManagementResponseBytes {
		return ManagementResponse{}, errors.New("cpaext: management response exceeds size limit")
	}

	resp := ManagementResponse{
		StatusCode:         res.StatusCode,
		Headers:            res.Header.Clone(),
		Body:               limited,
		ServerID:           strings.TrimSpace(res.Header.Get(HeaderServerID)),
		ConnectionEpoch:    connectionEpoch,
		HasConnectionEpoch: true,
	}

	// Outer CPA management auth 401/403 returns a typed, sanitized error so the gate can freeze cleanly.
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return resp, NewManagementStatusError(cleanPath, res.StatusCode, res.Status, res.Header, limited)
	}
	return resp, nil
}

// Capabilities 调用 GET /v8/management/extensions/capabilities。
// 当 CPA 返回 404（未扩展官方 v8）时优雅降级返回 (zero, false, nil)，绝不回退 /v0/management。
func (a *Authority) Capabilities(ctx context.Context) (CapabilitiesDTO, bool, error) {
	caps, supported, _, err := a.capabilitiesWithMeta(ctx)
	return caps, supported, err
}

func (a *Authority) capabilitiesWithMeta(ctx context.Context) (CapabilitiesDTO, bool, ManagementResponse, error) {
	resp, err := a.Do(ctx, ManagementRequest{
		Method: http.MethodGet,
		Path:   CapabilitiesPath,
	})
	if err != nil {
		return CapabilitiesDTO{}, false, resp, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return CapabilitiesDTO{}, false, resp, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CapabilitiesDTO{}, false, resp, NewManagementStatusError(CapabilitiesPath, resp.StatusCode, http.StatusText(resp.StatusCode), resp.Headers, resp.Body)
	}

	var dto CapabilitiesDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		return CapabilitiesDTO{}, false, resp, fmt.Errorf("cpaext: decode capabilities response: %w", err)
	}
	dto.ServerID = strings.TrimSpace(dto.ServerID)
	dto.BootID = strings.TrimSpace(dto.BootID)
	if dto.ServerID == "" && resp.ServerID != "" {
		dto.ServerID = resp.ServerID
	}
	if dto.ServerID != "" && resp.ServerID != "" && dto.ServerID != resp.ServerID {
		return CapabilitiesDTO{}, false, resp, fmt.Errorf("%w: header=%q body=%q", ErrServerIDMismatch, resp.ServerID, dto.ServerID)
	}
	if dto.Capabilities == nil {
		dto.Capabilities = []string{}
	}
	return dto, true, resp, nil
}

// Snapshot 采集并返回一致性网关权威快照，包括双姿态信息、写入模式、世代、
// 原始能力集合、Manager 计算后的 allowed_actions、最后确认时间以及只读/可写判定。
func (a *Authority) Snapshot(ctx context.Context) (AuthoritySnapshot, error) {
	if IsSQLiteTxActive(ctx) {
		return AuthoritySnapshot{
			Mode:           ModeUnknown,
			WriteMode:      WriteModeObserve,
			ReadOnlyReason: ReasonAuthorityUnconfigured,
			Capabilities:   CapabilitiesDTO{Capabilities: []string{}},
			AllowedActions: []string{},
		}, ErrSQLiteTxActive
	}
	if a == nil || a.cfg.ResolvePosture == nil {
		return AuthoritySnapshot{
			Mode:           ModeUnknown,
			WriteMode:      WriteModeObserve,
			ReadOnlyReason: ReasonAuthorityUnconfigured,
			Capabilities:   CapabilitiesDTO{Capabilities: []string{}},
			AllowedActions: []string{},
		}, ErrAuthorityNotConfigured
	}
	if ctx == nil {
		ctx = context.Background()
	}

	policy := a.WritePolicy()
	lastConfirmed := a.LastConfirmedAtMS()

	posture, err := a.cfg.ResolvePosture(ctx)
	if err != nil {
		return AuthoritySnapshot{
			Mode:              ModeUnknown,
			WriteMode:         policy.Mode,
			ReadOnlyReason:    ReasonAuthorityUnconfigured,
			ReadOnlyReasons:   []string{ReasonAuthorityUnconfigured},
			Capabilities:      CapabilitiesDTO{Capabilities: []string{}},
			AllowedActions:    []string{},
			LastConfirmedAtMS: lastConfirmed,
		}, err
	}

	snap := AuthoritySnapshot{
		Mode:              posture.Mode,
		WriteMode:         policy.Mode,
		InstallationID:    posture.InstallationID,
		ConnectionID:      posture.ConnectionID,
		ConnectionEpoch:   posture.ConnectionEpoch,
		Capabilities:      CapabilitiesDTO{Capabilities: []string{}},
		AllowedActions:    []string{},
		LastConfirmedAtMS: lastConfirmed,
	}
	if posture.Mode == ModeManaged {
		snap.BaseURL = cpa.NormalizeBaseURL(posture.ManagedBaseURL)
	}

	addReason := func(reason string) {
		if reason == "" {
			return
		}
		if snap.ReadOnlyReason == "" {
			snap.ReadOnlyReason = reason
		}
		for _, existing := range snap.ReadOnlyReasons {
			if existing == reason {
				return
			}
		}
		snap.ReadOnlyReasons = append(snap.ReadOnlyReasons, reason)
	}

	if !posture.ProductComplete {
		snap.Writable = false
		addReason(ReasonInstallationIncomplete)
		if policy.Mode != WriteModeGuarded {
			addReason(ReasonWriteModeObserve)
		}
		return snap, nil
	}

	// 检查 60s Trial Hold / 启动写冻结与表就绪状态。
	trialHold := middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive()
	schemaReady := true
	if a.cfg.SchemaReadyCheck != nil {
		ready, readyErr := a.cfg.SchemaReadyCheck(ctx)
		if readyErr != nil {
			return snap, readyErr
		}
		schemaReady = ready
	}
	if !schemaReady {
		snap.Writable = false
		addReason(TrialHoldUninitializedStatus)
		if policy.Mode != WriteModeGuarded {
			addReason(ReasonWriteModeObserve)
		}
		return snap, nil
	}

	caps, supported, resp, err := a.capabilitiesWithMeta(ctx)
	if err != nil {
		if a.cfg.BundleIntegrityCheck != nil && posture.Mode == ModeManaged {
			integrity := a.cfg.BundleIntegrityCheck(ctx, posture, CapabilitiesDTO{}, false)
			if integrity.CustomBundle && !integrity.Verified && integrity.ReadOnlyReason != ReasonCustomBundleCapabilityMissing {
				reason := firstNonEmptyString(integrity.ReadOnlyReason, ReasonCustomBundleIntegrityUnverified)
				a.mu.Lock()
				a.lastBundleIntegrityFailed = true
				a.lastBundleIntegrityReason = reason
				a.mu.Unlock()
				snap.WriteMode = WriteModeObserve
				snap.Writable = false
				snap.AllowedActions = []string{}
				addReason(reason)
				addReason(ReasonWriteModeObserve)
				return snap, nil
			}
		}
		return snap, err
	}
	if resp.HasConnectionEpoch {
		snap.ConnectionEpoch = resp.ConnectionEpoch
	}
	snap.Supported = supported
	if !supported {
		a.mu.Lock()
		a.hasLastCaps = false
		a.mu.Unlock()
		snap.Writable = false
		if a.cfg.BundleIntegrityCheck != nil && posture.Mode == ModeManaged {
			integrity := a.cfg.BundleIntegrityCheck(ctx, posture, CapabilitiesDTO{}, false)
			if integrity.CustomBundle && !integrity.Verified {
				reason := firstNonEmptyString(integrity.ReadOnlyReason, ReasonCustomBundleIntegrityUnverified)
				a.mu.Lock()
				a.lastBundleIntegrityFailed = true
				a.lastBundleIntegrityReason = reason
				a.mu.Unlock()
				snap.WriteMode = WriteModeObserve
				snap.AllowedActions = []string{}
				addReason(reason)
			}
		}
		addReason(ReasonExtensionsUnsupported)
		if snap.WriteMode != WriteModeGuarded {
			addReason(ReasonWriteModeObserve)
		}
		return snap, nil
	}

	snap.Capabilities = caps
	snap.ServerID = caps.ServerID
	snap.IdentityPersisted = caps.IdentityPersisted
	snap.BootID = caps.BootID

	if trialHold {
		a.mu.Lock()
		a.hasLastCaps = true
		a.lastCaps = caps
		a.lastCapsEpoch = snap.ConnectionEpoch
		a.mu.Unlock()
		snap.Writable = false
		addReason(ReasonTrialHoldActive)
		if policy.Mode != WriteModeGuarded {
			addReason(ReasonWriteModeObserve)
		}
		return snap, nil
	}

	bundleIntegrityLocked := false
	if a.cfg.BundleIntegrityCheck != nil && posture.Mode == ModeManaged {
		integrity := a.cfg.BundleIntegrityCheck(ctx, posture, caps, supported)
		if integrity.CustomBundle && !integrity.Verified {
			reason := firstNonEmptyString(integrity.ReadOnlyReason, ReasonCustomBundleIntegrityUnverified)
			bundleIntegrityLocked = true
			a.mu.Lock()
			a.lastBundleIntegrityFailed = true
			a.lastBundleIntegrityReason = reason
			a.mu.Unlock()
			snap.WriteMode = WriteModeObserve
			snap.Writable = false
			snap.AllowedActions = []string{}
			addReason(reason)
		} else {
			a.mu.Lock()
			a.lastBundleIntegrityFailed = false
			a.lastBundleIntegrityReason = ""
			a.mu.Unlock()
		}
	}

	identityOK := true
	if !caps.IdentityPersisted || caps.ServerID == "" {
		identityOK = false
		addReason(ReasonIdentityNotPersisted)
	}

	// 校验实例身份一致性与连接代次单调性，防御 A->B->A 或未经重新绑定切换的实例串用。
	expectedServerID := strings.TrimSpace(posture.PinnedServerID)
	nowMS := a.cfg.NowFunc().UTC().UnixMilli()
	a.mu.Lock()
	a.hasLastCaps = true
	a.lastCaps = caps
	a.lastCapsEpoch = snap.ConnectionEpoch
	if a.hasMaxObservedEpoch && snap.ConnectionEpoch < a.maxObservedEpoch {
		identityOK = false
		addReason(ReasonServerIDMismatch)
	} else if expectedServerID != "" && caps.ServerID != expectedServerID {
		identityOK = false
		addReason(ReasonServerIDMismatch)
	} else if a.hasBoundIdentity && a.boundConnEpoch == snap.ConnectionEpoch && a.boundServerID != "" && a.boundServerID != caps.ServerID {
		identityOK = false
		addReason(ReasonServerIDMismatch)
	} else if identityOK && !bundleIntegrityLocked {
		if !a.hasBoundIdentity || a.boundConnEpoch != snap.ConnectionEpoch {
			a.hasBoundIdentity = true
			a.boundServerID = caps.ServerID
			a.boundConnEpoch = snap.ConnectionEpoch
		}
		if !a.hasMaxObservedEpoch || snap.ConnectionEpoch > a.maxObservedEpoch {
			a.hasMaxObservedEpoch = true
			a.maxObservedEpoch = snap.ConnectionEpoch
		}
		a.lastBootID = caps.BootID
		a.lastConfirmedAtMS = nowMS
		snap.LastConfirmedAtMS = nowMS
	}
	a.mu.Unlock()

	if bundleIntegrityLocked {
		addReason(ReasonWriteModeObserve)
		snap.WriteMode = WriteModeObserve
		snap.Writable = false
		snap.AllowedActions = []string{}
		return snap, nil
	}

	if policy.Mode != WriteModeGuarded {
		addReason(ReasonWriteModeObserve)
	}

	snap.AllowedActions = policy.ComputeAllowedActions(
		posture.ProductComplete,
		schemaReady,
		trialHold,
		supported,
		identityOK,
		caps,
	)

	if !identityOK || policy.Mode != WriteModeGuarded {
		snap.Writable = false
		return snap, nil
	}

	snap.Writable = true
	return snap, nil
}

// WriteAllowed 判断当前是否允许扩展写操作与后台自动租约调度，并返回不可写原因。
func (a *Authority) WriteAllowed(ctx context.Context) (bool, string) {
	if a == nil {
		return false, ReasonAuthorityUnconfigured
	}
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		if a.cfg.SchemaReadyCheck != nil {
			if ready, err := a.cfg.SchemaReadyCheck(ctx); err == nil && !ready {
				return false, TrialHoldUninitializedStatus
			}
		}
		return false, ReasonTrialHoldActive
	}
	if a.WritePolicy().Mode != WriteModeGuarded {
		return false, ReasonWriteModeObserve
	}
	snap, err := a.Snapshot(ctx)
	if err != nil {
		return false, err.Error()
	}
	if !snap.Writable {
		if snap.ReadOnlyReason != "" {
			return false, snap.ReadOnlyReason
		}
		return false, ReasonAuthorityUnconfigured
	}
	return true, ""
}

func (a *Authority) httpClient() *http.Client {
	if a != nil && a.cfg.HTTPClient != nil {
		cp := *a.cfg.HTTPClient
		cp.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		if cp.Timeout <= 0 {
			cp.Timeout = a.cfg.RequestTimeout
		}
		return &cp
	}
	timeout := defaultManagementTimeout
	if a != nil && a.cfg.RequestTimeout > 0 {
		timeout = a.cfg.RequestTimeout
	}
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func validateManagementV8Path(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/v8/management/") {
		return "", ErrInvalidManagementPath
	}
	if strings.ContainsAny(trimmed, "\r\n\\") {
		return "", ErrInvalidManagementPath
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" || parsed.User != nil || parsed.Fragment != "" {
		return "", ErrInvalidManagementPath
	}
	if !strings.HasPrefix(parsed.Path, "/v8/management/") {
		return "", ErrInvalidManagementPath
	}
	for _, seg := range strings.Split(strings.TrimPrefix(parsed.Path, "/"), "/") {
		if seg == "." || seg == ".." {
			return "", ErrInvalidManagementPath
		}
	}
	return parsed.RequestURI(), nil
}
