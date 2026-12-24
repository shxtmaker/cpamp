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
)

var (
	// ErrInvalidManagementPath 表示请求路径不在 /v8/management/ 命名空间或存在路径穿越。
	ErrInvalidManagementPath = errors.New("cpaext: management path must stay under /v8/management/")
	// ErrAuthorityNotConfigured 表示双姿态权威尚未绑定有效网关凭据或门禁。
	ErrAuthorityNotConfigured = errors.New("cpaext: gateway extension authority is not configured")
	// ErrExternalGateMissing 表示 ModeExternal 缺少 ExternalSavedCredentialGate。
	ErrExternalGateMissing = errors.New("cpaext: external mode requires ExternalSavedCredentialGate")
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
)

// ManagementStatusError 表示 CPA 外层管理通道返回了非预期的非 2xx 状态码。
// 仅外层 401/403 解包为 cpa.ErrManagementRejected / cpa.ErrManagementClientForbidden；
// 上游第三方业务 401/403 位于 200 JSON 体的 inner_http_status 字段中，绝不构造此拒绝错误。
type ManagementStatusError struct {
	Path       string
	StatusCode int
	Status     string
	Body       string
}

func (e *ManagementStatusError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("cpaext: management %s failed with HTTP %d (%s)", e.Path, e.StatusCode, e.Status)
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
type GenerationTuple struct {
	ServerID          string `json:"server_id"`
	IdentityPersisted bool   `json:"identity_persisted"`
	BootID            string `json:"boot_id"`
	ConnectionEpoch   uint64 `json:"connection_epoch"`
	BindingRev        string `json:"binding_rev,omitempty"`
	PolicyRev         uint64 `json:"policy_rev,omitempty"`
}

// ValidateGeneration 严格比对操作前后（或绑定与实测）的全套世代字段。
// requirePersisted 为 true 时，若 IdentityPersisted 为 false 则直接拒绝。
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
	if expected.ConnectionEpoch != 0 && actual.ConnectionEpoch != expected.ConnectionEpoch {
		return fmt.Errorf("%w: expected=%d actual=%d", ErrConnectionEpochMismatch, expected.ConnectionEpoch, actual.ConnectionEpoch)
	}
	if expected.BindingRev != "" && actual.BindingRev != expected.BindingRev {
		return fmt.Errorf("%w: expected=%q actual=%q", ErrBindingRevMismatch, expected.BindingRev, actual.BindingRev)
	}
	if expected.PolicyRev != 0 && actual.PolicyRev != expected.PolicyRev {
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
	ExternalGate          cpa.ExternalSavedCredentialGate
	ExternalEpochInLockFn func(ctx context.Context) uint64
}

// AuthorityConfig 配置双姿态网关权威 Authority。
type AuthorityConfig struct {
	// ResolvePosture 动态读取当前安装姿态（ModeManaged / ModeExternal）与连接世代。
	ResolvePosture func(ctx context.Context) (PostureState, error)

	// SchemaReadyCheck 可选的 Wave 1 表就绪探针，用于在 60s Trial Hold 期间精准识别未建表只读态。
	SchemaReadyCheck func(ctx context.Context) (bool, error)

	// HTTPClient 可选注入自定义 HTTP 客户端（用于测试或自定义 TLS）；生产默认禁重定向且带超时。
	HTTPClient *http.Client

	// RequestTimeout 单次管理请求超时，默认 30s。
	RequestTimeout time.Duration
}

// Authority 是 GatewayExtensionAuthority 的生产双姿态实现。
//   - ModeManaged：直连本地 Supervisor 受管 CPA 并携带内部管理密钥。
//   - ModeExternal：每次请求均包裹在 cpa.ExternalSavedCredentialGate 同一锁快照内获取上游 URL/Key/connection_epoch，
//     并在读取响应头时仅依据 CPA 外层状态码调用 cpa.ObserveExternalResponseStatus。
type Authority struct {
	cfg AuthorityConfig

	mu             sync.RWMutex
	boundServerID  string
	boundConnEpoch uint64
	lastBootID     string
}

// NewAuthority 构造双姿态网关扩展权威实例。
func NewAuthority(cfg AuthorityConfig) *Authority {
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultManagementTimeout
	}
	return &Authority{cfg: cfg}
}

// NewStaticManagedAuthority 构造静态 ModeManaged 权威，便于受管部署及单元测试装配。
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

// NewStaticExternalAuthority 构造静态 ModeExternal 权威，强制经由 ExternalSavedCredentialGate 串行执行。
func NewStaticExternalAuthority(
	installationID, connectionID string,
	gate cpa.ExternalSavedCredentialGate,
	epochInLock func(ctx context.Context) uint64,
	client *http.Client,
) *Authority {
	return NewAuthority(AuthorityConfig{
		HTTPClient: client,
		ResolvePosture: func(ctx context.Context) (PostureState, error) {
			var epoch uint64
			if epochInLock != nil {
				epoch = epochInLock(ctx)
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
	a.boundServerID = strings.TrimSpace(serverID)
	a.boundConnEpoch = connectionEpoch
	a.mu.Unlock()
}

// Do 通过当前姿态门禁向 CPA /v8/management/* 发起单次 HTTP 请求。
func (a *Authority) Do(ctx context.Context, req ManagementRequest) (ManagementResponse, error) {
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
			// 在同一把 ExternalSavedCredentialGate 锁快照内读取上游 URL、ManagementKey 与 connection_epoch。
			epoch := posture.ConnectionEpoch
			if posture.ExternalEpochInLockFn != nil {
				epoch = posture.ExternalEpochInLockFn(requestCtx)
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
		StatusCode:      res.StatusCode,
		Headers:         res.Header.Clone(),
		Body:            limited,
		ServerID:        strings.TrimSpace(res.Header.Get(HeaderServerID)),
		ConnectionEpoch: connectionEpoch,
	}

	// 外层 CPA 管理鉴权 401/403 立即返回类型化拒绝错误，便于门禁与调用方识别冻结。
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return resp, &ManagementStatusError{
			Path:       cleanPath,
			StatusCode: res.StatusCode,
			Status:     res.Status,
			Body:       truncateForError(limited),
		}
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
		return CapabilitiesDTO{}, false, resp, &ManagementStatusError{
			Path:       CapabilitiesPath,
			StatusCode: resp.StatusCode,
			Status:     http.StatusText(resp.StatusCode),
			Body:       truncateForError(resp.Body),
		}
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

// Snapshot 采集并返回一致性网关权威快照，包括双姿态信息、世代、能力集合以及只读/可写判定。
func (a *Authority) Snapshot(ctx context.Context) (AuthoritySnapshot, error) {
	if a == nil || a.cfg.ResolvePosture == nil {
		return AuthoritySnapshot{
			Mode:           ModeUnknown,
			ReadOnlyReason: ReasonAuthorityUnconfigured,
			Capabilities:   CapabilitiesDTO{Capabilities: []string{}},
		}, ErrAuthorityNotConfigured
	}
	if ctx == nil {
		ctx = context.Background()
	}

	posture, err := a.cfg.ResolvePosture(ctx)
	if err != nil {
		return AuthoritySnapshot{
			Mode:           ModeUnknown,
			ReadOnlyReason: ReasonAuthorityUnconfigured,
			Capabilities:   CapabilitiesDTO{Capabilities: []string{}},
		}, err
	}

	snap := AuthoritySnapshot{
		Mode:            posture.Mode,
		InstallationID:  posture.InstallationID,
		ConnectionID:    posture.ConnectionID,
		ConnectionEpoch: posture.ConnectionEpoch,
		Capabilities:    CapabilitiesDTO{Capabilities: []string{}},
	}
	if posture.Mode == ModeManaged {
		snap.BaseURL = cpa.NormalizeBaseURL(posture.ManagedBaseURL)
	}

	if !posture.ProductComplete {
		snap.Writable = false
		snap.ReadOnlyReason = ReasonInstallationIncomplete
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
		snap.ReadOnlyReason = TrialHoldUninitializedStatus
		return snap, nil
	}

	caps, supported, resp, err := a.capabilitiesWithMeta(ctx)
	if err != nil {
		return snap, err
	}
	if resp.ConnectionEpoch != 0 {
		snap.ConnectionEpoch = resp.ConnectionEpoch
	}
	snap.Supported = supported
	if !supported {
		snap.Writable = false
		snap.ReadOnlyReason = ReasonExtensionsUnsupported
		return snap, nil
	}

	snap.Capabilities = caps
	snap.ServerID = caps.ServerID
	snap.IdentityPersisted = caps.IdentityPersisted
	snap.BootID = caps.BootID

	if trialHold {
		snap.Writable = false
		snap.ReadOnlyReason = ReasonTrialHoldActive
		return snap, nil
	}

	if !caps.IdentityPersisted || caps.ServerID == "" {
		snap.Writable = false
		snap.ReadOnlyReason = ReasonIdentityNotPersisted
		return snap, nil
	}

	// 校验实例身份一致性，防御 A->B->A 或未经重新绑定切换的实例串用。
	expectedServerID := strings.TrimSpace(posture.PinnedServerID)
	a.mu.Lock()
	if expectedServerID != "" && caps.ServerID != expectedServerID {
		a.mu.Unlock()
		snap.Writable = false
		snap.ReadOnlyReason = ReasonServerIDMismatch
		return snap, nil
	}
	if a.boundServerID != "" && a.boundConnEpoch == snap.ConnectionEpoch && a.boundServerID != caps.ServerID {
		a.mu.Unlock()
		snap.Writable = false
		snap.ReadOnlyReason = ReasonServerIDMismatch
		return snap, nil
	}
	// 新连接代次或首次观察到持久化 server_id 时更新内存锚点。
	if a.boundServerID == "" || a.boundConnEpoch != snap.ConnectionEpoch {
		a.boundServerID = caps.ServerID
		a.boundConnEpoch = snap.ConnectionEpoch
	}
	a.lastBootID = caps.BootID
	a.mu.Unlock()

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

func truncateForError(body []byte) string {
	const limit = 256
	trimmed := strings.TrimSpace(string(body))
	if len(trimmed) <= limit {
		return trimmed
	}
	return trimmed[:limit] + "..."
}
