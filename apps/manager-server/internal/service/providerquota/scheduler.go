package providerquota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

const (
	MaxGlobalQuotaConcurrency = 4
	ManualRefreshThrottle     = 5 * time.Second
	Default429BackoffSeconds  = 60
	Max429BackoffSeconds      = 3600
)

// RefreshThrottledError 表示手动刷新命中 5s 节流窗，携带剩余 RetryAfterSeconds。
type RefreshThrottledError struct {
	RetryAfterSeconds int
}

func (e *RefreshThrottledError) Error() string {
	return fmt.Sprintf("providerquota: manual refresh throttled, retry after %ds", e.RetryAfterSeconds)
}

// BackoffActiveError 表示该目标或来源正处于 429 Retry-After 退避窗口内。
type BackoffActiveError struct {
	RetryAfterSeconds int
}

func (e *BackoffActiveError) Error() string {
	return fmt.Sprintf("providerquota: source backoff active, retry after %ds", e.RetryAfterSeconds)
}

// RefreshRequest 指定手动或定时刷新的目标与可选参数。
type RefreshRequest struct {
	TargetKind     string
	TargetID       string
	BindingRev     string
	Source         string
	ScopeKey       string
	BypassThrottle bool
	ActorSession   string
}

type singleflightCall struct {
	done chan struct{}
	snap ProviderQuotaSnapshot
	err  error
}

type backoffEntry struct {
	untilMS int64
	strikes int
}

// Service 是多维额度/积分采集引擎与 Lease Outbox 续撤器的统一门面服务：
// - 全局最多 4 路并发 + 单源限速 + Singleflight 同目标同代次合并；
// - 手动刷新 5s 节流 + 遵守 429 Retry-After（缺省 60s 指数退避加抖动）；
// - 异步采集前后全套世代（A->B->A）核验，失配即丢弃；
// - 60s Trial Hold 写冻结期间挂起后台轮询与 Outbox Worker，只读查询返回 ErrTrialHoldUninitialized。
type Service struct {
	authority cpaext.GatewayExtensionAuthority
	repo      *extquota.Repository
	vault     *SecretVault
	fetcher   *AdapterFetcher
	outbox    *LeaseOutboxWorker

	sem          chan struct{}
	nowFunc      func() time.Time
	jitterFactor func(attempt int) float64 // [0.0, 0.25] 有界抖动，单测可注入确定性函数。
	pollTick     time.Duration

	mu               sync.Mutex
	inFlight         map[string]*singleflightCall
	manualRefreshLog map[string]int64
	backoffMap       map[string]*backoffEntry
	sourceLocks      map[string]chan struct{}
	lastServerID     string

	wg     sync.WaitGroup
	stopCh chan struct{}
	once   sync.Once
}

// ServiceOptions 允许测试或装配方注入自定义时钟、HTTP 客户端与并发参数。
type ServiceOptions struct {
	HTTPClient    *http.Client
	WriterID      string
	NowFunc       func() time.Time
	PollTick      time.Duration
	MaxConcurrent int
}

// NewService 创建完整额度与积分采集引擎服务实例。
func NewService(
	authority cpaext.GatewayExtensionAuthority,
	repo *extquota.Repository,
	vault *SecretVault,
	opts ServiceOptions,
) *Service {
	maxConc := opts.MaxConcurrent
	if maxConc <= 0 || maxConc > MaxGlobalQuotaConcurrency {
		maxConc = MaxGlobalQuotaConcurrency
	}
	nowFn := opts.NowFunc
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	pollTick := opts.PollTick
	if pollTick <= 0 {
		pollTick = 15 * time.Second
	}

	fetcher := NewAdapterFetcher(authority, vault, opts.HTTPClient)
	fetcher.nowFunc = nowFn
	if vault != nil {
		vault.nowFunc = nowFn
	}
	outbox := NewLeaseOutboxWorker(authority, repo, opts.WriterID)
	outbox.nowFunc = nowFn

	return &Service{
		authority: authority,
		repo:      repo,
		vault:     vault,
		fetcher:   fetcher,
		outbox:    outbox,
		sem:       make(chan struct{}, maxConc),
		nowFunc:   nowFn,
		jitterFactor: func(attempt int) float64 {
			// 有界确定性抖动，避免同批 429 齐步重试。
			return float64(attempt%5) * 0.05
		},
		pollTick:         pollTick,
		inFlight:         make(map[string]*singleflightCall),
		manualRefreshLog: make(map[string]int64),
		backoffMap:       make(map[string]*backoffEntry),
		sourceLocks:      make(map[string]chan struct{}),
		stopCh:           make(chan struct{}),
	}
}

// Outbox 返回内部 LeaseOutboxWorker 供诊断与测试验证。
func (s *Service) Outbox() *LeaseOutboxWorker { return s.outbox }

// Vault 返回内部 AES-256-GCM SecretVault。
func (s *Service) Vault() *SecretVault { return s.vault }

// Fetcher 返回内部 AdapterFetcher（便于测试桩注入）。
func (s *Service) Fetcher() *AdapterFetcher { return s.fetcher }

// Start 启动后台定时轮询与 Outbox 续撤 Worker；在 60s Trial Hold 或表未就绪时自动挂起不启动采集。
func (s *Service) Start(ctx context.Context) {
	if s == nil {
		return
	}
	s.outbox.Start(ctx, s.checkFreshEvidenceForRenew)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(s.pollTick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.stopCh:
				return
			case <-ticker.C:
				if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
					continue
				}
				if s.repo == nil {
					continue
				}
				ready, err := s.repo.SchemaReady(ctx)
				if err != nil || !ready {
					continue
				}
				s.runPollCycle(ctx)
			}
		}
	}()
}

// Stop 优雅停止后台轮询与 Outbox Worker。
func (s *Service) Stop() {
	if s == nil {
		return
	}
	s.once.Do(func() { close(s.stopCh) })
	s.wg.Wait()
	s.outbox.Stop()
}

// runPollCycle 检查所有已启用且到达轮询周期的配置并在并发限额内触发抓取。
func (s *Service) runPollCycle(ctx context.Context) {
	done, blocked := middleware.BeginBackgroundMutation()
	if blocked {
		return
	}
	defer done()

	serverID := s.resolveServerIDForRead(ctx)
	if serverID == "" {
		return
	}
	configs, err := s.repo.ListQuotaConfigs(ctx, serverID, true)
	if err != nil || len(configs) == 0 {
		return
	}
	nowMS := s.nowFunc().UTC().UnixMilli()
	var cycleWG sync.WaitGroup
	for _, cfgRec := range configs {
		if ctx.Err() != nil {
			break
		}
		// 检查距离上次尝试是否已到达 poll_interval_sec。
		snaps, _ := s.repo.ListQuotaSnapshots(ctx, serverID, []extquota.TargetFilter{{
			TargetKind: cfgRec.TargetKind,
			TargetID:   cfgRec.TargetID,
		}})
		var lastAttemptMS int64
		for _, sn := range snaps {
			if sn.Source == cfgRec.Source && sn.LastAttemptAtMS > lastAttemptMS {
				lastAttemptMS = sn.LastAttemptAtMS
			}
		}
		intervalMS := int64(cfgRec.PollIntervalSec) * 1000
		if intervalMS < int64(MinPollIntervalSec)*1000 {
			intervalMS = int64(DefaultPollIntervalSec) * 1000
		}
		if lastAttemptMS > 0 && nowMS-lastAttemptMS < intervalMS {
			continue
		}

		c := cfgRec
		cycleWG.Add(1)
		go func() {
			defer cycleWG.Done()
			_, _ = s.RefreshTarget(ctx, RefreshRequest{
				TargetKind:     c.TargetKind,
				TargetID:       c.TargetID,
				Source:         c.Source,
				ScopeKey:       c.ScopeKey,
				BypassThrottle: true,
			})
		}()
	}
	cycleWG.Wait()
}

// QuerySnapshots 只读批量查询已持久化快照（绝不触发上游网络请求），并附加活跃租约徽章。
// 当 Wave 1 表在 60s Trial Hold 期间尚未创建时返回 extquota.ErrTrialHoldUninitialized。
func (s *Service) QuerySnapshots(ctx context.Context, targets []extquota.TargetFilter) (string, []ProviderQuotaSnapshot, error) {
	if s == nil || s.repo == nil {
		return "", nil, extquota.ErrTrialHoldUninitialized
	}
	ready, err := s.repo.SchemaReady(ctx)
	if err != nil {
		return "", nil, err
	}
	if !ready {
		return "", nil, extquota.ErrTrialHoldUninitialized
	}

	serverID := s.resolveServerIDForRead(ctx)
	records, err := s.repo.ListQuotaSnapshots(ctx, serverID, targets)
	if err != nil {
		return serverID, nil, err
	}
	slots, _ := s.repo.ListLeaseSlots(ctx, serverID, true)
	leaseByTarget := make(map[string]*LeaseBadge, len(slots))
	nowMS := s.nowFunc().UTC().UnixMilli()
	for _, sl := range slots {
		if sl.DesiredState != extquota.LeaseStateActive {
			continue
		}
		if sl.LeaseExpiresAtMS > 0 && sl.LeaseExpiresAtMS <= nowMS {
			continue
		}
		key := sl.TargetKind + ":" + sl.TargetID
		if _, exists := leaseByTarget[key]; !exists {
			leaseByTarget[key] = &LeaseBadge{
				Action:           sl.Action,
				Source:           sl.Source,
				Reason:           sl.Reason,
				ExpiresAtMS:      sl.LeaseExpiresAtMS,
				Suppressed:       sl.Suppressed,
				SuppressedReason: sl.SuppressedReason,
			}
		}
	}

	// 按 target_kind + target_id 去重合并为面向前端的 ProviderQuotaSnapshot 列表。
	out := make([]ProviderQuotaSnapshot, 0, len(records))
	seen := make(map[string]bool, len(records))
	for _, rec := range records {
		key := rec.TargetKind + ":" + rec.TargetID + ":" + rec.Source
		if seen[key] {
			continue
		}
		seen[key] = true
		snap := snapshotRecordToDTO(rec)
		if badge := leaseByTarget[rec.TargetKind+":"+rec.TargetID]; badge != nil {
			snap.LeaseBadge = badge
		}
		out = append(out, snap)
	}
	return serverID, out, nil
}

// ListConfigs 查询所有已保存的额度配置（附带 has_secret 与 secret_updated_at_ms，不含明文）。
func (s *Service) ListConfigs(ctx context.Context) ([]ProviderQuotaConfig, error) {
	if s == nil || s.repo == nil {
		return nil, extquota.ErrTrialHoldUninitialized
	}
	ready, err := s.repo.SchemaReady(ctx)
	if err != nil {
		return nil, err
	}
	if !ready {
		return nil, extquota.ErrTrialHoldUninitialized
	}
	serverID := s.resolveServerIDForRead(ctx)
	recs, err := s.repo.ListQuotaConfigs(ctx, serverID, false)
	if err != nil {
		return nil, err
	}
	out := make([]ProviderQuotaConfig, 0, len(recs))
	for _, rec := range recs {
		dto := configRecordToDTO(rec)
		if s.vault != nil {
			refID := firstNonEmptyStr(rec.SecretRefID, CanonicalSecretRefID(rec.ServerID, rec.TargetID, rec.Source))
			if meta, ok, _ := s.vault.GetMeta(ctx, refID); ok {
				dto.HasSecret = true
				dto.SecretUpdatedAt = meta.SecretUpdatedAtMS
				dto.SecretRefID = meta.SecretRefID
			}
		}
		out = append(out, dto)
	}
	return out, nil
}

// SaveConfig 校验并持久化额度配置。
// 若将 auto_action 降级为 none 或关闭 enabled，自动触发对应范围的停用前封存 FenceAndDisable！
func (s *Service) SaveConfig(ctx context.Context, cfg ProviderQuotaConfig, actorSession string) (ProviderQuotaConfig, *FenceResult, error) {
	if err := ValidateConfig(&cfg); err != nil {
		return ProviderQuotaConfig{}, nil, err
	}
	if s == nil || s.repo == nil {
		return ProviderQuotaConfig{}, nil, extquota.ErrTrialHoldUninitialized
	}
	authSnap, err := s.snapshotAuthorityOrDefault(ctx)
	if err != nil && !errors.Is(err, cpaext.ErrAuthorityNotConfigured) {
		return ProviderQuotaConfig{}, nil, err
	}
	serverID := firstNonEmptyStr(authSnap.ServerID, "local")
	scopeKey := firstNonEmptyStr(cfg.ScopeKey, extquota.DefaultScopeKey)
	nowMS := s.nowFunc().UTC().UnixMilli()

	// 读取旧配置判断是否需要触发停用封存。
	prev, prevErr := s.repo.GetQuotaConfig(ctx, serverID, cfg.TargetKind, cfg.TargetID, cfg.Source, scopeKey)
	needFence := prevErr == nil &&
		prev.AutoAction != AutoActionNone &&
		(!cfg.Enabled || cfg.AutoAction == AutoActionNone)

	var fenceRes *FenceResult
	if needFence {
		res, _ := s.outbox.FenceAndDisable(ctx, authSnap, FenceRequest{
			InstallationID: authSnap.InstallationID,
			ConnectionID:   authSnap.ConnectionID,
			Source:         cfg.Source,
			TargetKind:     cfg.TargetKind,
			TargetID:       cfg.TargetID,
			Reason:         "quota_auto_action_disabled",
		})
		fenceRes = &res
	} else if cfg.Enabled && cfg.AutoAction != AutoActionNone {
		s.outbox.UnfenceScope(cfg.Source, cfg.TargetKind, cfg.TargetID)
	}

	policyRev, err := s.repo.BumpPolicyRev(ctx,
		firstNonEmptyStr(authSnap.InstallationID, "default"),
		firstNonEmptyStr(authSnap.ConnectionID, "default"),
		serverID, authSnap.BootID, authSnap.ConnectionEpoch, nowMS,
	)
	if err != nil {
		return ProviderQuotaConfig{}, fenceRes, err
	}

	thresholdJSON := "{}"
	if cfg.Threshold != nil {
		if b, mErr := json.Marshal(cfg.Threshold); mErr == nil {
			thresholdJSON = string(b)
		}
	}
	extraMap := make(map[string]any, len(cfg.ExtraConfig)+2)
	for k, v := range cfg.ExtraConfig {
		extraMap[k] = v
	}
	if cfg.AccountID != "" {
		extraMap["account_id"] = cfg.AccountID
	}
	if cfg.WorkspaceID != "" {
		extraMap["workspace_id"] = cfg.WorkspaceID
	}
	extraJSON := "{}"
	if len(extraMap) > 0 {
		if b, mErr := json.Marshal(extraMap); mErr == nil {
			extraJSON = string(b)
		}
	}

	secretRefID := strings.TrimSpace(cfg.SecretRefID)
	if secretRefID == "" && (cfg.Source == SourceOpenRouterAccount || cfg.Source == SourceOpenDesign || cfg.Source == SourceNewAPIUser) {
		secretRefID = CanonicalSecretRefID(serverID, cfg.TargetID, cfg.Source)
	}

	rec := extquota.QuotaConfigRecord{
		ServerID:        serverID,
		TargetKind:      cfg.TargetKind,
		TargetID:        cfg.TargetID,
		Source:          cfg.Source,
		ScopeKey:        scopeKey,
		Enabled:         cfg.Enabled,
		PollIntervalSec: cfg.PollIntervalSec,
		AutoAction:      cfg.AutoAction,
		ThresholdJSON:   thresholdJSON,
		SecretRefID:     secretRefID,
		CustomEndpoint:  cfg.CustomEndpoint,
		ExtraConfigJSON: extraJSON,
		PolicyRev:       policyRev,
		UpdatedAtMS:     nowMS,
	}
	if err := s.repo.UpsertQuotaConfig(ctx, rec); err != nil {
		return ProviderQuotaConfig{}, fenceRes, err
	}

	_ = s.repo.InsertAuditEvent(ctx, extquota.AuditEventRecord{
		EventID:      fmt.Sprintf("cfg_%s_%d", cfg.TargetID, nowMS),
		ServerID:     serverID,
		Category:     "quota_config",
		Action:       "upsert",
		ActorSession: actorSession,
		TargetID:     cfg.TargetID,
		DetailJSON:   fmt.Sprintf(`{"source":%q,"enabled":%t,"auto_action":%q,"poll_interval_sec":%d}`, cfg.Source, cfg.Enabled, cfg.AutoAction, cfg.PollIntervalSec),
		CreatedAtMS:  nowMS,
	})

	out := configRecordToDTO(rec)
	if s.vault != nil && secretRefID != "" {
		if meta, ok, _ := s.vault.GetMeta(ctx, secretRefID); ok {
			out.HasSecret = true
			out.SecretUpdatedAt = meta.SecretUpdatedAtMS
		}
	}
	return out, fenceRes, nil
}

// RefreshTarget 执行单目标实时采集：
// 1. 手动刷新 5s 节流；
// 2. 429 Retry-After 退避校验；
// 3. Singleflight 同目标同代次合并 + 全局最多 4 并发 + 单源串行/限速；
// 4. 异步采集前后 A->B->A 世代核验；
// 5. 真值表评估 + 失败/分页不全重置计数且保留上次成功快照 (stale: true) + 连续达标入队 Outbox / 滞回恢复立即撤销。
func (s *Service) RefreshTarget(ctx context.Context, req RefreshRequest) (ProviderQuotaSnapshot, error) {
	if s == nil || s.repo == nil {
		return ProviderQuotaSnapshot{}, extquota.ErrTrialHoldUninitialized
	}
	ready, err := s.repo.SchemaReady(ctx)
	if err != nil {
		return ProviderQuotaSnapshot{}, err
	}
	if !ready {
		return ProviderQuotaSnapshot{}, extquota.ErrTrialHoldUninitialized
	}

	req.TargetKind = firstNonEmptyStr(req.TargetKind, "provider")
	req.TargetID = strings.TrimSpace(req.TargetID)
	req.ScopeKey = firstNonEmptyStr(req.ScopeKey, extquota.DefaultScopeKey)
	if req.TargetID == "" {
		return ProviderQuotaSnapshot{}, fmt.Errorf("%w: target_id is required", ErrInvalidConfig)
	}

	// 捕获采集前权威快照与控制面代次（用于防 A->B->A 串用）。
	beforeSnap, authErr := s.snapshotAuthorityOrDefault(ctx)
	if authErr != nil && !errors.Is(authErr, cpaext.ErrAuthorityNotConfigured) {
		return ProviderQuotaSnapshot{}, authErr
	}
	serverID := firstNonEmptyStr(beforeSnap.ServerID, "local")

	// 加载持久化配置（若未指定 source 则查找该目标的已保存配置）。
	var cfg ProviderQuotaConfig
	if strings.TrimSpace(req.Source) != "" {
		rec, gErr := s.repo.GetQuotaConfig(ctx, serverID, req.TargetKind, req.TargetID, strings.ToLower(strings.TrimSpace(req.Source)), req.ScopeKey)
		if gErr == nil {
			cfg = configRecordToDTO(rec)
		} else {
			cfg = ProviderQuotaConfig{
				TargetKind:      req.TargetKind,
				TargetID:        req.TargetID,
				Source:          strings.ToLower(strings.TrimSpace(req.Source)),
				ScopeKey:        req.ScopeKey,
				Enabled:         true,
				PollIntervalSec: DefaultPollIntervalSec,
				AutoAction:      AutoActionNone,
			}
		}
	} else {
		allCfgs, lErr := s.repo.ListQuotaConfigs(ctx, serverID, false)
		if lErr != nil {
			return ProviderQuotaSnapshot{}, lErr
		}
		found := false
		for _, rec := range allCfgs {
			if rec.TargetKind == req.TargetKind && rec.TargetID == req.TargetID {
				cfg = configRecordToDTO(rec)
				found = true
				break
			}
		}
		if !found {
			return ProviderQuotaSnapshot{
				TargetKind: req.TargetKind,
				TargetID:   req.TargetID,
				Source:     SourceDisabled,
				Status:     SnapshotStatusUnconfigured,
				Metrics:    []QuotaMetricItem{},
			}, nil
		}
	}

	bindingRev := firstNonEmptyStr(req.BindingRev, "default")
	nowMS := s.nowFunc().UTC().UnixMilli()
	throttleKey := serverID + "|" + cfg.TargetKind + "|" + cfg.TargetID + "|" + cfg.Source
	sfKey := serverID + "|" + cfg.TargetKind + "|" + cfg.TargetID + "|" + bindingRev + "|" + cfg.Source + "|" + req.ScopeKey

	// 原子执行 Singleflight 合并 -> 5s 手动刷新节流 -> 429 Retry-After 退避检查，避免并发竞态。
	s.mu.Lock()
	if existing, ok := s.inFlight[sfKey]; ok {
		s.mu.Unlock()
		select {
		case <-existing.done:
			return existing.snap, existing.err
		case <-ctx.Done():
			return ProviderQuotaSnapshot{}, ctx.Err()
		}
	}
	if !req.BypassThrottle {
		if lastMS, ok := s.manualRefreshLog[throttleKey]; ok {
			elapsed := time.Duration(nowMS-lastMS) * time.Millisecond
			if elapsed < ManualRefreshThrottle {
				remSec := int(math.Ceil((ManualRefreshThrottle - elapsed).Seconds()))
				if remSec < 1 {
					remSec = 1
				}
				s.mu.Unlock()
				return ProviderQuotaSnapshot{}, &RefreshThrottledError{RetryAfterSeconds: remSec}
			}
		}
	}
	if entry, ok := s.backoffMap[throttleKey]; ok && entry.untilMS > nowMS {
		remSec := int(math.Ceil(float64(entry.untilMS-nowMS) / 1000.0))
		if remSec < 1 {
			remSec = 1
		}
		s.mu.Unlock()
		return ProviderQuotaSnapshot{}, &BackoffActiveError{RetryAfterSeconds: remSec}
	}
	if !req.BypassThrottle {
		s.manualRefreshLog[throttleKey] = nowMS
	}
	call := &singleflightCall{done: make(chan struct{})}
	s.inFlight[sfKey] = call
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.inFlight, sfKey)
		s.mu.Unlock()
		close(call.done)
	}()

	snap, execErr := s.executeRefreshOnce(ctx, beforeSnap, serverID, bindingRev, cfg, throttleKey)
	call.snap = snap
	call.err = execErr
	return snap, execErr
}

func (s *Service) executeRefreshOnce(
	ctx context.Context,
	beforeAuth cpaext.AuthoritySnapshot,
	serverID string,
	bindingRev string,
	cfg ProviderQuotaConfig,
	throttleKey string,
) (ProviderQuotaSnapshot, error) {
	// 获取采集前控制面策略代次，用于防 A->B->A 及并发策略变更串用。
	instID := firstNonEmptyStr(beforeAuth.InstallationID, "default")
	connID := firstNonEmptyStr(beforeAuth.ConnectionID, "default")
	var beforePolicyRev uint64
	if ep, err := s.repo.GetControlEpoch(ctx, instID, connID); err == nil {
		beforePolicyRev = ep.PolicyRev
	}
	beforeGen := cpaext.GenerationTuple{
		ServerID:          beforeAuth.ServerID,
		IdentityPersisted: beforeAuth.IdentityPersisted,
		BootID:            beforeAuth.BootID,
		ConnectionEpoch:   beforeAuth.ConnectionEpoch,
		BindingRev:        bindingRev,
		PolicyRev:         beforePolicyRev,
	}

	// 获取全局最多 4 路并发信号量 + 单源并发限速锁。
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return ProviderQuotaSnapshot{}, ctx.Err()
	}
	srcSem := s.sourceSemaphore(cfg.Source)
	select {
	case srcSem <- struct{}{}:
		defer func() { <-srcSem }()
	case <-ctx.Done():
		return ProviderQuotaSnapshot{}, ctx.Err()
	}

	fetchRes, fetchErr := s.fetcher.Fetch(ctx, serverID, bindingRev, cfg)
	nowMS := s.nowFunc().UTC().UnixMilli()

	// 处理 429 Retry-After 退避（缺失时默认 60s 指数退避 + 有界抖动）。
	if fetchRes.InnerHTTPStatus == http.StatusTooManyRequests || fetchRes.RetryAfterSeconds > 0 {
		s.record429Backoff(throttleKey, fetchRes.RetryAfterSeconds, nowMS)
	} else if fetchErr == nil && fetchRes.Complete {
		s.clearBackoff(throttleKey)
	}

	// 采集完成后二次校验全套世代（防御 A->B->A 或采集期间目标/策略变更）。
	if s.authority != nil && beforeAuth.ServerID != "" {
		afterAuth, afterErr := s.snapshotAuthorityOrDefault(ctx)
		if afterErr == nil {
			var afterPolicyRev uint64
			if ep, err := s.repo.GetControlEpoch(ctx, instID, connID); err == nil {
				afterPolicyRev = ep.PolicyRev
			}
			afterGen := cpaext.GenerationTuple{
				ServerID:          afterAuth.ServerID,
				IdentityPersisted: afterAuth.IdentityPersisted,
				BootID:            afterAuth.BootID,
				ConnectionEpoch:   afterAuth.ConnectionEpoch,
				BindingRev:        bindingRev,
				PolicyRev:         afterPolicyRev,
			}
			if valErr := cpaext.ValidateGeneration(beforeGen, afterGen, false); valErr != nil {
				return ProviderQuotaSnapshot{}, valErr
			}
		}
	}

	// 读取同范围上一条快照以计算连续计数与失败保底保留。
	prevRec, prevErr := s.repo.GetQuotaSnapshot(ctx, serverID, cfg.TargetKind, cfg.TargetID, bindingRev, cfg.Source, extquota.DefaultPoolKey, extquota.DefaultModelScope, extquota.DefaultWindowKey)
	hasPrev := prevErr == nil

	// 采集失败或分页不完整：重置连续耗尽计数为 0，保留上次成功快照并标 stale=true，绝不清空旧池或发租约！
	if fetchErr != nil || !fetchRes.Complete {
		errMsg := fetchRes.ErrorMessage
		if errMsg == "" && fetchErr != nil {
			errMsg = fetchErr.Error()
		}
		if errMsg == "" && !fetchRes.Complete {
			errMsg = "上游分页不完整，本次样本已忽略"
		}
		failRec := extquota.QuotaSnapshotRecord{
			ServerID:             serverID,
			TargetKind:           cfg.TargetKind,
			TargetID:             cfg.TargetID,
			BindingRev:           bindingRev,
			Source:               cfg.Source,
			PoolKey:              extquota.DefaultPoolKey,
			ModelScope:           extquota.DefaultModelScope,
			WindowKey:            extquota.DefaultWindowKey,
			LastAttemptStatus:    SnapshotStatusError,
			LastAttemptError:     errMsg,
			LastAttemptAtMS:      nowMS,
			ConsecutiveExhausted: 0,
			ObservationSeq:       prevRec.ObservationSeq,
			Stale:                hasPrev && prevRec.LastSuccessAtMS > 0,
			UpdatedAtMS:          nowMS,
		}
		_ = s.repo.UpsertQuotaSnapshot(ctx, failRec, true)
		saved, gErr := s.repo.GetQuotaSnapshot(ctx, serverID, cfg.TargetKind, cfg.TargetID, bindingRev, cfg.Source, extquota.DefaultPoolKey, extquota.DefaultModelScope, extquota.DefaultWindowKey)
		if gErr == nil {
			dto := snapshotRecordToDTO(saved)
			if dto.ErrorCode == "" {
				dto.ErrorCode = fetchRes.ErrorCode
			}
			return dto, nil
		}
		return ProviderQuotaSnapshot{
			TargetKind:   cfg.TargetKind,
			TargetID:     cfg.TargetID,
			BindingRev:   bindingRev,
			Source:       cfg.Source,
			Status:       SnapshotStatusError,
			Stale:        false,
			CheckedAtMS:  nowMS,
			ErrorCode:    fetchRes.ErrorCode,
			ErrorMessage: errMsg,
			Metrics:      []QuotaMetricItem{},
		}, nil
	}

	// 完整新鲜样本：推进 observation_seq，执行第 4.1 节真值表与滞回防抖评估。
	nextObsSeq := prevRec.ObservationSeq + 1
	verdicts := EvaluateTruthTable(cfg.Source, cfg.TargetKind, cfg.TargetID, fetchRes.Metrics, fetchRes.HardBlock, cfg.Threshold, nowMS)

	// 查找该目标当前活跃租约，用于判断是否需要立即撤销。
	activeSlots, _ := s.repo.ListLeaseSlots(ctx, serverID, true)
	activeByConstraint := make(map[string]extquota.LeaseSlotRecord, len(activeSlots))
	for _, sl := range activeSlots {
		if sl.TargetID == cfg.TargetID && sl.Source == cfg.Source && sl.BindingRev == bindingRev && sl.DesiredState == extquota.LeaseStateActive {
			activeByConstraint[sl.ConstraintID+"|"+sl.ModelScope] = sl
		}
	}

	maxNextConsecutive := 0
	canMutateLease := cfg.AutoAction != AutoActionNone && beforeAuth.Writable && beforeAuth.IdentityPersisted && beforeAuth.ServerID != ""

	for _, verdict := range verdicts {
		activeSlot, hasActive := activeByConstraint[verdict.ConstraintID+"|"+verdict.ModelScope]
		decision := EvaluateSampleTransition(verdict, prevRec.ConsecutiveExhausted, hasActive, true, cfg.Threshold)
		if decision.NextConsecutiveExhausted > maxNextConsecutive {
			maxNextConsecutive = decision.NextConsecutiveExhausted
		}

		// 记录策略评估证据。
		_ = s.repo.InsertPolicyEvidence(ctx, extquota.PolicyEvidenceRecord{
			EvidenceID:   fmt.Sprintf("ev_%s_%s_%d_%d", cfg.TargetID, verdict.ConstraintID, nextObsSeq, nowMS),
			ServerID:     serverID,
			TargetKind:   verdict.EffectTargetKind,
			TargetID:     verdict.EffectTargetID,
			BindingRev:   bindingRev,
			Source:       cfg.Source,
			ModelScope:   verdict.ModelScope,
			ConstraintID: verdict.ConstraintID,
			Verdict:      verdict.Verdict,
			SampleCount:  decision.NextConsecutiveExhausted,
			DetailJSON:   fmt.Sprintf(`{"reason":%q,"decision":%q}`, verdict.Reason, decision.Decision),
			ObservedAtMS: nowMS,
		})

		if !canMutateLease {
			continue
		}

		switch decision.Decision {
		case DecisionLease:
			_, _, enqErr := s.outbox.EnqueuePut(ctx, beforeAuth, LeasePutInput{
				InstallationID:     instID,
				ConnectionID:       connID,
				ServerID:           serverID,
				BootID:             beforeAuth.BootID,
				ConnectionEpoch:    beforeAuth.ConnectionEpoch,
				PolicyRev:          beforePolicyRev,
				TargetKind:         decision.EffectTargetKind,
				TargetID:           decision.EffectTargetID,
				BindingRev:         bindingRev,
				ModelScope:         decision.ModelScope,
				Source:             cfg.Source,
				Reason:             decision.Reason,
				ConstraintID:       decision.ConstraintID,
				Action:             cfg.AutoAction,
				PollIntervalSec:    cfg.PollIntervalSec,
				ResetAtMS:          decision.ResetAtMS,
				RequireAlternative: cfg.AutoAction == AutoActionDeprioritize,
			})
			if enqErr == nil {
				_, _ = s.outbox.FlushOutbox(ctx, serverID, beforeAuth.BootID)
			}

		case DecisionRevoke:
			if hasActive {
				_, _, enqErr := s.outbox.EnqueueDelete(ctx, beforeAuth, LeaseDeleteInput{
					InstallationID: instID,
					ConnectionID:   connID,
					ServerID:       serverID,
					BootID:         beforeAuth.BootID,
					SlotID:         activeSlot.SlotID,
					TargetKind:     activeSlot.TargetKind,
					TargetID:       activeSlot.TargetID,
					BindingRev:     activeSlot.BindingRev,
					ModelScope:     activeSlot.ModelScope,
					Source:         activeSlot.Source,
					Reason:         activeSlot.Reason,
					ConstraintID:   activeSlot.ConstraintID,
					Action:         activeSlot.Action,
					PolicyRev:      beforePolicyRev,
				})
				if enqErr == nil {
					_, _ = s.outbox.FlushOutbox(ctx, serverID, beforeAuth.BootID)
				}
			}
		}
	}

	canSum := fetchRes.CanSumKeys
	snapDTO := ProviderQuotaSnapshot{
		TargetKind:     cfg.TargetKind,
		TargetID:       cfg.TargetID,
		BindingRev:     bindingRev,
		Source:         cfg.Source,
		Status:         SnapshotStatusOK,
		Stale:          false,
		CanSumKeys:     &canSum,
		CheckedAtMS:    nowMS,
		LastSuccessMS:  nowMS,
		NextRefreshMS:  nowMS + int64(cfg.PollIntervalSec)*1000,
		CompactSummary: BuildCompactSummary(fetchRes.Metrics),
		Metrics:        fetchRes.Metrics,
	}
	payloadBytes, _ := json.Marshal(snapDTO)
	_ = s.repo.UpsertQuotaSnapshot(ctx, extquota.QuotaSnapshotRecord{
		ServerID:             serverID,
		TargetKind:           cfg.TargetKind,
		TargetID:             cfg.TargetID,
		BindingRev:           bindingRev,
		Source:               cfg.Source,
		PoolKey:              extquota.DefaultPoolKey,
		ModelScope:           extquota.DefaultModelScope,
		WindowKey:            extquota.DefaultWindowKey,
		LastSuccessJSON:      string(payloadBytes),
		LastSuccessAtMS:      nowMS,
		LastAttemptStatus:    SnapshotStatusOK,
		LastAttemptError:     "",
		LastAttemptAtMS:      nowMS,
		ConsecutiveExhausted: maxNextConsecutive,
		ObservationSeq:       nextObsSeq,
		Stale:                false,
		UpdatedAtMS:          nowMS,
	}, false)

	return snapDTO, nil
}

// checkFreshEvidenceForRenew 为 LeaseOutboxWorker 的 TTL/2 续期检查提供实时新鲜证据核验。
func (s *Service) checkFreshEvidenceForRenew(ctx context.Context, slot extquota.LeaseSlotRecord) (bool, int, *int64, error) {
	snaps, err := s.repo.ListQuotaSnapshots(ctx, slot.ServerID, []extquota.TargetFilter{{
		TargetKind: slot.TargetKind,
		TargetID:   slot.TargetID,
	}})
	if err != nil {
		return false, 0, nil, err
	}
	var matched *extquota.QuotaSnapshotRecord
	for i := range snaps {
		sn := &snaps[i]
		if sn.Source == slot.Source && sn.BindingRev == slot.BindingRev {
			matched = sn
			break
		}
	}
	// 严格要求：必须存在比该租约上次更新时间更新的、未过期的完整成功快照，才允许续期！
	if matched == nil || matched.Stale || matched.LastSuccessAtMS <= slot.UpdatedAtMS || matched.LastSuccessJSON == "" {
		return false, 0, nil, nil
	}

	var dto ProviderQuotaSnapshot
	if err := json.Unmarshal([]byte(matched.LastSuccessJSON), &dto); err != nil {
		return false, 0, nil, err
	}
	pollSec := DefaultPollIntervalSec
	var threshold *ThresholdConfig
	if cfgRec, cErr := s.repo.GetQuotaConfig(ctx, slot.ServerID, slot.TargetKind, slot.TargetID, slot.Source, extquota.DefaultScopeKey); cErr == nil {
		cfgDTO := configRecordToDTO(cfgRec)
		pollSec = cfgDTO.PollIntervalSec
		threshold = cfgDTO.Threshold
	}
	nowMS := s.nowFunc().UTC().UnixMilli()
	verdicts := EvaluateTruthTable(slot.Source, slot.TargetKind, slot.TargetID, dto.Metrics, false, threshold, nowMS)
	for _, v := range verdicts {
		if v.ConstraintID == slot.ConstraintID && normalizeModelScope(v.ModelScope) == normalizeModelScope(slot.ModelScope) {
			return v.Verdict == VerdictExhausted, pollSec, v.ResetAtMS, nil
		}
	}
	return false, pollSec, nil, nil
}

// ListLeases 只读列出本地持久化租约槽位与对账状态（表未建时返回 ErrTrialHoldUninitialized）。
func (s *Service) ListLeases(ctx context.Context) (string, string, []cpaext.RuntimeOverrideSlotDTO, error) {
	if s == nil || s.repo == nil {
		return "", "", nil, extquota.ErrTrialHoldUninitialized
	}
	ready, err := s.repo.SchemaReady(ctx)
	if err != nil {
		return "", "", nil, err
	}
	if !ready {
		return "", "", nil, extquota.ErrTrialHoldUninitialized
	}
	authSnap, _ := s.snapshotAuthorityOrDefault(ctx)
	serverID := firstNonEmptyStr(authSnap.ServerID, "local")
	reconcileStatus := extquota.ReconcileStatusIdle
	if ep, err := s.repo.GetControlEpoch(ctx, firstNonEmptyStr(authSnap.InstallationID, "default"), firstNonEmptyStr(authSnap.ConnectionID, "default")); err == nil {
		reconcileStatus = ep.ReconcileStatus
	}
	slots, err := s.repo.ListLeaseSlots(ctx, serverID, false)
	if err != nil {
		return serverID, reconcileStatus, nil, err
	}
	nowMS := s.nowFunc().UTC().UnixMilli()
	out := make([]cpaext.RuntimeOverrideSlotDTO, 0, len(slots))
	for _, sl := range slots {
		remSec := 0
		active := sl.DesiredState == extquota.LeaseStateActive
		if sl.LeaseExpiresAtMS > nowMS {
			remSec = int((sl.LeaseExpiresAtMS - nowMS) / 1000)
		} else if active && sl.LeaseExpiresAtMS > 0 {
			active = false
		}
		out = append(out, cpaext.RuntimeOverrideSlotDTO{
			SlotID:               sl.SlotID,
			ServerID:             sl.ServerID,
			BootID:               sl.BootID,
			TargetKind:           sl.TargetKind,
			TargetID:             sl.TargetID,
			BindingRev:           sl.BindingRev,
			ModelScope:           sl.ModelScope,
			Source:               sl.Source,
			Reason:               sl.Reason,
			ConstraintID:         sl.ConstraintID,
			Action:               sl.Action,
			WriterEpoch:          sl.WriterEpoch,
			Revision:             sl.MaxRevision,
			RemainingSeconds:     remSec,
			PolicyDeadlineUnixMS: sl.PolicyDeadlineMS,
			Active:               active,
			Suppressed:           sl.Suppressed,
			SuppressedReason:     sl.SuppressedReason,
			UpdatedAtUnixMS:      sl.UpdatedAtMS,
			ExpiresAtUnixMS:      sl.LeaseExpiresAtMS,
		})
	}
	return serverID, reconcileStatus, out, nil
}

// FenceLeases 执行指定范围或全局封存撤销，并写入审计日志。
func (s *Service) FenceLeases(ctx context.Context, req FenceRequest, actorSession string) (FenceResult, error) {
	if s == nil || s.outbox == nil {
		return FenceResult{}, cpaext.ErrAuthorityNotConfigured
	}
	authSnap, _ := s.snapshotAuthorityOrDefault(ctx)
	res, err := s.outbox.FenceAndDisable(ctx, authSnap, req)
	nowMS := s.nowFunc().UTC().UnixMilli()
	_ = s.repo.InsertAuditEvent(ctx, extquota.AuditEventRecord{
		EventID:      fmt.Sprintf("fence_%d", nowMS),
		ServerID:     firstNonEmptyStr(authSnap.ServerID, "local"),
		Category:     "lease",
		Action:       "fence",
		ActorSession: actorSession,
		TargetID:     req.TargetID,
		DetailJSON:   fmt.Sprintf(`{"source":%q,"revoke_all":%t,"status":%q}`, req.Source, req.RevokeAll, res.Status),
		CreatedAtMS:  nowMS,
	})
	return res, err
}

// SaveSecret 使用 AES-256-GCM 加密保存独立查账凭据，仅返回脱敏元数据（has_secret + secret_updated_at_ms）。
func (s *Service) SaveSecret(ctx context.Context, targetID, source, secretRefID, plaintext, actorSession string) (SecretMetadata, error) {
	if s == nil || s.vault == nil {
		return SecretMetadata{}, ErrSecretMasterKeyRequired
	}
	authSnap, _ := s.snapshotAuthorityOrDefault(ctx)
	serverID := firstNonEmptyStr(authSnap.ServerID, "local")
	meta, err := s.vault.SaveSecret(ctx, serverID, targetID, source, secretRefID, plaintext)
	if err != nil {
		return SecretMetadata{}, err
	}
	nowMS := s.nowFunc().UTC().UnixMilli()
	_ = s.repo.InsertAuditEvent(ctx, extquota.AuditEventRecord{
		EventID:      fmt.Sprintf("sec_%s_%d", meta.SecretRefID, nowMS),
		ServerID:     serverID,
		Category:     "quota_secret",
		Action:       "upsert",
		ActorSession: actorSession,
		TargetID:     targetID,
		DetailJSON:   fmt.Sprintf(`{"secret_ref_id":%q,"source":%q}`, meta.SecretRefID, meta.Source),
		CreatedAtMS:  nowMS,
	})
	return meta, nil
}

// ListSecrets 返回全部独立凭据的脱敏元数据（绝不含密文或明文）。
func (s *Service) ListSecrets(ctx context.Context) ([]SecretMetadata, error) {
	if s == nil || s.repo == nil {
		return nil, extquota.ErrTrialHoldUninitialized
	}
	ready, err := s.repo.SchemaReady(ctx)
	if err != nil {
		return nil, err
	}
	if !ready {
		return nil, extquota.ErrTrialHoldUninitialized
	}
	if s.vault == nil {
		return []SecretMetadata{}, nil
	}
	serverID := s.resolveServerIDForRead(ctx)
	return s.vault.ListMetas(ctx, serverID)
}

// DeleteSecret 删除指定独立查账凭据。
func (s *Service) DeleteSecret(ctx context.Context, secretRefID, targetID, source, actorSession string) error {
	if s == nil || s.vault == nil {
		return nil
	}
	authSnap, _ := s.snapshotAuthorityOrDefault(ctx)
	serverID := firstNonEmptyStr(authSnap.ServerID, "local")
	refID := strings.TrimSpace(secretRefID)
	if refID == "" && targetID != "" && source != "" {
		refID = CanonicalSecretRefID(serverID, targetID, source)
	}
	if refID == "" {
		return fmt.Errorf("%w: secret_ref_id or (target_id + source) is required", ErrInvalidConfig)
	}
	if err := s.vault.DeleteSecret(ctx, refID); err != nil {
		return err
	}
	nowMS := s.nowFunc().UTC().UnixMilli()
	_ = s.repo.InsertAuditEvent(ctx, extquota.AuditEventRecord{
		EventID:      fmt.Sprintf("secdel_%s_%d", refID, nowMS),
		ServerID:     serverID,
		Category:     "quota_secret",
		Action:       "delete",
		ActorSession: actorSession,
		TargetID:     targetID,
		DetailJSON:   fmt.Sprintf(`{"secret_ref_id":%q}`, refID),
		CreatedAtMS:  nowMS,
	})
	return nil
}

func (s *Service) sourceSemaphore(source string) chan struct{} {
	key := strings.ToLower(strings.TrimSpace(source))
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.sourceLocks[key]
	if !ok {
		ch = make(chan struct{}, 2)
		s.sourceLocks[key] = ch
	}
	return ch
}

func (s *Service) activeBackoffSeconds(key string, nowMS int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.backoffMap[key]
	if !ok || entry.untilMS <= nowMS {
		return 0
	}
	rem := int(math.Ceil(float64(entry.untilMS-nowMS) / 1000.0))
	if rem < 1 {
		rem = 1
	}
	return rem
}

func (s *Service) record429Backoff(key string, retryAfterSec int, nowMS int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.backoffMap[key]
	if !ok {
		entry = &backoffEntry{}
		s.backoffMap[key] = entry
	}
	entry.strikes++
	waitSec := retryAfterSec
	if waitSec <= 0 {
		// 缺省 Retry-After 时采用 60s 起始的指数退避并叠加有界抖动。
		base := Default429BackoffSeconds << min(entry.strikes-1, 5)
		jitter := 0.0
		if s.jitterFactor != nil {
			jitter = s.jitterFactor(entry.strikes)
		}
		waitSec = int(math.Round(float64(base) * (1.0 + jitter)))
	}
	if waitSec > Max429BackoffSeconds {
		waitSec = Max429BackoffSeconds
	}
	entry.untilMS = nowMS + int64(waitSec)*1000
}

func (s *Service) clearBackoff(key string) {
	s.mu.Lock()
	delete(s.backoffMap, key)
	s.mu.Unlock()
}

func (s *Service) snapshotAuthorityOrDefault(ctx context.Context) (cpaext.AuthoritySnapshot, error) {
	if s.authority == nil {
		s.mu.Lock()
		sid := firstNonEmptyStr(s.lastServerID, "local")
		s.mu.Unlock()
		return cpaext.AuthoritySnapshot{Mode: cpaext.ModeUnknown, ServerID: sid}, cpaext.ErrAuthorityNotConfigured
	}
	snap, err := s.authority.Snapshot(ctx)
	if err == nil && snap.ServerID != "" {
		s.mu.Lock()
		s.lastServerID = snap.ServerID
		s.mu.Unlock()
	}
	return snap, err
}

func (s *Service) resolveServerIDForRead(ctx context.Context) string {
	if s.authority != nil {
		if snap, err := s.authority.Snapshot(ctx); err == nil && snap.ServerID != "" {
			s.mu.Lock()
			s.lastServerID = snap.ServerID
			s.mu.Unlock()
			return snap.ServerID
		}
	}
	s.mu.Lock()
	sid := firstNonEmptyStr(s.lastServerID, "local")
	s.mu.Unlock()
	return sid
}

func snapshotRecordToDTO(rec extquota.QuotaSnapshotRecord) ProviderQuotaSnapshot {
	var dto ProviderQuotaSnapshot
	if rec.LastSuccessJSON != "" {
		_ = json.Unmarshal([]byte(rec.LastSuccessJSON), &dto)
	}
	dto.TargetKind = rec.TargetKind
	dto.TargetID = rec.TargetID
	dto.BindingRev = rec.BindingRev
	dto.Source = rec.Source
	dto.Stale = rec.Stale
	dto.CheckedAtMS = rec.LastAttemptAtMS
	dto.LastSuccessMS = rec.LastSuccessAtMS
	if dto.Metrics == nil {
		dto.Metrics = []QuotaMetricItem{}
	}
	if rec.Stale && rec.LastSuccessAtMS > 0 {
		dto.Status = SnapshotStatusStale
		dto.ErrorMessage = rec.LastAttemptError
	} else if rec.LastAttemptStatus == SnapshotStatusError && rec.LastSuccessAtMS == 0 {
		dto.Status = SnapshotStatusError
		dto.ErrorMessage = rec.LastAttemptError
	} else if dto.Status == "" {
		dto.Status = firstNonEmptyStr(rec.LastAttemptStatus, SnapshotStatusOK)
	}
	if dto.CompactSummary == "" && len(dto.Metrics) > 0 {
		dto.CompactSummary = BuildCompactSummary(dto.Metrics)
	}
	return dto
}

func configRecordToDTO(rec extquota.QuotaConfigRecord) ProviderQuotaConfig {
	dto := ProviderQuotaConfig{
		TargetKind:      rec.TargetKind,
		TargetID:        rec.TargetID,
		Source:          rec.Source,
		ScopeKey:        rec.ScopeKey,
		Enabled:         rec.Enabled,
		PollIntervalSec: rec.PollIntervalSec,
		AutoAction:      rec.AutoAction,
		SecretRefID:     rec.SecretRefID,
		CustomEndpoint:  rec.CustomEndpoint,
	}
	if rec.ThresholdJSON != "" && rec.ThresholdJSON != "{}" {
		var th ThresholdConfig
		if err := json.Unmarshal([]byte(rec.ThresholdJSON), &th); err == nil {
			dto.Threshold = &th
		}
	}
	if rec.ExtraConfigJSON != "" && rec.ExtraConfigJSON != "{}" {
		var extra map[string]any
		if err := json.Unmarshal([]byte(rec.ExtraConfigJSON), &extra); err == nil {
			dto.ExtraConfig = extra
			if v, ok := extra["account_id"].(string); ok {
				dto.AccountID = v
			}
			if v, ok := extra["workspace_id"].(string); ok {
				dto.WorkspaceID = v
			}
		}
	}
	return dto
}
