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

	cpaRoutingTargetsPath     = "/v8/management/routing/targets"
	defaultTargetCatalogTTLMS = 10_000
)

type targetCatalogCache struct {
	serverID        string
	bootID          string
	connectionEpoch uint64
	fetchedAtMS     int64
	revs            map[string]string
}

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
	targetCatalog    *targetCatalogCache
	targetCatalogTTL int64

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
		targetCatalogTTL: defaultTargetCatalogTTLMS,
		stopCh:           make(chan struct{}),
	}
}

// Outbox 返回内部 LeaseOutboxWorker 供诊断与测试验证。
func (s *Service) Outbox() *LeaseOutboxWorker { return s.outbox }

// Vault 返回内部 AES-256-GCM SecretVault。
func (s *Service) Vault() *SecretVault { return s.vault }

// Fetcher 返回内部 AdapterFetcher（便于测试桩注入）。
func (s *Service) Fetcher() *AdapterFetcher { return s.fetcher }

// Start launches background polling, half-lease refresh scanning, and the single
// instance-level outbox dispatcher. Suspended during Trial Hold or write freeze.
func (s *Service) Start(ctx context.Context) {
	if s == nil {
		return
	}
	s.outbox.Start(ctx, nil)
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
				if snap, sErr := s.snapshotAuthorityOrDefault(ctx); sErr == nil && snap.Writable {
					_, _ = s.ScanDueLeaseRenewals(ctx, snap)
				}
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
		// Never poll disabled or invalid/unrecognized quota sources.
		if !cfgRec.Enabled || !IsPollableSource(cfgRec.Source) {
			continue
		}
		// Check whether poll_interval_sec has elapsed since the last attempt.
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

// ListConfigs returns all persisted quota configs for the current server
// (with has_secret and secret_updated_at_ms metadata, never plaintext).
func (s *Service) ListConfigs(ctx context.Context) ([]ProviderQuotaConfig, error) {
	return s.ListConfigsForTarget(ctx, "", "")
}

// ListConfigsForTarget returns all persisted (source, scope_key) quota config
// rows for the specified target (or all configs when both targetKind and targetID
// are empty), enabling clients to inspect and clean up legacy multi-source rows.
func (s *Service) ListConfigsForTarget(ctx context.Context, targetKind, targetID string) ([]ProviderQuotaConfig, error) {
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
	var recs []extquota.QuotaConfigRecord
	if strings.TrimSpace(targetKind) != "" || strings.TrimSpace(targetID) != "" {
		recs, err = s.repo.ListQuotaConfigsByTarget(ctx, serverID, targetKind, targetID)
	} else {
		recs, err = s.repo.ListQuotaConfigs(ctx, serverID, false)
	}
	if err != nil {
		return nil, err
	}
	out := make([]ProviderQuotaConfig, 0, len(recs))
	for _, rec := range recs {
		dto := s.hydrateConfigSecretMeta(ctx, rec)
		out = append(out, dto)
	}
	return out, nil
}

func (s *Service) hydrateConfigSecretMeta(ctx context.Context, rec extquota.QuotaConfigRecord) ProviderQuotaConfig {
	dto := configRecordToDTO(rec)
	if s.vault != nil {
		refID := firstNonEmptyStr(rec.SecretRefID, CanonicalSecretRefID(rec.ServerID, rec.TargetID, rec.Source))
		if meta, ok, _ := s.vault.GetMeta(ctx, refID); ok {
			dto.HasSecret = true
			dto.SecretUpdatedAt = meta.SecretUpdatedAtMS
			dto.SecretRefID = meta.SecretRefID
		}
	}
	return dto
}

// SaveConfig validates and persists a quota configuration, atomically disabling
// and fencing replaced or disabled sources when applicable.
func (s *Service) SaveConfig(ctx context.Context, cfg ProviderQuotaConfig, actorSession string) (ProviderQuotaConfig, *FenceResult, error) {
	res, err := s.SaveConfigDetailed(ctx, cfg, actorSession)
	if err != nil {
		return ProviderQuotaConfig{}, res.Fence, err
	}
	return res.Config, res.Fence, nil
}

// SaveConfigDetailed validates and persists a quota configuration and returns
// the full replacement/fencing outcome (including fence_pending and any previous
// rows atomically disabled in single-primary replacement mode).
func (s *Service) SaveConfigDetailed(ctx context.Context, cfg ProviderQuotaConfig, actorSession string) (SaveConfigResult, error) {
	if err := ValidateConfig(&cfg); err != nil {
		return SaveConfigResult{}, err
	}
	if s == nil || s.repo == nil {
		return SaveConfigResult{}, extquota.ErrTrialHoldUninitialized
	}
	authSnap, err := s.snapshotAuthorityOrDefault(ctx)
	if err != nil && !errors.Is(err, cpaext.ErrAuthorityNotConfigured) {
		return SaveConfigResult{}, err
	}
	serverID := firstNonEmptyStr(authSnap.ServerID, "local")
	scopeKey := firstNonEmptyStr(cfg.ScopeKey, extquota.DefaultScopeKey)
	nowMS := s.nowFunc().UTC().UnixMilli()

	// Inspect all existing config rows for this target to distinguish explicit
	// source replacement, disabling, same-key update, and independent multi-scope additions.
	existingRows, listErr := s.repo.ListQuotaConfigsByTarget(ctx, serverID, cfg.TargetKind, cfg.TargetID)
	if listErr != nil {
		return SaveConfigResult{}, listErr
	}

	disableKeys := make([]extquota.QuotaConfigDisableKey, 0)
	disabledRowSet := make(map[string]bool)
	addDisableKey := func(source, scope string) {
		normSrc := strings.ToLower(strings.TrimSpace(source))
		normScope := firstNonEmptyStr(scope, extquota.DefaultScopeKey)
		if normSrc == "" || (normSrc == cfg.Source && normScope == scopeKey) {
			return
		}
		k := normSrc + "|" + normScope
		if disabledRowSet[k] {
			return
		}
		disabledRowSet[k] = true
		disableKeys = append(disableKeys, extquota.QuotaConfigDisableKey{
			TargetKind: cfg.TargetKind,
			TargetID:   cfg.TargetID,
			Source:     normSrc,
			ScopeKey:   normScope,
		})
	}

	candidateFenceSources := make([]string, 0)
	candidateFenceSeen := make(map[string]bool)
	addFenceCandidate := func(source string) {
		normSrc := strings.ToLower(strings.TrimSpace(source))
		if normSrc == "" || normSrc == SourceDisabled || candidateFenceSeen[normSrc] {
			return
		}
		candidateFenceSeen[normSrc] = true
		candidateFenceSources = append(candidateFenceSources, normSrc)
	}

	if cfg.PreviousSource != "" {
		prevScope := firstNonEmptyStr(cfg.PreviousScopeKey, scopeKey)
		if cfg.PreviousSource != cfg.Source || prevScope != scopeKey {
			addDisableKey(cfg.PreviousSource, prevScope)
			addFenceCandidate(cfg.PreviousSource)
		}
	} else if cfg.Source == SourceDisabled {
		// Switching source to "disabled" without explicit previous_source disables
		// all non-disabled rows in the same scope_key while preserving other distinct scopes.
		for _, ex := range existingRows {
			if ex.Source == SourceDisabled || ex.ScopeKey != scopeKey {
				continue
			}
			if ex.Enabled || ex.AutoAction != AutoActionNone {
				addDisableKey(ex.Source, ex.ScopeKey)
				addFenceCandidate(ex.Source)
			}
		}
	}

	// Check same-key transition from active/auto-action to disabled or auto_action="none".
	for _, ex := range existingRows {
		if ex.Source == cfg.Source && ex.ScopeKey == scopeKey {
			if (ex.AutoAction != AutoActionNone || ex.Enabled) && (!cfg.Enabled || cfg.AutoAction == AutoActionNone) {
				addFenceCandidate(cfg.Source)
			}
		}
	}

	// Filter out any source that still has another active auto-action row on a different scope_key
	// so disabling one scope_key never revokes an independently coexisting scope_key's leases.
	remainingActiveAutoBySource := make(map[string]bool)
	if cfg.Enabled && cfg.AutoAction != AutoActionNone && IsPollableSource(cfg.Source) {
		remainingActiveAutoBySource[cfg.Source] = true
	}
	for _, ex := range existingRows {
		if ex.Source == cfg.Source && ex.ScopeKey == scopeKey {
			continue
		}
		if disabledRowSet[strings.ToLower(strings.TrimSpace(ex.Source))+"|"+firstNonEmptyStr(ex.ScopeKey, extquota.DefaultScopeKey)] {
			continue
		}
		if ex.Enabled && ex.AutoAction != AutoActionNone && IsPollableSource(ex.Source) {
			remainingActiveAutoBySource[strings.ToLower(strings.TrimSpace(ex.Source))] = true
		}
	}

	// Also fence any active lease slots belonging to disabled sources (or orphaned active slots
	// on this target when switching to disabled with no remaining active source).
	if cfg.Source == SourceDisabled && cfg.PreviousSource == "" {
		if activeSlots, sErr := s.repo.ListLeaseSlots(ctx, serverID, true); sErr == nil {
			for _, sl := range activeSlots {
				if sl.TargetKind == cfg.TargetKind && sl.TargetID == cfg.TargetID && !remainingActiveAutoBySource[strings.ToLower(strings.TrimSpace(sl.Source))] {
					addFenceCandidate(sl.Source)
				}
			}
		}
	}

	sourcesToFence := make([]string, 0, len(candidateFenceSources))
	for _, src := range candidateFenceSources {
		if !remainingActiveAutoBySource[src] {
			sourcesToFence = append(sourcesToFence, src)
		}
	}

	// Step 1: Immediately engage local scope fences BEFORE persisting or calling CPA so
	// concurrent in-flight poll goroutines for old sources cannot enqueue any new PUT.
	for _, src := range sourcesToFence {
		s.outbox.FenceScopeLocal(src, cfg.TargetKind, cfg.TargetID)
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
	// F15: Always delete shadow account_id / workspace_id keys from extra_config
	// and write them back ONLY when the explicit top-level field is non-empty,
	// preserving all other unknown keys in extra_config.
	delete(extraMap, "account_id")
	delete(extraMap, "workspace_id")
	trimmedAccountID := strings.TrimSpace(cfg.AccountID)
	trimmedWorkspaceID := strings.TrimSpace(cfg.WorkspaceID)
	if trimmedAccountID != "" {
		extraMap["account_id"] = trimmedAccountID
	}
	if trimmedWorkspaceID != "" {
		extraMap["workspace_id"] = trimmedWorkspaceID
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

	// Invalidate cached routing targets on config updates so subsequent refreshes
	// observe fresh catalog binding_rev values.
	s.InvalidateTargetCatalogCache()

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
		UpdatedAtMS:     nowMS,
	}

	fenceReason := "quota_auto_action_disabled"
	if cfg.PreviousSource != "" && cfg.PreviousSource != cfg.Source {
		fenceReason = "quota_source_switched"
	} else if cfg.Source == SourceDisabled {
		fenceReason = "quota_source_disabled"
	}

	instID := firstNonEmptyStr(authSnap.InstallationID, "default")
	connID := firstNonEmptyStr(authSnap.ConnectionID, "default")

	var (
		disabledRecs []extquota.QuotaConfigRecord
		fenceRes     *FenceResult
		fencePending bool
	)
	if w3Ready, _ := s.repo.Wave3SchemaReady(ctx); w3Ready {
		// Step 2 (Wave 3): Determine positive fence_through if fencing is needed and local writer_epoch is 0.
		var fenceOverride *uint64
		if len(sourcesToFence) > 0 {
			var knownEpoch uint64
			if ep, epErr := s.repo.GetControlEpoch(ctx, instID, connID); epErr == nil {
				knownEpoch = ep.WriterEpoch
			}
			if knownEpoch == 0 && s.authority != nil && cpaext.IsGuardedWriteMode(s.authority) && authSnap.ServerID != "" {
				if listResp, lErr := s.outbox.ReconcileRuntimeOverrides(ctx, authSnap); lErr == nil {
					if listResp.WriterEpoch > knownEpoch {
						knownEpoch = listResp.WriterEpoch
					}
					if listResp.FencedEpoch > knownEpoch {
						knownEpoch = listResp.FencedEpoch
					}
				}
			}
			if knownEpoch > 0 {
				v := knownEpoch
				fenceOverride = &v
			}
		}

		// Step 3 (T3): Single atomic IMMEDIATE tx increments control_rev ONCE,
		// disables old rows, upserts new row, verifies multi-scope_key ownership,
		// cancels pending PUTs, invalidates held claims, and records fence ops + audit.
		beginRes, bErr := s.repo.BeginPolicyChange(ctx, extquota.BeginPolicyChangeRequest{
			InstallationID:        instID,
			ConnectionID:          connID,
			ConnectionEpoch:       authSnap.ConnectionEpoch,
			ServerID:              serverID,
			BootID:                authSnap.BootID,
			WriterID:              s.outbox.writerID,
			UpsertConfig:          &rec,
			DisableKeys:           disableKeys,
			CandidateFenceSources: candidateFenceSources,
			FenceTargetKind:       cfg.TargetKind,
			FenceTargetID:         cfg.TargetID,
			OpIDPrefix:            "cfgfence",
			FenceThroughOverride:  fenceOverride,
			Reason:                fenceReason,
			ActorSession:          actorSession,
			AuditCategory:         "quota_config",
			AuditAction:           "upsert",
			AuditDetailJSON:       fmt.Sprintf(`{"source":%q,"previous_source":%q,"enabled":%t,"auto_action":%q,"poll_interval_sec":%d}`, cfg.Source, cfg.PreviousSource, cfg.Enabled, cfg.AutoAction, cfg.PollIntervalSec),
			NowMS:                 nowMS,
		})
		if bErr != nil {
			return SaveConfigResult{}, bErr
		}
		rec.PolicyRev = beginRes.ControlRev
		disabledRecs = beginRes.DisabledConfigs

		// Step 4: Unfence the new active source only if enabled with auto action and not fenced by shared ownership.
		if cfg.Enabled && cfg.AutoAction != AutoActionNone && IsPollableSource(cfg.Source) {
			s.outbox.UnfenceScope(cfg.Source, cfg.TargetKind, cfg.TargetID)
		}

		// Step 5: Execute remote fences for persisted FenceOps outside SQLite tx.
		if len(beginRes.FenceOps) > 0 {
			execRes, _ := s.outbox.ExecuteFenceOps(ctx, authSnap, beginRes.FenceOps)
			execRes.ControlRev = beginRes.ControlRev
			execRes.CancelledOutbox = beginRes.CancelledOutbox
			execRes.SkippedSharedScopes = beginRes.SkippedSharedScopes
			fenceRes = &execRes
			fencePending = execRes.PendingReconcile
		}
	} else {
		// Pre-Wave3 schema compatibility path (legacy unit tests).
		policyRev, err := s.repo.BumpPolicyRev(ctx, instID, connID, serverID, authSnap.BootID, authSnap.ConnectionEpoch, nowMS)
		if err != nil {
			return SaveConfigResult{}, err
		}
		rec.PolicyRev = policyRev
		var cancelledInTx int64
		disabledRecs, cancelledInTx, err = s.repo.SaveQuotaConfigAndDisableOthers(ctx, rec, disableKeys, sourcesToFence, nowMS)
		if err != nil {
			return SaveConfigResult{}, err
		}
		if cfg.Enabled && cfg.AutoAction != AutoActionNone && IsPollableSource(cfg.Source) {
			s.outbox.UnfenceScope(cfg.Source, cfg.TargetKind, cfg.TargetID)
		}
		if len(sourcesToFence) > 0 {
			fenceRes = &FenceResult{
				Status:          "disabled",
				ReconcileStatus: extquota.ReconcileStatusPendingReconcile,
				CancelledOutbox: cancelledInTx,
			}
			fencePending = true
		}
		_ = s.repo.InsertAuditEvent(ctx, extquota.AuditEventRecord{
			EventID:      fmt.Sprintf("cfg_%s_%d", cfg.TargetID, nowMS),
			ServerID:     serverID,
			Category:     "quota_config",
			Action:       "upsert",
			ActorSession: actorSession,
			TargetID:     cfg.TargetID,
			DetailJSON:   fmt.Sprintf(`{"source":%q,"previous_source":%q,"enabled":%t,"auto_action":%q,"poll_interval_sec":%d,"disabled_count":%d,"fence_pending":%t}`, cfg.Source, cfg.PreviousSource, cfg.Enabled, cfg.AutoAction, cfg.PollIntervalSec, len(disabledRecs), fencePending),
			CreatedAtMS:  nowMS,
		})
	}

	disabledDTOs := make([]ProviderQuotaConfig, 0, len(disabledRecs))
	for _, dr := range disabledRecs {
		disabledDTOs = append(disabledDTOs, s.hydrateConfigSecretMeta(ctx, dr))
	}

	out := s.hydrateConfigSecretMeta(ctx, rec)
	return SaveConfigResult{
		Config:          out,
		Fence:           fenceRes,
		FencePending:    fencePending,
		DisabledConfigs: disabledDTOs,
	}, nil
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

	// Load persisted config (prefer enabled pollable config when source is omitted).
	var cfg ProviderQuotaConfig
	if strings.TrimSpace(req.Source) != "" {
		normSrc := strings.ToLower(strings.TrimSpace(req.Source))
		rec, gErr := s.repo.GetQuotaConfig(ctx, serverID, req.TargetKind, req.TargetID, normSrc, req.ScopeKey)
		if gErr == nil {
			cfg = configRecordToDTO(rec)
		} else {
			cfg = ProviderQuotaConfig{
				TargetKind:      req.TargetKind,
				TargetID:        req.TargetID,
				Source:          normSrc,
				ScopeKey:        req.ScopeKey,
				Enabled:         true,
				PollIntervalSec: DefaultPollIntervalSec,
				AutoAction:      AutoActionNone,
			}
		}
	} else {
		allCfgs, lErr := s.repo.ListQuotaConfigsByTarget(ctx, serverID, req.TargetKind, req.TargetID)
		if lErr != nil {
			return ProviderQuotaSnapshot{}, lErr
		}
		found := false
		for _, rec := range allCfgs {
			if rec.Enabled && IsPollableSource(rec.Source) {
				cfg = configRecordToDTO(rec)
				found = true
				break
			}
		}
		if !found {
			for _, rec := range allCfgs {
				if IsPollableSource(rec.Source) {
					cfg = configRecordToDTO(rec)
					found = true
					break
				}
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

	if !IsPollableSource(cfg.Source) {
		return ProviderQuotaSnapshot{
			TargetKind: req.TargetKind,
			TargetID:   req.TargetID,
			Source:     firstNonEmptyStr(cfg.Source, SourceDisabled),
			Status:     SnapshotStatusUnconfigured,
			Metrics:    []QuotaMetricItem{},
		}, nil
	}

	// Resolve live binding_rev from CPA /v8/management/routing/targets (never falling
	// back to "default"). Manual refreshes bypass catalog cache for immediate freshness.
	forceCatalog := !req.BypassThrottle
	bindingRev, bindingFound, catalogSupported, catErr := s.resolveTargetBindingRev(ctx, beforeSnap, cfg.TargetKind, cfg.TargetID, forceCatalog)
	reqRev := strings.TrimSpace(req.BindingRev)
	if isLegacyOrEmptyBindingRev(reqRev) {
		reqRev = ""
	}
	nowMS := s.nowFunc().UTC().UnixMilli()
	if catalogSupported {
		if catErr != nil || !bindingFound || isLegacyOrEmptyBindingRev(bindingRev) {
			reason := "target missing or binding_rev unavailable in routing catalog"
			if catErr != nil {
				reason = fmt.Sprintf("routing catalog lookup failed: %v", catErr)
			}
			return s.buildBindingUnverifiedSnapshot(ctx, serverID, cfg, "", "binding_unverified", reason, nowMS), nil
		}
		if reqRev != "" && reqRev != bindingRev {
			return s.buildBindingUnverifiedSnapshot(
				ctx, serverID, cfg, bindingRev, "binding_rev_mismatch",
				fmt.Sprintf("requested binding_rev %q does not match catalog binding_rev %q", reqRev, bindingRev),
				nowMS,
			), nil
		}
	} else {
		// Unextended / legacy authority without /v8/management/routing/targets:
		// accept only an explicit non-default caller binding_rev; never invent "default".
		if reqRev == "" {
			return s.buildBindingUnverifiedSnapshot(
				ctx, serverID, cfg, "", "binding_unverified",
				"routing targets catalog unavailable and no verified binding_rev provided",
				nowMS,
			), nil
		}
		bindingRev = reqRev
	}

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

	snap, execErr := s.executeRefreshOnce(ctx, beforeSnap, serverID, bindingRev, catalogSupported, cfg, throttleKey)
	call.snap = snap
	call.err = execErr
	return snap, execErr
}

func (s *Service) executeRefreshOnce(
	ctx context.Context,
	beforeAuth cpaext.AuthoritySnapshot,
	serverID string,
	bindingRev string,
	verifyCatalogAfter bool,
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
		ServerID:           beforeAuth.ServerID,
		IdentityPersisted:  beforeAuth.IdentityPersisted,
		BootID:             beforeAuth.BootID,
		ConnectionEpoch:    beforeAuth.ConnectionEpoch,
		HasConnectionEpoch: true,
		BindingRev:         bindingRev,
		PolicyRev:          beforePolicyRev,
		HasPolicyRev:       true,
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

	// F10: If CPA quota-read reported binding_rev_mismatch (409 or mid-read drift),
	// invalidate catalog cache, record binding_unverified display-only state, and emit 0 leases.
	if errors.Is(fetchErr, cpaext.ErrBindingRevMismatch) ||
		strings.EqualFold(fetchRes.ErrorCode, "binding_rev_mismatch") {
		s.InvalidateTargetCatalogCache()
		_, _ = s.repo.ResetQuotaWindowStatesForTarget(ctx, serverID, cfg.TargetKind, cfg.TargetID, bindingRev, cfg.Source, nowMS)
		errMsg := firstNonEmptyStr(fetchRes.ErrorMessage, "target binding_rev drifted during quota read")
		return s.buildBindingUnverifiedSnapshot(ctx, serverID, cfg, fetchRes.BindingRev, "binding_rev_mismatch", errMsg, nowMS), nil
	}

	// 处理 429 Retry-After 退避（缺失时默认 60s 指数退避 + 有界抖动）。
	if fetchRes.InnerHTTPStatus == http.StatusTooManyRequests || fetchRes.RetryAfterSeconds > 0 {
		s.record429Backoff(throttleKey, fetchRes.RetryAfterSeconds, nowMS)
	} else if fetchErr == nil && fetchRes.Complete {
		s.clearBackoff(throttleKey)
	}

	// 采集完成后强制二次复核权威快照、全套世代（区分 0 与未提供）、必需能力位与实时目录 binding_rev（F3 / V18）。
	// 若快照超时/报错、降级只读/observe、必需能力消失或目录 binding_rev 不可确认/漂移，
	// 立即退出窗口推进与租约变更分支（0 窗口推进、0 Outbox 入队、0 PUT、0 自动恢复）。
	var (
		postReadVerified      bool
		postReadAuth          cpaext.AuthoritySnapshot
		postReadUnverifiedMsg string
	)
	if s.authority == nil || beforeAuth.ServerID == "" {
		postReadUnverifiedMsg = cpaext.ReasonAuthorityUnconfigured
	} else {
		afterAuth, afterErr := s.snapshotAuthorityOrDefault(ctx)
		if afterErr != nil {
			postReadUnverifiedMsg = fmt.Sprintf("post_read_snapshot_failed: %v", afterErr)
		} else {
			var afterPolicyRev uint64
			ep, epErr := s.repo.GetControlEpoch(ctx, instID, connID)
			if epErr != nil && !errors.Is(epErr, extquota.ErrNotFound) {
				postReadUnverifiedMsg = fmt.Sprintf("post_read_control_epoch_failed: %v", epErr)
			} else {
				if epErr == nil {
					afterPolicyRev = ep.PolicyRev
				}
				afterGen := cpaext.GenerationTuple{
					ServerID:           afterAuth.ServerID,
					IdentityPersisted:  afterAuth.IdentityPersisted,
					BootID:             afterAuth.BootID,
					ConnectionEpoch:    afterAuth.ConnectionEpoch,
					HasConnectionEpoch: true,
					BindingRev:         bindingRev,
					PolicyRev:          afterPolicyRev,
					HasPolicyRev:       true,
				}
				if valErr := cpaext.ValidateGeneration(beforeGen, afterGen, false); valErr != nil {
					return ProviderQuotaSnapshot{}, valErr
				}

				// F10 / V18: 采集完成后强制复核实时目录 binding_rev；目录能力消失、查询报错、
				// 目标缺失或 binding_rev 漂移均直接终止处置（0 窗口推进、0 入队、0 PUT、0 自动恢复）。
				if verifyCatalogAfter && fetchErr == nil && fetchRes.Complete {
					afterRev, afterFound, afterSupported, afterCatErr := s.resolveTargetBindingRev(ctx, afterAuth, cfg.TargetKind, cfg.TargetID, true)
					if !afterSupported || afterCatErr != nil || !afterFound || isLegacyOrEmptyBindingRev(afterRev) || afterRev != bindingRev {
						errCode := "binding_rev_mismatch"
						errMsg := fmt.Sprintf("target binding_rev drifted during collection (%q -> %q)", bindingRev, afterRev)
						if !afterSupported || afterCatErr != nil || !afterFound || isLegacyOrEmptyBindingRev(afterRev) {
							errCode = "binding_unverified"
							if afterCatErr != nil {
								errMsg = fmt.Sprintf("post-read routing catalog lookup failed: %v", afterCatErr)
							} else if !afterSupported {
								errMsg = "routing targets catalog unavailable after collection"
							} else {
								errMsg = "target removed or binding_rev unavailable after collection"
							}
						} else {
							_, _ = s.repo.ResetQuotaWindowStatesForTarget(ctx, serverID, cfg.TargetKind, cfg.TargetID, bindingRev, cfg.Source, nowMS)
						}
						return s.buildBindingUnverifiedSnapshot(ctx, serverID, cfg, afterRev, errCode, errMsg, nowMS), nil
					}
				}

				switch {
				case !afterAuth.Writable || !afterAuth.IdentityPersisted || afterAuth.ServerID == "":
					postReadUnverifiedMsg = firstNonEmptyStr(afterAuth.ReadOnlyReason, cpaext.ReasonIdentityNotPersisted)
				case !afterAuth.Capabilities.HasCapability(cpaext.CapRuntimeLeaseV1):
					postReadUnverifiedMsg = cpaext.ReasonCapabilityMissing + ":" + cpaext.CapRuntimeLeaseV1
				case beforeAuth.Capabilities.HasCapability(cpaext.CapQuotaReadV1) && !afterAuth.Capabilities.HasCapability(cpaext.CapQuotaReadV1):
					postReadUnverifiedMsg = cpaext.ReasonCapabilityMissing + ":" + cpaext.CapQuotaReadV1
				default:
					postReadVerified = true
					postReadAuth = afterAuth
				}
			}
		}
	}

	// Load summary display snapshot (for stale preservation only; never used for per-window consecutive streaks).
	prevRec, prevErr := s.repo.GetQuotaSnapshot(ctx, serverID, cfg.TargetKind, cfg.TargetID, bindingRev, cfg.Source, extquota.DefaultPoolKey, extquota.DefaultModelScope, extquota.DefaultWindowKey)
	hasPrev := prevErr == nil

	// Sampling failure or incomplete pagination: reset all consecutive counters
	// (in Wave 3 ext_cpa_evidence_heads, preserving consumed watermarks, and in legacy table if present),
	// keep last_success_json with stale=true, and never issue leases.
	if fetchErr != nil || !fetchRes.Complete {
		s.resetEvidenceHeadsOnInterruption(ctx, instID, connID, beforeAuth.ConnectionEpoch, serverID, beforeAuth.BootID, bindingRev, cfg, effectivePolicyRevFrom(cfg, beforePolicyRev), nowMS)
		_, _ = s.repo.ResetQuotaWindowStatesForTarget(ctx, serverID, cfg.TargetKind, cfg.TargetID, bindingRev, cfg.Source, nowMS)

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

	// 二次复核未确认可写（例如快照超时/报错、降级只读、observe 模式或必需能力消失）：
	// 强制退出窗口推进与租约变更分支（0 窗口推进、0 Outbox 入队、0 PUT、0 自动恢复），
	// 仅返回带明确只读/未核实原因标注的读快照。
	if !postReadVerified {
		canSum := fetchRes.CanSumKeys
		note := "read_only: " + firstNonEmptyStr(postReadUnverifiedMsg, "post_read_unverified")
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
			Note:           note,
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
			ConsecutiveExhausted: prevRec.ConsecutiveExhausted,
			ObservationSeq:       prevRec.ObservationSeq,
			Stale:                false,
			UpdatedAtMS:          nowMS,
		}, false)
		return snapDTO, nil
	}

	// Complete sample: evaluate truth table and track independent evidence heads
	// in ext_cpa_evidence_heads (never using display summary snapshots for streaks or renewal).
	nextObsSeq := prevRec.ObservationSeq + 1
	verdicts := EvaluateTruthTable(cfg.Source, cfg.TargetKind, cfg.TargetID, fetchRes.Metrics, fetchRes.HardBlock, cfg.Threshold, nowMS)

	activeSlots, _ := s.repo.ListLeaseSlots(ctx, serverID, true)
	activeByConstraint := make(map[string]extquota.LeaseSlotRecord, len(activeSlots))
	for _, sl := range activeSlots {
		if sl.Source == cfg.Source && sl.BindingRev == bindingRev && sl.DesiredState == extquota.LeaseStateActive {
			slotKey := sl.TargetKind + "|" + sl.TargetID + "|" + sl.ConstraintID + "|" + normalizeModelScope(sl.ModelScope)
			activeByConstraint[slotKey] = sl
		}
	}

	effectivePolicyRev := cfg.PolicyRev
	if effectivePolicyRev == 0 {
		effectivePolicyRev = beforePolicyRev
	}
	// Distinguish upstream observed_at_ms from local collected_at_ms; never fake timestamps.
	sampleObservedAtMS := fetchRes.ObservedAtMS
	sampleID := firstNonEmptyStr(fetchRes.JobID, fetchRes.SampleID)
	futureSkew := sampleObservedAtMS > nowMS+30_000
	unidentifiable := sampleObservedAtMS <= 0 && sampleID == ""

	w3Ready, _ := s.repo.Wave3SchemaReady(ctx)
	var prevWinByKey map[string]extquota.QuotaWindowStateRecord
	if !w3Ready {
		prevWinList, _ := s.repo.ListQuotaWindowStates(ctx, serverID, cfg.TargetKind, cfg.TargetID, bindingRev, cfg.Source)
		prevWinByKey = make(map[string]extquota.QuotaWindowStateRecord, len(prevWinList))
		for _, ws := range prevWinList {
			prevWinByKey[ws.ConstraintID+"|"+normalizeModelScope(ws.ModelScope)] = ws
		}
	}

	maxNextConsecutive := 0
	canMutateLease := cfg.AutoAction != AutoActionNone && postReadVerified && postReadAuth.Writable && postReadAuth.IdentityPersisted && postReadAuth.ServerID != "" && !futureSkew && !unidentifiable
	seenWinKeys := make(map[string]bool, len(verdicts))
	scopeKey := firstNonEmptyStr(cfg.ScopeKey, extquota.DefaultScopeKey)

	for _, verdict := range verdicts {
		normScope := normalizeModelScope(verdict.ModelScope)
		winKey := verdict.ConstraintID + "|" + normScope
		seenWinKeys[winKey] = true

		// Shared pool safety: when the affected target differs from the input target,
		// also double-check live catalog binding_rev for the affected pool target.
		effectBindingRev := bindingRev
		poolCheckOK := true
		if canMutateLease && verifyCatalogAfter && (verdict.EffectTargetKind != cfg.TargetKind || verdict.EffectTargetID != cfg.TargetID) {
			poolRev, poolFound, poolSupported, poolErr := s.resolveTargetBindingRev(ctx, postReadAuth, verdict.EffectTargetKind, verdict.EffectTargetID, true)
			if !poolSupported || poolErr != nil || !poolFound || isLegacyOrEmptyBindingRev(poolRev) {
				poolCheckOK = false
			} else {
				effectBindingRev = poolRev
			}
		}

		slotID := ComputeSlotID(serverID, verdict.EffectTargetKind, verdict.EffectTargetID, effectBindingRev, normScope, cfg.Source, verdict.Reason, verdict.ConstraintID)
		slotLookupKey := verdict.EffectTargetKind + "|" + verdict.EffectTargetID + "|" + verdict.ConstraintID + "|" + normScope
		activeSlot, hasActive := activeByConstraint[slotLookupKey]
		if hasActive {
			slotID = activeSlot.SlotID
		}

		if w3Ready {
			headKey := extquota.EvidenceHeadKey{
				InstallationID:  instID,
				ConnectionID:    connID,
				ConnectionEpoch: postReadAuth.ConnectionEpoch,
				ServerID:        serverID,
				BootID:          postReadAuth.BootID,
				Source:          strings.ToLower(strings.TrimSpace(cfg.Source)),
				TargetKind:      cfg.TargetKind,
				TargetID:        cfg.TargetID,
				BindingRev:      bindingRev,
				ScopeKey:        scopeKey,
				ConstraintID:    verdict.ConstraintID,
				ModelScope:      normScope,
				SlotID:          slotID,
			}
			head, hErr := s.repo.GetEvidenceHead(ctx, headKey)
			hasHead := hErr == nil

			var isNewDistinctSample bool
			switch {
			case futureSkew || unidentifiable:
				isNewDistinctSample = false
			case sampleObservedAtMS > 0:
				isNewDistinctSample = !hasHead || head.ObservedMS <= 0 || sampleObservedAtMS > head.ObservedMS
			default:
				// Timestamp-less direct source: compare round-trip sample_id against last/consumed IDs.
				isNewDistinctSample = sampleID != "" && (!hasHead || (sampleID != head.LastSampleID && sampleID != head.ConsumedSampleID))
			}

			// Do not regress head watermark on out-of-order older observations.
			if sampleObservedAtMS > 0 && hasHead && sampleObservedAtMS < head.ObservedMS {
				continue
			}

			prevConsecutive := 0
			if hasHead {
				prevConsecutive = head.Streak
				if effectivePolicyRev > 0 && head.ConfigRev > 0 && head.ConfigRev != effectivePolicyRev {
					prevConsecutive = 0
				} else if isNewDistinctSample && isResetAtJumped(head.ResetAtMS, verdict.ResetAtMS, sampleObservedAtMS) {
					prevConsecutive = 0
				}
			}

			decision := EvaluateSampleTransition(verdict, prevConsecutive, hasActive, isNewDistinctSample, cfg.Threshold)
			if decision.NextConsecutiveExhausted > maxNextConsecutive {
				maxNextConsecutive = decision.NextConsecutiveExhausted
			}

			nextObservedMS := head.ObservedMS
			nextLastSampleID := head.LastSampleID
			if isNewDistinctSample {
				if sampleObservedAtMS > nextObservedMS {
					nextObservedMS = sampleObservedAtMS
				}
				if sampleID != "" {
					nextLastSampleID = sampleID
				}
			}
			nextResetAtMS := head.ResetAtMS
			if verdict.ResetAtMS != nil && *verdict.ResetAtMS > 0 {
				nextResetAtMS = *verdict.ResetAtMS
			} else if isNewDistinctSample {
				nextResetAtMS = 0
			}

			nextHead := extquota.EvidenceHeadRecord{
				EvidenceHeadKey:  headKey,
				ConfigRev:        effectivePolicyRev,
				ObservedMS:       nextObservedMS,
				ConsumedMS:       head.ConsumedMS,
				LastSampleID:     nextLastSampleID,
				ConsumedSampleID: head.ConsumedSampleID,
				Streak:           decision.NextConsecutiveExhausted,
				ResetAtMS:        nextResetAtMS,
			}
			evLog := &extquota.PolicyEvidenceRecord{
				EvidenceID:   fmt.Sprintf("ev_%s_%s_%s_%d_%d", cfg.TargetID, verdict.ConstraintID, normScope, nextObsSeq, nowMS),
				ServerID:     serverID,
				TargetKind:   verdict.EffectTargetKind,
				TargetID:     verdict.EffectTargetID,
				BindingRev:   effectBindingRev,
				Source:       cfg.Source,
				ModelScope:   normScope,
				ConstraintID: verdict.ConstraintID,
				Verdict:      verdict.Verdict,
				SampleCount:  decision.NextConsecutiveExhausted,
				DetailJSON:   fmt.Sprintf(`{"reason":%q,"decision":%q,"sample_id":%q,"observed_at_ms":%d}`, verdict.Reason, decision.Decision, sampleID, sampleObservedAtMS),
				ObservedAtMS: nowMS,
			}

			var (
				commitReq extquota.CommitEvidenceAndEnqueueRequest
				enqueued  bool
			)
			commitReq = extquota.CommitEvidenceAndEnqueueRequest{
				ExpectedControlRev: nil,
				Head:               nextHead,
				EvidenceLog:        evLog,
				NowMS:              nowMS,
			}
			if beforePolicyRev > 0 {
				v := beforePolicyRev
				commitReq.ExpectedControlRev = &v
			}

			if canMutateLease && poolCheckOK && isNewDistinctSample && !s.outbox.isScopeFenced(cfg.Source, decision.EffectTargetKind, decision.EffectTargetID) {
				switch decision.Decision {
				case DecisionLease:
					if epoch, epErr := s.outbox.ensureWriterClaimForAction(ctx, postReadAuth, cpaext.ActionQuotaAuto); epErr == nil {
						effDeadlineMS := ComputeEffectiveDeadlineFromEvidenceMS(cfg.PollIntervalSec, sampleObservedAtMS, 0, epoch.WriterExpiresAtMS, decision.ResetAtMS, nowMS)
						if effDeadlineMS > nowMS {
							ttlSec := int((effDeadlineMS - nowMS) / 1000)
							if ttlSec > MaxLeaseTTLSeconds {
								ttlSec = MaxLeaseTTLSeconds
							}
							if ttlSec >= 1 {
								opID := s.outbox.nextOperationID("put")
								leaseExpMS := nowMS + int64(ttlSec)*1000
								if leaseExpMS > effDeadlineMS {
									leaseExpMS = effDeadlineMS
								}
								putSlotID := ComputeSlotID(serverID, decision.EffectTargetKind, decision.EffectTargetID, effectBindingRev, normScope, cfg.Source, decision.Reason, decision.ConstraintID)
								nextHead.SlotID = putSlotID
								commitReq.Head = nextHead
								commitReq.AdvanceConsumed = true
								commitReq.EnqueueOp = extquota.OutboxOpPut
								commitReq.Slot = &extquota.LeaseSlotRecord{
									ServerID:         serverID,
									SlotID:           putSlotID,
									BootID:           epoch.BootID,
									TargetKind:       decision.EffectTargetKind,
									TargetID:         decision.EffectTargetID,
									BindingRev:       effectBindingRev,
									ModelScope:       normScope,
									Source:           strings.ToLower(strings.TrimSpace(cfg.Source)),
									Reason:           decision.Reason,
									ConstraintID:     decision.ConstraintID,
									Action:           cfg.AutoAction,
									DesiredState:     extquota.LeaseStateActive,
									WriterEpoch:      epoch.WriterEpoch,
									PolicyRev:        effectivePolicyRev,
									PolicyDeadlineMS: effDeadlineMS,
									LeaseExpiresAtMS: leaseExpMS,
									UpdatedAtMS:      nowMS,
								}
								commitReq.PayloadFn = func(rev uint64) (string, error) {
									wire := cpaext.RuntimeOverridePutRequestDTO{
										OperationID:          opID,
										TargetKind:           decision.EffectTargetKind,
										TargetID:             decision.EffectTargetID,
										BindingRev:           effectBindingRev,
										ModelScope:           normScope,
										Source:               strings.ToLower(strings.TrimSpace(cfg.Source)),
										Reason:               decision.Reason,
										ConstraintID:         decision.ConstraintID,
										Action:               cfg.AutoAction,
										WriterEpoch:          epoch.WriterEpoch,
										Revision:             rev,
										TTLSeconds:           ttlSec,
										PolicyDeadlineUnixMS: effDeadlineMS,
										RequireAlternative:   requiresAlternativeForAction(cfg.AutoAction),
									}
									b, mErr := json.Marshal(wire)
									return string(b), mErr
								}
								commitReq.Guard = &extquota.DeliveryGuardRecord{
									InstallationID:  instID,
									ConnectionID:    connID,
									ConnectionEpoch: postReadAuth.ConnectionEpoch,
									ControlRev:      beforePolicyRev,
									PolicyKind:      extquota.GuardPolicyKindQuota,
									PolicyRev:       effectivePolicyRev,
									ScopeKey:        scopeKey,
									InputKind:       cfg.TargetKind,
									InputID:         cfg.TargetID,
									InputBindingRev: bindingRev,
								}
								enqueued = true
							}
						}
					}

				case DecisionRevoke:
					if hasActive {
						if epoch, epErr := s.outbox.ensureWriterClaimForAction(ctx, postReadAuth, cpaext.ActionAutoRecover); epErr == nil {
							opID := s.outbox.nextOperationID("del")
							expRev := activeSlot.MaxRevision
							commitReq.AdvanceConsumed = true
							commitReq.EnqueueOp = extquota.OutboxOpDelete
							commitReq.Slot = &extquota.LeaseSlotRecord{
								ServerID:         serverID,
								SlotID:           activeSlot.SlotID,
								BootID:           epoch.BootID,
								TargetKind:       activeSlot.TargetKind,
								TargetID:         activeSlot.TargetID,
								BindingRev:       activeSlot.BindingRev,
								ModelScope:       activeSlot.ModelScope,
								Source:           activeSlot.Source,
								Reason:           activeSlot.Reason,
								ConstraintID:     activeSlot.ConstraintID,
								Action:           activeSlot.Action,
								DesiredState:     extquota.LeaseStateRevoked,
								WriterEpoch:      epoch.WriterEpoch,
								PolicyRev:        effectivePolicyRev,
								LeaseExpiresAtMS: 0,
								UpdatedAtMS:      nowMS,
							}
							commitReq.PayloadFn = func(rev uint64) (string, error) {
								meta := map[string]any{
									"operation_id":           opID,
									"writer_epoch":           epoch.WriterEpoch,
									"revision":               rev,
									"boot_id":                epoch.BootID,
									"expected_slot_revision": expRev,
								}
								b, mErr := json.Marshal(meta)
								return string(b), mErr
							}
							commitReq.Guard = &extquota.DeliveryGuardRecord{
								InstallationID:  instID,
								ConnectionID:    connID,
								ConnectionEpoch: postReadAuth.ConnectionEpoch,
								ControlRev:      beforePolicyRev,
								PolicyKind:      extquota.GuardPolicyKindQuota,
								PolicyRev:       effectivePolicyRev,
								ScopeKey:        scopeKey,
								ExpectedSlotRev: &expRev,
								InputKind:       cfg.TargetKind,
								InputID:         cfg.TargetID,
								InputBindingRev: bindingRev,
							}
							enqueued = true
						}
					}
				}
			}

			// Single atomic tx commits evidence head advance + revision + outbox + delivery guard (V15).
			commitRes, cErr := s.repo.CommitEvidenceAndEnqueue(ctx, commitReq)
			if cErr == nil && enqueued && commitRes.Outbox != nil {
				s.outbox.rememberOutboxEpoch(*commitRes.Outbox, instID, connID, postReadAuth.ConnectionEpoch)
				_, _ = s.outbox.WaitForCommand(ctx, commandKeyFromRecord(*commitRes.Outbox))
			}
			continue
		}

		// Pre-Wave3 legacy compatibility path.
		winState, hasWinState := prevWinByKey[winKey]
		isNewDistinctSample := !hasWinState || winState.LastObservedAtMS <= 0 || sampleObservedAtMS > winState.LastObservedAtMS
		prevConsecutive := 0
		if hasWinState {
			prevConsecutive = winState.ConsecutiveExhausted
			if effectivePolicyRev > 0 && winState.PolicyRev > 0 && winState.PolicyRev != effectivePolicyRev {
				prevConsecutive = 0
			} else if isNewDistinctSample && isResetAtJumped(winState.LastResetAtMS, verdict.ResetAtMS, sampleObservedAtMS) {
				prevConsecutive = 0
			}
		}
		decision := EvaluateSampleTransition(verdict, prevConsecutive, hasActive, isNewDistinctSample, cfg.Threshold)
		if decision.NextConsecutiveExhausted > maxNextConsecutive {
			maxNextConsecutive = decision.NextConsecutiveExhausted
		}
		if !canMutateLease || !poolCheckOK {
			continue
		}
		switch decision.Decision {
		case DecisionLease:
			_, boxOut, enqErr := s.outbox.EnqueuePut(ctx, postReadAuth, LeasePutInput{
				InstallationID:     instID,
				ConnectionID:       connID,
				ServerID:           serverID,
				BootID:             postReadAuth.BootID,
				ConnectionEpoch:    postReadAuth.ConnectionEpoch,
				PolicyRev:          effectivePolicyRev,
				TargetKind:         decision.EffectTargetKind,
				TargetID:           decision.EffectTargetID,
				BindingRev:         effectBindingRev,
				ModelScope:         normScope,
				Source:             cfg.Source,
				Reason:             decision.Reason,
				ConstraintID:       decision.ConstraintID,
				Action:             cfg.AutoAction,
				PollIntervalSec:    cfg.PollIntervalSec,
				ObservedAtMS:       sampleObservedAtMS,
				SampleID:           sampleID,
				ResetAtMS:          decision.ResetAtMS,
				RequireAlternative: requiresAlternativeForAction(cfg.AutoAction),
			})
			if enqErr == nil {
				_, _ = s.outbox.WaitForCommand(ctx, commandKeyFromRecord(boxOut))
			}
		case DecisionRevoke:
			if hasActive {
				expRev := activeSlot.MaxRevision
				_, boxOut, enqErr := s.outbox.EnqueueDelete(ctx, postReadAuth, LeaseDeleteInput{
					InstallationID:          instID,
					ConnectionID:            connID,
					ServerID:                serverID,
					BootID:                  postReadAuth.BootID,
					SlotID:                  activeSlot.SlotID,
					TargetKind:              activeSlot.TargetKind,
					TargetID:                activeSlot.TargetID,
					BindingRev:              activeSlot.BindingRev,
					ModelScope:              activeSlot.ModelScope,
					Source:                  activeSlot.Source,
					Reason:                  activeSlot.Reason,
					ConstraintID:            activeSlot.ConstraintID,
					Action:                  activeSlot.Action,
					PolicyRev:               effectivePolicyRev,
					ExpectedSlotRevision:    expRev,
					HasExpectedSlotRevision: expRev > 0,
				})
				if enqErr == nil {
					_, _ = s.outbox.WaitForCommand(ctx, commandKeyFromRecord(boxOut))
				}
			}
		}
	}

	// Interrupt consecutive streak for any previously tracked head/window omitted from this complete sample.
	if w3Ready {
		s.resetOmittedEvidenceHeads(ctx, instID, connID, postReadAuth.ConnectionEpoch, serverID, postReadAuth.BootID, bindingRev, cfg, effectivePolicyRev, seenWinKeys, nowMS)
	} else {
		for winKey, oldState := range prevWinByKey {
			if !seenWinKeys[winKey] && oldState.ConsecutiveExhausted > 0 {
				_ = s.repo.ResetQuotaWindowState(ctx, serverID, cfg.TargetKind, cfg.TargetID, bindingRev, cfg.Source, oldState.ConstraintID, oldState.ModelScope, nowMS)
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

// ScanDueLeaseRenewals replaces the deleted summary-based checkFreshEvidenceForRenew
// path (F2/T4). For each active quota lease slot past TTL/2, it schedules a
// throttled, 429/backoff-respecting RefreshTarget coalesced with normal polling.
// Probe-driven codex_degradation slots are excluded so quota scans never renew them.
func (s *Service) ScanDueLeaseRenewals(ctx context.Context, snap cpaext.AuthoritySnapshot) (int, error) {
	if s == nil || s.repo == nil {
		return 0, nil
	}
	if !cpaext.IsGuardedWriteMode(s.authority) {
		return 0, nil
	}
	nowMS := s.nowFunc().UTC().UnixMilli()
	slots, err := s.repo.ListLeaseSlots(ctx, snap.ServerID, true)
	if err != nil {
		return 0, err
	}
	scheduled := 0
	for _, slot := range slots {
		if ctx.Err() != nil {
			return scheduled, ctx.Err()
		}
		if slot.DesiredState != extquota.LeaseStateActive || slot.LeaseExpiresAtMS <= 0 {
			continue
		}
		// Never let quota renewal scan renew probe-driven codex degradation slots.
		if strings.EqualFold(strings.TrimSpace(slot.Source), "codex_degradation") {
			continue
		}
		if slot.BootID != "" && snap.BootID != "" && slot.BootID != snap.BootID {
			_, _ = s.repo.ExpireLeaseSlotIfCurrent(ctx, slot.ServerID, slot.SlotID, slot.BootID, slot.WriterEpoch, slot.MaxRevision, nowMS)
			continue
		}
		if nowMS >= slot.LeaseExpiresAtMS {
			_, _ = s.repo.ExpireLeaseSlotIfCurrent(ctx, slot.ServerID, slot.SlotID, slot.BootID, slot.WriterEpoch, slot.MaxRevision, nowMS)
			continue
		}
		halfPointMS := slot.UpdatedAtMS + (slot.LeaseExpiresAtMS-slot.UpdatedAtMS)/2
		if nowMS < halfPointMS {
			continue
		}
		if s.outbox != nil && s.outbox.isScopeFenced(slot.Source, slot.TargetKind, slot.TargetID) {
			continue
		}
		// Coalesce with normal polling / backoff / throttle budgets.
		throttleKey := slot.ServerID + "|" + slot.TargetKind + "|" + slot.TargetID + "|" + slot.Source
		if s.activeBackoffSeconds(throttleKey, nowMS) > 0 {
			continue
		}
		sfKey := slot.ServerID + "|" + slot.TargetKind + "|" + slot.TargetID + "|" + slot.BindingRev + "|" + slot.Source + "|" + extquota.DefaultScopeKey
		s.mu.Lock()
		_, alreadyRunning := s.inFlight[sfKey]
		s.mu.Unlock()
		if alreadyRunning {
			continue
		}
		beforeRev := slot.MaxRevision
		if _, rErr := s.RefreshTarget(ctx, RefreshRequest{
			TargetKind:     slot.TargetKind,
			TargetID:       slot.TargetID,
			BindingRev:     slot.BindingRev,
			Source:         slot.Source,
			BypassThrottle: false, // Respect manual/scanner throttle and 429 backoff.
		}); rErr != nil {
			continue
		}
		if updated, uErr := s.repo.GetLeaseSlot(ctx, slot.ServerID, slot.SlotID); uErr == nil && updated.MaxRevision > beforeRev && updated.DesiredState == extquota.LeaseStateActive {
			scheduled++
		}
	}
	return scheduled, nil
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

// SaveSecret encrypts and stores an independent quota credential using AES-256-GCM,
// returning only masked metadata (has_secret + secret_updated_at_ms).
func (s *Service) SaveSecret(ctx context.Context, targetID, source, secretRefID, plaintext, actorSession string) (SecretMetadata, error) {
	return s.SaveSecretWithOptions(ctx, targetID, source, secretRefID, plaintext, false, actorSession)
}

// SaveSecretWithOptions encrypts and stores an independent quota credential.
// When staged is true and secretRefID is empty, a fresh unique staged reference ID
// (sec_staged_<hex>) is generated so an in-progress config save never overwrites
// the live config's existing secret in place before Step 2 succeeds.
func (s *Service) SaveSecretWithOptions(ctx context.Context, targetID, source, secretRefID, plaintext string, staged bool, actorSession string) (SecretMetadata, error) {
	if s == nil || s.vault == nil {
		return SecretMetadata{}, ErrSecretMasterKeyRequired
	}
	authSnap, _ := s.snapshotAuthorityOrDefault(ctx)
	serverID := firstNonEmptyStr(authSnap.ServerID, "local")
	resolvedRefID := strings.TrimSpace(secretRefID)
	if staged && resolvedRefID == "" {
		var genErr error
		resolvedRefID, genErr = StagedSecretRefID()
		if genErr != nil {
			return SecretMetadata{}, genErr
		}
	}
	meta, err := s.vault.SaveSecret(ctx, serverID, targetID, source, resolvedRefID, plaintext)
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
		DetailJSON:   fmt.Sprintf(`{"secret_ref_id":%q,"source":%q,"staged":%t}`, meta.SecretRefID, meta.Source, staged),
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

// InvalidateTargetCatalogCache clears the cached CPA routing target binding_rev snapshot.
func (s *Service) InvalidateTargetCatalogCache() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.targetCatalog = nil
	s.mu.Unlock()
}

func targetCatalogKey(targetKind, targetID string) string {
	return strings.ToLower(strings.TrimSpace(targetKind)) + "|" + strings.TrimSpace(targetID)
}

// resolveTargetBindingRev resolves the live binding_rev for (targetKind, targetID)
// from CPA GET /v8/management/routing/targets with a short server/boot/epoch-scoped
// cache. Returns (bindingRev, found, catalogSupported, err).
// When CPA returns 404 (unextended endpoint) or authority is unconfigured,
// catalogSupported is false.
func (s *Service) resolveTargetBindingRev(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	targetKind, targetID string,
	forceRefresh bool,
) (string, bool, bool, error) {
	if s == nil || s.authority == nil {
		return "", false, false, nil
	}
	nowMS := s.nowFunc().UTC().UnixMilli()
	ttlMS := s.targetCatalogTTL
	if ttlMS <= 0 {
		ttlMS = defaultTargetCatalogTTLMS
	}
	key := targetCatalogKey(targetKind, targetID)

	if !forceRefresh {
		s.mu.Lock()
		cached := s.targetCatalog
		if cached != nil &&
			cached.serverID == snap.ServerID &&
			cached.bootID == snap.BootID &&
			cached.connectionEpoch == snap.ConnectionEpoch &&
			nowMS-cached.fetchedAtMS < ttlMS {
			rev, ok := cached.revs[key]
			s.mu.Unlock()
			if ok && !isLegacyOrEmptyBindingRev(rev) {
				return rev, true, true, nil
			}
			// Target not found in cache; fall through to live refresh once so newly
			// added targets are discovered immediately without waiting for TTL expiry.
		} else {
			s.mu.Unlock()
		}
	}

	resp, err := s.authority.Do(ctx, cpaext.ManagementRequest{
		Method: http.MethodGet,
		Path:   cpaRoutingTargetsPath,
	})
	if err != nil {
		return "", false, true, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", false, false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, true, fmt.Errorf("routing targets returned HTTP %d", resp.StatusCode)
	}
	var dto cpaext.RoutingTargetsDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		return "", false, true, fmt.Errorf("decode routing targets: %w", err)
	}
	if snap.ServerID != "" && dto.ServerID != "" && dto.ServerID != snap.ServerID {
		return "", false, true, fmt.Errorf("%w: targets server_id=%q expected=%q", cpaext.ErrServerIDMismatch, dto.ServerID, snap.ServerID)
	}

	revs := make(map[string]string, len(dto.Targets))
	for _, t := range dto.Targets {
		tk := targetCatalogKey(t.TargetKind, t.TargetID)
		rev := strings.TrimSpace(t.BindingRev)
		if !isLegacyOrEmptyBindingRev(rev) {
			revs[tk] = rev
		}
	}

	s.mu.Lock()
	s.targetCatalog = &targetCatalogCache{
		serverID:        firstNonEmptyStr(dto.ServerID, snap.ServerID),
		bootID:          firstNonEmptyStr(dto.BootID, snap.BootID),
		connectionEpoch: snap.ConnectionEpoch,
		fetchedAtMS:     nowMS,
		revs:            revs,
	}
	s.mu.Unlock()

	rev, ok := revs[key]
	if !ok || isLegacyOrEmptyBindingRev(rev) {
		return "", false, true, nil
	}
	return rev, true, true, nil
}

// buildBindingUnverifiedSnapshot records a display-only binding_unverified status
// (preserving any existing last-success display metrics as stale without overwriting
// last_success_json and without ever triggering automatic lease actions).
func (s *Service) buildBindingUnverifiedSnapshot(
	ctx context.Context,
	serverID string,
	cfg ProviderQuotaConfig,
	bindingRev string,
	errCode string,
	errMsg string,
	nowMS int64,
) ProviderQuotaSnapshot {
	var dto ProviderQuotaSnapshot
	var prevRec *extquota.QuotaSnapshotRecord
	if snaps, err := s.repo.ListQuotaSnapshots(ctx, serverID, []extquota.TargetFilter{{
		TargetKind: cfg.TargetKind,
		TargetID:   cfg.TargetID,
	}}); err == nil {
		for i := range snaps {
			if snaps[i].Source == cfg.Source {
				prevRec = &snaps[i]
				break
			}
		}
	}
	if prevRec != nil {
		dto = snapshotRecordToDTO(*prevRec)
		// Persist binding_unverified status on the existing row while preserving last_success_json.
		_ = s.repo.UpsertQuotaSnapshot(ctx, extquota.QuotaSnapshotRecord{
			ServerID:             prevRec.ServerID,
			TargetKind:           prevRec.TargetKind,
			TargetID:             prevRec.TargetID,
			BindingRev:           prevRec.BindingRev,
			Source:               prevRec.Source,
			PoolKey:              prevRec.PoolKey,
			ModelScope:           prevRec.ModelScope,
			WindowKey:            prevRec.WindowKey,
			LastAttemptStatus:    SnapshotStatusBindingUnverified,
			LastAttemptError:     errMsg,
			LastAttemptAtMS:      nowMS,
			ConsecutiveExhausted: 0,
			ObservationSeq:       prevRec.ObservationSeq,
			Stale:                prevRec.LastSuccessAtMS > 0,
			UpdatedAtMS:          nowMS,
		}, true)
	}
	dto.TargetKind = cfg.TargetKind
	dto.TargetID = cfg.TargetID
	if strings.TrimSpace(bindingRev) != "" && !isLegacyOrEmptyBindingRev(bindingRev) {
		dto.BindingRev = strings.TrimSpace(bindingRev)
	}
	dto.Source = cfg.Source
	dto.Status = SnapshotStatusBindingUnverified
	dto.Stale = prevRec != nil && prevRec.LastSuccessAtMS > 0
	dto.CheckedAtMS = nowMS
	dto.ErrorCode = firstNonEmptyStr(errCode, "binding_unverified")
	dto.ErrorMessage = errMsg
	dto.LeaseBadge = nil
	if dto.Metrics == nil {
		dto.Metrics = []QuotaMetricItem{}
	}
	return dto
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
	if rec.LastAttemptStatus == SnapshotStatusBindingUnverified {
		dto.Status = SnapshotStatusBindingUnverified
		dto.ErrorCode = "binding_unverified"
		dto.ErrorMessage = cpaext.SanitizeLegacyErrorText(rec.LastAttemptError)
	} else if rec.Stale && rec.LastSuccessAtMS > 0 {
		dto.Status = SnapshotStatusStale
		dto.ErrorMessage = cpaext.SanitizeLegacyErrorText(rec.LastAttemptError)
	} else if rec.LastAttemptStatus == SnapshotStatusError && rec.LastSuccessAtMS == 0 {
		dto.Status = SnapshotStatusError
		dto.ErrorMessage = cpaext.SanitizeLegacyErrorText(rec.LastAttemptError)
	} else if dto.Status == "" {
		dto.Status = firstNonEmptyStr(rec.LastAttemptStatus, SnapshotStatusOK)
	}
	if dto.CompactSummary == "" && len(dto.Metrics) > 0 {
		dto.CompactSummary = BuildCompactSummary(dto.Metrics)
	}
	return dto
}

func isResetAtJumped(prevResetAtMS int64, curResetAtMS *int64, sampleObservedAtMS int64) bool {
	if prevResetAtMS <= 0 {
		return false
	}
	if sampleObservedAtMS > 0 && sampleObservedAtMS >= prevResetAtMS {
		return true
	}
	if curResetAtMS != nil && *curResetAtMS > 0 {
		diff := *curResetAtMS - prevResetAtMS
		if diff < 0 {
			diff = -diff
		}
		if diff > 1000 {
			return true
		}
	}
	return false
}

func effectivePolicyRevFrom(cfg ProviderQuotaConfig, beforePolicyRev uint64) uint64 {
	if cfg.PolicyRev > 0 {
		return cfg.PolicyRev
	}
	return beforePolicyRev
}

// resetEvidenceHeadsOnInterruption clears streak to 0 on all existing Wave 3
// evidence heads for the target/binding/source/scope while preserving observed_ms,
// consumed_ms, last_sample_id, and consumed_sample_id watermarks.
func (s *Service) resetEvidenceHeadsOnInterruption(
	ctx context.Context,
	instID, connID string,
	connEpoch uint64,
	serverID, bootID, bindingRev string,
	cfg ProviderQuotaConfig,
	policyRev uint64,
	nowMS int64,
) {
	if s == nil || s.repo == nil {
		return
	}
	if w3Ready, err := s.repo.Wave3SchemaReady(ctx); err != nil || !w3Ready {
		return
	}
	heads, err := s.repo.ListEvidenceHeads(ctx, serverID, bootID, "")
	if err != nil {
		return
	}
	normSrc := strings.ToLower(strings.TrimSpace(cfg.Source))
	scopeKey := firstNonEmptyStr(cfg.ScopeKey, extquota.DefaultScopeKey)
	for _, h := range heads {
		if h.InstallationID != instID || h.ConnectionID != connID || h.ConnectionEpoch != connEpoch {
			continue
		}
		if h.Source != normSrc || h.TargetKind != cfg.TargetKind || h.TargetID != cfg.TargetID || h.BindingRev != bindingRev || h.ScopeKey != scopeKey {
			continue
		}
		if h.Streak == 0 {
			continue
		}
		h.Streak = 0
		if policyRev > 0 {
			h.ConfigRev = policyRev
		}
		_, _ = s.repo.CommitEvidenceAndEnqueue(ctx, extquota.CommitEvidenceAndEnqueueRequest{
			Head:  h,
			NowMS: nowMS,
		})
	}
}

// resetOmittedEvidenceHeads clears streak to 0 on any Wave 3 evidence head for
// the target/binding/source/scope that was omitted from a complete sample.
func (s *Service) resetOmittedEvidenceHeads(
	ctx context.Context,
	instID, connID string,
	connEpoch uint64,
	serverID, bootID, bindingRev string,
	cfg ProviderQuotaConfig,
	policyRev uint64,
	seenWinKeys map[string]bool,
	nowMS int64,
) {
	if s == nil || s.repo == nil {
		return
	}
	heads, err := s.repo.ListEvidenceHeads(ctx, serverID, bootID, "")
	if err != nil {
		return
	}
	normSrc := strings.ToLower(strings.TrimSpace(cfg.Source))
	scopeKey := firstNonEmptyStr(cfg.ScopeKey, extquota.DefaultScopeKey)
	for _, h := range heads {
		if h.InstallationID != instID || h.ConnectionID != connID || h.ConnectionEpoch != connEpoch {
			continue
		}
		if h.Source != normSrc || h.TargetKind != cfg.TargetKind || h.TargetID != cfg.TargetID || h.BindingRev != bindingRev || h.ScopeKey != scopeKey {
			continue
		}
		if seenWinKeys[h.ConstraintID+"|"+normalizeModelScope(h.ModelScope)] || h.Streak == 0 {
			continue
		}
		h.Streak = 0
		if policyRev > 0 {
			h.ConfigRev = policyRev
		}
		_, _ = s.repo.CommitEvidenceAndEnqueue(ctx, extquota.CommitEvidenceAndEnqueueRequest{
			Head:  h,
			NowMS: nowMS,
		})
	}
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
		PolicyRev:       rec.PolicyRev,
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
