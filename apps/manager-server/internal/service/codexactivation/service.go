package codexactivation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/codexquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/quotasnapshot"
)

const (
	cpaRoutingTargetsPath             = "/v8/management/routing/targets"
	cpaQuotaReadPath                  = "/v8/management/extensions/quota-read"
	cpaDiagnosticRunsPath             = "/v8/management/extensions/diagnostic-runs"
	defaultActivationModel            = "gpt-6.3-astra"
	defaultReasoningEffort            = "low"
	defaultDailyBudget                = 2
	defaultWeeklyCeiling              = 95.0
	defaultMaxOutputTokens            = 16
	defaultTokensPerCall              = 25
	defaultTickInterval               = 30 * time.Second
	defaultDriftDelay                 = 3 * time.Second
	defaultDiagPollDelay              = 1 * time.Second
	defaultDiagPollMax                = 30
	defaultQuotaPollDelay             = 500 * time.Millisecond
	defaultQuotaPollMax               = 15
	anchorMatchToleranceMS            = int64(120_000) // ±120s
	driftMinThresholdMS               = int64(2_000)   // 2s drift threshold on 3s recheck
	fullFiveHourResetSec              = int64(17940)   // 5h - 60s floating threshold
	fiveHourSeconds                   = int64(18000)
	weeklySeconds                     = int64(604800)
	fiveHourMillis                    = fiveHourSeconds * 1000
	taskStepStatusDiagnosticSucceeded = "diagnostic_succeeded"
)

// QuotaSnapshotWriter 抽象 quotasnapshot.Service.Write，使真实 *quotasnapshot.Service 可零适配直连。
type QuotaSnapshotWriter interface {
	Write(ctx context.Context, req quotasnapshot.WriteRequest) (quotasnapshot.WriteResponse, error)
}

// Compile-time assertions.
var (
	_ QuotaSnapshotWriter             = (*quotasnapshot.Service)(nil)
	_ codexcontract.ActivationService = (*Service)(nil)
)

// httpStatusError 为服务层错误携带精确 HTTP 状态码，供 extcodex HTTP 控制器准确映射（503/403/409/428/501）。
type httpStatusError struct {
	status int
	msg    string
}

func (e *httpStatusError) Error() string   { return e.msg }
func (e *httpStatusError) HTTPStatus() int { return e.status }

var (
	// ErrTrialHoldUninitialized 表示 Wave 2 表在 60s Trial Hold 写冻结期尚未初始化。
	ErrTrialHoldUninitialized error = &httpStatusError{
		status: http.StatusServiceUnavailable,
		msg:    "codexactivation: wave2 schema uninitialized (" + cpaext.TrialHoldUninitializedStatus + ")",
	}
	// ErrWriteFrozen 表示当前处于 60s Trial Hold 或启动写冻结，禁止写入。
	ErrWriteFrozen error = &httpStatusError{
		status: http.StatusServiceUnavailable,
		msg:    "codexactivation: writes suspended (write_frozen during trial_hold)",
	}
)

func readOnlyAuthorityError(reason string) error {
	trimmed := strings.TrimSpace(reason)
	switch trimmed {
	case cpaext.TrialHoldUninitializedStatus:
		return ErrTrialHoldUninitialized
	case cpaext.ReasonTrialHoldActive:
		return ErrWriteFrozen
	case cpaext.ReasonInstallationIncomplete:
		return &httpStatusError{
			status: http.StatusPreconditionRequired,
			msg:    "codexactivation: gateway authority is read-only (" + trimmed + ")",
		}
	case cpaext.ReasonIdentityNotPersisted, cpaext.ReasonServerIDMismatch:
		return &httpStatusError{
			status: http.StatusConflict,
			msg:    "codexactivation: gateway authority is read-only (" + trimmed + ")",
		}
	case cpaext.ReasonExtensionsUnsupported:
		return &httpStatusError{
			status: http.StatusNotImplemented,
			msg:    "codexactivation: gateway authority is read-only (" + trimmed + ")",
		}
	default:
		if trimmed == "" {
			trimmed = "read_only"
		}
		return &httpStatusError{
			status: http.StatusForbidden,
			msg:    "codexactivation: gateway authority is read-only (" + trimmed + ")",
		}
	}
}

// Config 配置 Codex Plus 5h 智能激活服务。
type Config struct {
	Authority                 cpaext.GatewayExtensionAuthority
	Store                     codexcontract.Store
	QuotaWriter               QuotaSnapshotWriter
	Now                       func() time.Time
	Sleep                     func(ctx context.Context, d time.Duration) error
	TickInterval              time.Duration
	DriftRecheckDelay         time.Duration
	DiagnosticPollInterval    time.Duration
	DiagnosticPollMaxAttempts int
	QuotaPollInterval         time.Duration
	QuotaPollMaxAttempts      int
	ServerIDFallback          string
}

// EffectiveAccountPolicy 表示经由严格优先级裁剪后的单账号有效激活策略。
type EffectiveAccountPolicy struct {
	Allowed                   bool
	SkipReason                string
	ScheduleMode              string
	ScheduleConfig            codexcontract.ScheduleConfig
	DailyBudget               int
	WeeklyUsageCeilingPercent float64
	QuietHours                codexcontract.QuietHoursConfig
}

// Service 实现 codexcontract.ActivationService。
type Service struct {
	authority         cpaext.GatewayExtensionAuthority
	store             codexcontract.Store
	quotaWriter       QuotaSnapshotWriter
	now               func() time.Time
	sleep             func(ctx context.Context, d time.Duration) error
	tickInterval      time.Duration
	driftRecheckDelay time.Duration
	diagPollInterval  time.Duration
	diagPollMax       int
	quotaPollInterval time.Duration
	quotaPollMax      int
	serverIDFallback  string

	lifecycleMu sync.Mutex
	cancel      context.CancelFunc
	wg          sync.WaitGroup
}

// New 创建 Codex Plus 5h 智能激活服务实例。
func New(cfg Config) *Service {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = defaultContextSleep
	}
	tick := cfg.TickInterval
	if tick <= 0 {
		tick = defaultTickInterval
	}
	driftDelay := cfg.DriftRecheckDelay
	if driftDelay <= 0 {
		driftDelay = defaultDriftDelay
	}
	diagInterval := cfg.DiagnosticPollInterval
	if diagInterval <= 0 {
		diagInterval = defaultDiagPollDelay
	}
	diagMax := cfg.DiagnosticPollMaxAttempts
	if diagMax <= 0 {
		diagMax = defaultDiagPollMax
	}
	quotaInterval := cfg.QuotaPollInterval
	if quotaInterval <= 0 {
		quotaInterval = defaultQuotaPollDelay
	}
	quotaMax := cfg.QuotaPollMaxAttempts
	if quotaMax <= 0 {
		quotaMax = defaultQuotaPollMax
	}
	return &Service{
		authority:         cfg.Authority,
		store:             cfg.Store,
		quotaWriter:       cfg.QuotaWriter,
		now:               nowFn,
		sleep:             sleepFn,
		tickInterval:      tick,
		driftRecheckDelay: driftDelay,
		diagPollInterval:  diagInterval,
		diagPollMax:       diagMax,
		quotaPollInterval: quotaInterval,
		quotaPollMax:      quotaMax,
		serverIDFallback:  strings.TrimSpace(cfg.ServerIDFallback),
	}
}

// DefaultActivationSettings 返回安全默认关闭的 Codex Plus 5h 智能激活全局配置。
func DefaultActivationSettings(serverID string) codexcontract.ActivationSettings {
	return codexcontract.ActivationSettings{
		ServerID:            serverID,
		EmergencyStop:       false,
		Enabled:             false,
		AllowedPlanTypes:    []string{"plus"},
		DefaultScheduleMode: codexcontract.ScheduleModeResetFollow,
		DefaultScheduleConfig: codexcontract.ScheduleConfig{
			Timezone:        "UTC",
			PostResetDelayS: DefaultPostResetDelaySec,
		},
		DefaultDailyBudget:        defaultDailyBudget,
		WeeklyUsageCeilingPercent: defaultWeeklyCeiling,
		QuietHours: codexcontract.QuietHoursConfig{
			Enabled:  false,
			Start:    "23:00",
			End:      "06:00",
			Timezone: "UTC",
		},
		Model:             defaultActivationModel,
		ReasoningEffort:   defaultReasoningEffort,
		PostResetDelaySec: DefaultPostResetDelaySec,
	}
}

// ResolveEffectivePolicy 按严格优先级裁决单账号最终策略：
// EmergencyStop > Enabled > AccountDisabled > AccountCustom > GlobalDefault。
func ResolveEffectivePolicy(settings codexcontract.ActivationSettings, policy codexcontract.AccountPolicy) EffectiveAccountPolicy {
	settings = normalizeActivationSettings(settings, settings.ServerID)

	if settings.EmergencyStop {
		return EffectiveAccountPolicy{Allowed: false, SkipReason: "emergency_stop"}
	}
	if !settings.Enabled {
		return EffectiveAccountPolicy{Allowed: false, SkipReason: "global_disabled"}
	}
	if strings.EqualFold(strings.TrimSpace(policy.Mode), codexcontract.AccountPolicyDisabled) {
		return EffectiveAccountPolicy{Allowed: false, SkipReason: "account_disabled"}
	}

	eff := EffectiveAccountPolicy{
		Allowed:                   true,
		ScheduleMode:              settings.DefaultScheduleMode,
		ScheduleConfig:            settings.DefaultScheduleConfig,
		DailyBudget:               settings.DefaultDailyBudget,
		WeeklyUsageCeilingPercent: settings.WeeklyUsageCeilingPercent,
		QuietHours:                settings.QuietHours,
	}
	if eff.ScheduleConfig.PostResetDelayS <= 0 {
		eff.ScheduleConfig.PostResetDelayS = settings.PostResetDelaySec
	}

	if strings.EqualFold(strings.TrimSpace(policy.Mode), codexcontract.AccountPolicyCustom) {
		if strings.TrimSpace(policy.ScheduleMode) != "" {
			eff.ScheduleMode = strings.TrimSpace(policy.ScheduleMode)
			eff.ScheduleConfig = policy.ScheduleConfig
		}
		if policy.DailyBudget > 0 {
			eff.DailyBudget = policy.DailyBudget
		}
		if policy.WeeklyUsageCeilingPercent > 0 {
			eff.WeeklyUsageCeilingPercent = policy.WeeklyUsageCeilingPercent
		}
		// custom 模式下直接采用账号自身的 QuietHours（允许显式关闭或改写免打扰时段）。
		if policy.QuietHours.Enabled || strings.TrimSpace(policy.QuietHours.Start) != "" || strings.TrimSpace(policy.QuietHours.End) != "" {
			eff.QuietHours = policy.QuietHours
		} else {
			eff.QuietHours = codexcontract.QuietHoursConfig{Enabled: false}
		}
		if eff.ScheduleConfig.PostResetDelayS <= 0 {
			eff.ScheduleConfig.PostResetDelayS = settings.PostResetDelaySec
		}
	}
	return eff
}

// --- ActivationService 接口实现 ---

func (s *Service) GetSettings(ctx context.Context) (string, codexcontract.ActivationSettings, error) {
	if s.store == nil {
		return cpaext.TrialHoldUninitializedStatus, DefaultActivationSettings(""), nil
	}
	if ready, err := s.store.IsSchemaReady(ctx); err != nil {
		return "", codexcontract.ActivationSettings{}, err
	} else if !ready {
		return cpaext.TrialHoldUninitializedStatus, DefaultActivationSettings(""), nil
	}

	serverID, unsupported, err := s.resolveReadServerID(ctx)
	if err != nil {
		return "", codexcontract.ActivationSettings{}, err
	}
	if unsupported {
		return "unsupported", DefaultActivationSettings(""), nil
	}

	saved, trialHold, err := s.store.GetActivationSettings(ctx, serverID)
	if err != nil {
		return "", codexcontract.ActivationSettings{}, err
	}
	if trialHold {
		return cpaext.TrialHoldUninitializedStatus, DefaultActivationSettings(serverID), nil
	}
	return "ok", normalizeActivationSettings(saved, serverID), nil
}

func (s *Service) SaveSettings(ctx context.Context, settings codexcontract.ActivationSettings, actorSession string) (codexcontract.ActivationSettings, error) {
	if s.store == nil {
		return codexcontract.ActivationSettings{}, errors.New("codexactivation: store unavailable")
	}
	snap, err := s.requireWritableAuthority(ctx)
	if err != nil {
		return codexcontract.ActivationSettings{}, err
	}

	normalized := normalizeActivationSettings(settings, snap.ServerID)
	// 校验默认调度配置合法性（即使当前关闭也校验，防止保存无效 Cron 或过密间隔）。
	if _, _, errs, _ := ValidateAndPreviewSchedule(
		normalized.DefaultScheduleMode,
		normalized.DefaultScheduleConfig,
		normalized.QuietHours,
		0,
		s.now(),
		defaultPreviewCount,
	); len(errs) > 0 {
		return codexcontract.ActivationSettings{}, fmt.Errorf("invalid activation schedule settings: %s", strings.Join(errs, "; "))
	}

	existing, trialHold, err := s.store.GetActivationSettings(ctx, snap.ServerID)
	if err != nil {
		return codexcontract.ActivationSettings{}, err
	}
	if trialHold {
		return codexcontract.ActivationSettings{}, ErrTrialHoldUninitialized
	}
	normalized.PolicyRev = existing.PolicyRev + 1
	normalized.UpdatedAtMS = s.now().UTC().UnixMilli()

	if err := s.store.SaveActivationSettings(ctx, normalized); err != nil {
		return codexcontract.ActivationSettings{}, err
	}

	detail, _ := json.Marshal(map[string]any{
		"emergency_stop":        normalized.EmergencyStop,
		"enabled":               normalized.Enabled,
		"default_schedule_mode": normalized.DefaultScheduleMode,
		"default_daily_budget":  normalized.DefaultDailyBudget,
		"policy_rev":            normalized.PolicyRev,
	})
	_ = s.store.InsertAuditEvent(ctx, codexcontract.AuditEventRecord{
		EventID:      newID("aud"),
		ServerID:     snap.ServerID,
		Category:     "codex_activation",
		Action:       "save_settings",
		ActorSession: strings.TrimSpace(actorSession),
		DetailJSON:   string(detail),
		CreatedAtMS:  normalized.UpdatedAtMS,
	})
	return normalized, nil
}

func (s *Service) PreviewSchedule(ctx context.Context, req codexcontract.ActivationSchedulePreviewRequest) (codexcontract.ActivationSchedulePreviewResponse, error) {
	now := s.now()
	count := req.Count
	if count <= 0 {
		count = defaultPreviewCount
	}
	fires, _, errs, warnings := ValidateAndPreviewSchedule(
		req.ScheduleMode,
		req.ScheduleConfig,
		req.QuietHours,
		req.ConfirmedResetAtMS,
		now,
		count,
	)

	msList := make([]int64, 0, len(fires))
	isoList := make([]string, 0, len(fires))
	for _, t := range fires {
		msList = append(msList, t.UTC().UnixMilli())
		isoList = append(isoList, t.Format(time.RFC3339))
	}

	dailyBudget := req.DailyBudget
	if dailyBudget <= 0 {
		dailyBudget = defaultDailyBudget
	}
	eligible := s.countEligibleAccounts(ctx, req.AllowedPlanTypes)
	estimatedDailyCalls := eligible * dailyBudget
	estimatedDailyTokens := int64(estimatedDailyCalls) * defaultTokensPerCall

	return codexcontract.ActivationSchedulePreviewResponse{
		PreviewID:            newID("prev"),
		Valid:                len(errs) == 0,
		Errors:               errs,
		Warnings:             warnings,
		NextFireTimesMS:      msList,
		NextFireTimesISO:     isoList,
		EligibleAccounts:     eligible,
		EstimatedDailyCalls:  estimatedDailyCalls,
		EstimatedDailyTokens: estimatedDailyTokens,
	}, nil
}

func (s *Service) ListAccountPolicies(ctx context.Context) (string, []codexcontract.AccountPolicy, error) {
	if s.store == nil {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.AccountPolicy{}, nil
	}
	if ready, err := s.store.IsSchemaReady(ctx); err != nil {
		return "", nil, err
	} else if !ready {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.AccountPolicy{}, nil
	}

	serverID, unsupported, err := s.resolveReadServerID(ctx)
	if err != nil {
		return "", nil, err
	}
	if unsupported {
		return "unsupported", []codexcontract.AccountPolicy{}, nil
	}

	saved, trialHold, err := s.store.ListAccountPolicies(ctx, serverID)
	if err != nil {
		return "", nil, err
	}
	if trialHold {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.AccountPolicy{}, nil
	}

	byID := make(map[string]codexcontract.AccountPolicy, len(saved))
	for _, p := range saved {
		byID[p.AccountID] = p
	}
	// 若 CPA 可达，将发现的 Codex auth 目标合并展示，便于管理员直接配置覆盖策略。
	if targets, tErr := s.fetchCodexAuthTargets(ctx); tErr == nil {
		for _, t := range targets {
			p, ok := byID[t.TargetID]
			if !ok {
				p = codexcontract.AccountPolicy{
					ServerID:  serverID,
					AccountID: t.TargetID,
					Mode:      codexcontract.AccountPolicyInherit,
				}
			}
			if p.AuthIndex == "" {
				p.AuthIndex = t.AuthIndex
			}
			if p.DisplayName == "" {
				p.DisplayName = t.DisplayName
			}
			byID[t.TargetID] = p
		}
	}

	out := make([]codexcontract.AccountPolicy, 0, len(byID))
	for _, p := range byID {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AccountID < out[j].AccountID })
	return "ok", out, nil
}

func (s *Service) SaveAccountPolicy(ctx context.Context, policy codexcontract.AccountPolicy, actorSession string) (codexcontract.AccountPolicy, error) {
	if s.store == nil {
		return codexcontract.AccountPolicy{}, errors.New("codexactivation: store unavailable")
	}
	if strings.TrimSpace(policy.AccountID) == "" {
		return codexcontract.AccountPolicy{}, errors.New("codexactivation: account_id is required")
	}
	snap, err := s.requireWritableAuthority(ctx)
	if err != nil {
		return codexcontract.AccountPolicy{}, err
	}

	mode := strings.ToLower(strings.TrimSpace(policy.Mode))
	if mode == "" {
		mode = codexcontract.AccountPolicyInherit
	}
	switch mode {
	case codexcontract.AccountPolicyInherit, codexcontract.AccountPolicyCustom, codexcontract.AccountPolicyDisabled:
	default:
		return codexcontract.AccountPolicy{}, fmt.Errorf("unsupported account policy mode %q", policy.Mode)
	}
	policy.Mode = mode
	policy.ServerID = snap.ServerID

	if mode == codexcontract.AccountPolicyCustom && strings.TrimSpace(policy.ScheduleMode) != "" {
		if _, _, errs, _ := ValidateAndPreviewSchedule(
			policy.ScheduleMode,
			policy.ScheduleConfig,
			policy.QuietHours,
			policy.LastConfirmedResetAtMS,
			s.now(),
			defaultPreviewCount,
		); len(errs) > 0 {
			return codexcontract.AccountPolicy{}, fmt.Errorf("invalid custom account schedule: %s", strings.Join(errs, "; "))
		}
	}

	existing, trialHold, err := s.store.GetAccountPolicy(ctx, snap.ServerID, policy.AccountID)
	if err != nil {
		return codexcontract.AccountPolicy{}, err
	}
	if trialHold {
		return codexcontract.AccountPolicy{}, ErrTrialHoldUninitialized
	}
	policy.PolicyRev = existing.PolicyRev + 1
	policy.UpdatedAtMS = s.now().UTC().UnixMilli()
	if policy.LastConfirmedResetAtMS == 0 {
		policy.LastConfirmedResetAtMS = existing.LastConfirmedResetAtMS
	}
	if policy.LastWindowState == "" {
		policy.LastWindowState = existing.LastWindowState
	}
	if policy.LastCheckedAtMS == 0 {
		policy.LastCheckedAtMS = existing.LastCheckedAtMS
	}

	if err := s.store.UpsertAccountPolicy(ctx, policy); err != nil {
		return codexcontract.AccountPolicy{}, err
	}
	_ = s.store.InsertAuditEvent(ctx, codexcontract.AuditEventRecord{
		EventID:      newID("aud"),
		ServerID:     snap.ServerID,
		Category:     "codex_activation",
		Action:       "save_account_policy",
		ActorSession: strings.TrimSpace(actorSession),
		TargetID:     policy.AccountID,
		DetailJSON:   fmt.Sprintf(`{"mode":%q,"policy_rev":%d}`, policy.Mode, policy.PolicyRev),
		CreatedAtMS:  policy.UpdatedAtMS,
	})
	return policy, nil
}

func (s *Service) ListLogs(ctx context.Context, accountID string, limit int) (string, []codexcontract.ActivationLog, error) {
	if s.store == nil {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.ActivationLog{}, nil
	}
	if ready, err := s.store.IsSchemaReady(ctx); err != nil {
		return "", nil, err
	} else if !ready {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.ActivationLog{}, nil
	}

	serverID, unsupported, err := s.resolveReadServerID(ctx)
	if err != nil {
		return "", nil, err
	}
	if unsupported {
		return "unsupported", []codexcontract.ActivationLog{}, nil
	}

	items, trialHold, err := s.store.ListActivationLogs(ctx, serverID, strings.TrimSpace(accountID), limit)
	if err != nil {
		return "", nil, err
	}
	if trialHold {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.ActivationLog{}, nil
	}
	if items == nil {
		items = []codexcontract.ActivationLog{}
	}
	return "ok", items, nil
}

func (s *Service) TriggerManual(ctx context.Context, req codexcontract.ActivationTriggerRequest, actorSession string) (codexcontract.ActivationTriggerResponse, error) {
	if s.store == nil {
		return codexcontract.ActivationTriggerResponse{}, errors.New("codexactivation: store unavailable")
	}
	snap, err := s.requireWritableAuthority(ctx)
	if err != nil {
		return codexcontract.ActivationTriggerResponse{}, err
	}

	savedSettings, trialHold, err := s.store.GetActivationSettings(ctx, snap.ServerID)
	if err != nil {
		return codexcontract.ActivationTriggerResponse{}, err
	}
	if trialHold {
		return codexcontract.ActivationTriggerResponse{
			Status:  cpaext.TrialHoldUninitializedStatus,
			Results: []codexcontract.ActivationLog{},
		}, nil
	}
	settings := normalizeActivationSettings(savedSettings, snap.ServerID)

	targets, err := s.fetchCodexAuthTargets(ctx)
	if err != nil {
		return codexcontract.ActivationTriggerResponse{}, err
	}
	targetMap := make(map[string]cpaext.RoutingTargetDTO, len(targets))
	for _, t := range targets {
		targetMap[t.TargetID] = t
	}

	policies, _, err := s.store.ListAccountPolicies(ctx, snap.ServerID)
	if err != nil {
		return codexcontract.ActivationTriggerResponse{}, err
	}
	policyMap := make(map[string]codexcontract.AccountPolicy, len(policies))
	for _, p := range policies {
		policyMap[p.AccountID] = p
	}

	filterSet := make(map[string]struct{}, len(req.AccountIDs))
	for _, id := range req.AccountIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			filterSet[trimmed] = struct{}{}
		}
	}

	// 模式 1：仅对账 uncertain 日志（只读查原 run_id + quota-read，绝不新发 run_id）。
	if req.ReconcileOnly {
		uncertainLogs, _, err := s.store.ListUncertainActivationLogs(ctx, snap.ServerID, 100)
		if err != nil {
			return codexcontract.ActivationTriggerResponse{}, err
		}
		results := make([]codexcontract.ActivationLog, 0, len(uncertainLogs))
		for _, uLog := range uncertainLogs {
			if len(filterSet) > 0 {
				if _, ok := filterSet[uLog.AccountID]; !ok {
					continue
				}
			}
			t := targetMap[uLog.AccountID]
			if t.TargetID == "" {
				t = cpaext.RoutingTargetDTO{TargetID: uLog.AccountID, TargetKind: "auth", Provider: "codex"}
			}
			rec := s.reconcileUncertainLog(ctx, snap, settings, uLog, t, policyMap[uLog.AccountID])
			results = append(results, rec)
		}
		_ = s.store.InsertAuditEvent(ctx, codexcontract.AuditEventRecord{
			EventID:      newID("aud"),
			ServerID:     snap.ServerID,
			Category:     "codex_activation",
			Action:       "reconcile_uncertain",
			ActorSession: strings.TrimSpace(actorSession),
			DetailJSON:   fmt.Sprintf(`{"count":%d}`, len(results)),
			CreatedAtMS:  s.now().UTC().UnixMilli(),
		})
		return codexcontract.ActivationTriggerResponse{Status: "ok", Results: results}, nil
	}

	// 模式 2：手动触发指定账号（或全部已发现 Codex auth 账号）执行预检与单次受控激活。
	// 必须先通过统一写前门禁（observe 模式或未启用 probe_auto 时零远端触发）。
	if _, guardErr := cpaext.GuardWrite(ctx, s.authority, cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionProbeAuto,
		RequiredCapabilities:    []string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1, cpaext.CapQuotaReadV1},
		InstallationID:          snap.InstallationID,
		ConnectionID:            snap.ConnectionID,
		ExpectedServerID:        snap.ServerID,
		ExpectedBootID:          snap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(snap.ConnectionEpoch),
		RequirePersisted:        true,
	}); guardErr != nil {
		return codexcontract.ActivationTriggerResponse{}, mapActivationGuardError(guardErr)
	}
	var selected []cpaext.RoutingTargetDTO
	if len(filterSet) > 0 {
		// Enforce unique live target identity check BEFORE consuming budget.
		countByID := make(map[string]int, len(targets))
		for _, t := range targets {
			countByID[t.TargetID]++
		}
		for _, id := range req.AccountIDs {
			trimmed := strings.TrimSpace(id)
			if trimmed == "" {
				continue
			}
			if countByID[trimmed] > 1 {
				return codexcontract.ActivationTriggerResponse{}, &httpStatusError{
					status: http.StatusConflict,
					msg:    "codexactivation: ambiguous target " + trimmed,
				}
			}
			if t, ok := targetMap[trimmed]; ok {
				selected = append(selected, t)
			} else {
				return codexcontract.ActivationTriggerResponse{}, &httpStatusError{
					status: http.StatusConflict,
					msg:    "codexactivation: target not found in live routing catalog " + trimmed,
				}
			}
		}
	} else {
		selected = targets
	}

	results := make([]codexcontract.ActivationLog, 0, len(selected))
	for _, t := range selected {
		res := s.evaluateAndActivateAccount(ctx, snap, settings, t, policyMap[t.TargetID], "manual")
		results = append(results, res)
	}

	_ = s.store.InsertAuditEvent(ctx, codexcontract.AuditEventRecord{
		EventID:      newID("aud"),
		ServerID:     snap.ServerID,
		Category:     "codex_activation",
		Action:       "trigger_manual",
		ActorSession: strings.TrimSpace(actorSession),
		DetailJSON:   fmt.Sprintf(`{"accounts":%d,"preview_id":%q}`, len(results), strings.TrimSpace(req.PreviewID)),
		CreatedAtMS:  s.now().UTC().UnixMilli(),
	})
	return codexcontract.ActivationTriggerResponse{Status: "ok", Results: results}, nil
}

// --- Background Scheduler ---

func (s *Service) Start(ctx context.Context) {
	if s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.lifecycleMu.Lock()
	if s.cancel != nil {
		s.lifecycleMu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(1)
	s.lifecycleMu.Unlock()

	go func() {
		defer s.wg.Done()
		s.schedulerLoop(runCtx)
	}()
}

func (s *Service) Stop() {
	if s == nil {
		return
	}
	s.lifecycleMu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

func (s *Service) schedulerLoop(ctx context.Context) {
	ticker := time.NewTicker(s.tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.RunSchedulerTick(ctx)
		}
	}
}

// RunSchedulerTick 执行单轮后台调度（导出便于确定性单测直接驱动，零真实 sleep）。
// 在 60s Trial Hold / 启动写冻结或表未就绪期间立即挂起跳过，零写入、零 CPA 主动请求。
func (s *Service) RunSchedulerTick(ctx context.Context) {
	if s == nil || s.store == nil || s.authority == nil {
		return
	}
	if ctx.Err() != nil {
		return
	}
	if middleware.IsProcessStartupWriteFreezeActive() || middleware.IsProcessTrialHoldActive() {
		return
	}
	ready, err := s.store.IsSchemaReady(ctx)
	if err != nil || !ready {
		return
	}
	allowed, _ := s.authority.WriteAllowed(ctx)
	if !allowed {
		return
	}
	snap, err := s.authority.Snapshot(ctx)
	if err != nil || !snap.Writable || !snap.Supported || snap.ServerID == "" {
		return
	}
	if !snap.Capabilities.HasCapability(cpaext.CapDiagnosticRunV1) ||
		!snap.Capabilities.HasCapability(cpaext.CapDiagnosticBindingV1) ||
		!snap.Capabilities.HasCapability(cpaext.CapQuotaReadV1) {
		return
	}

	savedSettings, trialHold, err := s.store.GetActivationSettings(ctx, snap.ServerID)
	if err != nil || trialHold {
		return
	}
	settings := normalizeActivationSettings(savedSettings, snap.ServerID)

	targets, err := s.fetchCodexAuthTargets(ctx)
	if err != nil {
		return
	}
	targetMap := make(map[string]cpaext.RoutingTargetDTO, len(targets))
	for _, t := range targets {
		targetMap[t.TargetID] = t
	}
	policies, _, err := s.store.ListAccountPolicies(ctx, snap.ServerID)
	if err != nil {
		return
	}
	policyMap := make(map[string]codexcontract.AccountPolicy, len(policies))
	for _, p := range policies {
		policyMap[p.AccountID] = p
	}

	// 1. 优先对账已有 uncertain / 崩溃遗留 dispatching 记录（仅查原 run_id 与只读 quota-read，即使总停也可安全完成只读对账）。
	uncertainLogs, _, err := s.store.ListUncertainActivationLogs(ctx, snap.ServerID, 50)
	if err == nil {
		for _, uLog := range uncertainLogs {
			if ctx.Err() != nil {
				return
			}
			// 若是本进程/同实例刚抢占不足 60s 的 dispatching 记录，避免干扰正在进行的单次网络调用；
			// 超过 60s 仍停留 dispatching 的视为崩溃孤儿，按原 run_id 只读对账收敛。
			if uLog.Status == codexcontract.ActivationStatusDispatching &&
				s.now().UTC().UnixMilli()-uLog.UpdatedAtMS < int64(time.Minute/time.Millisecond) {
				continue
			}
			t := targetMap[uLog.AccountID]
			if t.TargetID == "" {
				t = cpaext.RoutingTargetDTO{TargetID: uLog.AccountID, TargetKind: "auth", Provider: "codex"}
			}
			_ = s.reconcileUncertainLog(ctx, snap, settings, uLog, t, policyMap[uLog.AccountID])
		}
	}

	// 2. 全局紧急总停、总开关关闭或全局写入总闸未启用 probe_auto 时，不触发任何新激活调度。
	if settings.EmergencyStop || !settings.Enabled {
		return
	}
	if !cpaext.IsActionAllowedByPolicy(s.authority, cpaext.ActionProbeAuto) {
		return
	}

	now := s.now()
	for _, t := range targets {
		if ctx.Err() != nil {
			return
		}
		policy := policyMap[t.TargetID]
		eff := ResolveEffectivePolicy(settings, policy)
		if !eff.Allowed {
			continue
		}
		anchorMS := policy.LastConfirmedResetAtMS
		if latestLogReset, _, lErr := s.store.FindLatestConfirmedResetAtMS(ctx, snap.ServerID, t.TargetID); lErr == nil && latestLogReset > anchorMS {
			anchorMS = latestLogReset
		}
		due, _ := IsAccountScheduleDue(
			eff.ScheduleMode,
			eff.ScheduleConfig,
			eff.QuietHours,
			anchorMS,
			policy.LastCheckedAtMS,
			now,
		)
		if !due {
			continue
		}
		_ = s.evaluateAndActivateAccount(ctx, snap, settings, t, policy, "scheduled")
	}
}

// --- 核心 v2.2 §5.2 状态机、原子抢占、发送、对账与写回 ---

func (s *Service) evaluateAndActivateAccount(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	settings codexcontract.ActivationSettings,
	target cpaext.RoutingTargetDTO,
	policy codexcontract.AccountPolicy,
	triggerSource string,
) codexcontract.ActivationLog {
	nowMS := s.now().UTC().UnixMilli()
	accountID := target.TargetID
	workspaceID := strings.TrimSpace(policy.WorkspaceID)
	eff := ResolveEffectivePolicy(settings, policy)

	baseLog := func(windowState, status, skipReason string) codexcontract.ActivationLog {
		return codexcontract.ActivationLog{
			LogID:         newID("act"),
			ServerID:      snap.ServerID,
			BillingDomain: "codex",
			AccountID:     accountID,
			WorkspaceID:   workspaceID,
			WindowScope:   "5h",
			TriggerSource: triggerSource,
			ScheduleMode:  eff.ScheduleMode,
			WindowState:   windowState,
			Status:        status,
			SkipReason:    skipReason,
			CreatedAtMS:   nowMS,
			UpdatedAtMS:   nowMS,
		}
	}

	// 1. 严格优先级检查（EmergencyStop > Enabled > AccountDisabled > AccountCustom > GlobalDefault）。
	if !eff.Allowed {
		entry := baseLog(codexcontract.WindowStateSkipped, codexcontract.ActivationStatusSkipped, eff.SkipReason)
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		return entry
	}

	// 2. 账号禁用、冷却保护或缺失绑定版本保护（消耗预算前强校验）。
	if target.Disabled || !target.Available {
		entry := baseLog(codexcontract.WindowStateSkipped, codexcontract.ActivationStatusSkipped, "account_disabled_or_cooling")
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateSkipped, 0, nowMS)
		return entry
	}
	if !snap.Capabilities.HasCapability(cpaext.CapDiagnosticRunV1) || !snap.Capabilities.HasCapability(cpaext.CapDiagnosticBindingV1) {
		entry := baseLog(codexcontract.WindowStateSkipped, codexcontract.ActivationStatusSkipped, "capability_missing")
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		return entry
	}
	if strings.TrimSpace(target.BindingRev) == "" {
		entry := baseLog(codexcontract.WindowStateSkipped, codexcontract.ActivationStatusSkipped, "binding_rev_missing")
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		return entry
	}

	// 3. 若该账号存在未收敛的 uncertain 记录，优先对账，绝不重复新发 run_id。
	if uncertainLogs, _, uErr := s.store.ListUncertainActivationLogs(ctx, snap.ServerID, 50); uErr == nil {
		for _, uLog := range uncertainLogs {
			if uLog.AccountID == accountID {
				return s.reconcileUncertainLog(ctx, snap, settings, uLog, target, policy)
			}
		}
	}

	// 4. 首次只读 quota-read 预检。
	quotaResp1, qErr := s.readCodexQuota(ctx, snap, target, workspaceID)
	if qErr != nil {
		entry := baseLog(codexcontract.WindowStateUnknown, codexcontract.ActivationStatusSkipped, "quota_read_error")
		entry.ErrorCode = "quota_read_error"
		entry.ErrorMessage = qErr.Error()
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateUnknown, 0, nowMS)
		return entry
	}

	parsed1 := parseCodexQuotaRead(quotaResp1, policy)
	if parsed1.WorkspaceID != "" {
		workspaceID = parsed1.WorkspaceID
	}

	// 5. 套餐白名单检查（默认仅允许 plus，可在配置中扩展 prolite/team 等）。
	if !isPlanTypeAllowed(parsed1.PlanType, settings.AllowedPlanTypes) {
		entry := baseLog(codexcontract.WindowStateSkipped, codexcontract.ActivationStatusSkipped, "plan_type_not_allowed")
		entry.WorkspaceID = workspaceID
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateSkipped, 0, nowMS)
		return entry
	}

	// 6. 7d 周窗口缺失或触达上限保护（默认 >= 95% 停发）。
	if parsed1.Weekly == nil || parsed1.Weekly.UsedPercent == nil {
		entry := baseLog(codexcontract.WindowStateSkipped, codexcontract.ActivationStatusSkipped, "weekly_window_missing")
		entry.WorkspaceID = workspaceID
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateSkipped, 0, nowMS)
		return entry
	}
	if *parsed1.Weekly.UsedPercent >= eff.WeeklyUsageCeilingPercent {
		entry := baseLog(codexcontract.WindowStateSkipped, codexcontract.ActivationStatusSkipped, "weekly_ceiling_reached")
		entry.WorkspaceID = workspaceID
		entry.WeeklyUsedPercent = cloneFloatPtr(parsed1.Weekly.UsedPercent)
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateSkipped, 0, nowMS)
		return entry
	}

	// 7. 5h 主窗口缺失保护。
	if parsed1.FiveHour == nil || parsed1.FiveHour.UsedPercent == nil {
		entry := baseLog(codexcontract.WindowStateUnknown, codexcontract.ActivationStatusSkipped, "five_hour_window_missing")
		entry.WorkspaceID = workspaceID
		entry.WeeklyUsedPercent = cloneFloatPtr(parsed1.Weekly.UsedPercent)
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateUnknown, 0, nowMS)
		return entry
	}

	// 8. 严格执行 v2.2 §5.2 未激活窗口识别状态机（State A / State B / State C）。
	used1 := *parsed1.FiveHour.UsedPercent
	resetAt1 := int64Val(parsed1.FiveHour.ResetAtMS)
	resetAfter1 := int64ValDefault(parsed1.FiveHour.ResetAfterSeconds, -1)

	localAnchorMS := policy.LastConfirmedResetAtMS
	if latestLogReset, _, lErr := s.store.FindLatestConfirmedResetAtMS(ctx, snap.ServerID, accountID); lErr == nil && latestLogReset > localAnchorMS {
		localAnchorMS = latestLogReset
	}

	// State A (active_in_progress): used_percent > 0 && reset_at_ms > now -> 跳过并刷新本地已确认锚点。
	if used1 > 0 && resetAt1 > nowMS {
		entry := baseLog(codexcontract.WindowStateActiveInProgress, codexcontract.ActivationStatusSkipped, "window_already_active")
		entry.WorkspaceID = workspaceID
		entry.ObservedUsedPercent = &used1
		entry.ObservedResetAtMS = resetAt1
		entry.ConfirmedResetAtMS = resetAt1
		entry.WeeklyUsedPercent = cloneFloatPtr(parsed1.Weekly.UsedPercent)
		_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateActiveInProgress, resetAt1, nowMS)
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		return entry
	}
	if used1 > 0 {
		entry := baseLog(codexcontract.WindowStateUnknown, codexcontract.ActivationStatusSkipped, "expired_nonzero_window")
		entry.WorkspaceID = workspaceID
		entry.ObservedUsedPercent = &used1
		entry.ObservedResetAtMS = resetAt1
		entry.WeeklyUsedPercent = cloneFloatPtr(parsed1.Weekly.UsedPercent)
		_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateUnknown, 0, nowMS)
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		return entry
	}

	// 此时 used_percent == 0：
	// State B (active_confirmed_zero): reset_at_ms > now 且存在 ±120s 内未过期的本地 confirmed_reset_at_ms -> 跳过！
	if resetAt1 > nowMS && localAnchorMS > nowMS && absInt64(resetAt1-localAnchorMS) <= anchorMatchToleranceMS {
		entry := baseLog(codexcontract.WindowStateActiveConfirmedZero, codexcontract.ActivationStatusSkipped, "active_confirmed_zero_anchor")
		entry.WorkspaceID = workspaceID
		entry.ObservedUsedPercent = &used1
		entry.ObservedResetAtMS = resetAt1
		entry.ConfirmedResetAtMS = localAnchorMS
		entry.WeeklyUsedPercent = cloneFloatPtr(parsed1.Weekly.UsedPercent)
		_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateActiveConfirmedZero, localAnchorMS, nowMS)
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		return entry
	}

	// State C (unactivated_ready) 三条件判定：
	// (1) reset_at_ms <= now 或缺失 reset_at_ms；
	// (2) reset_after_seconds >= 17940；
	// (3) 仅存在未来 reset_at_ms -> 等待 3s 二次只读 quota-read：
	//     若 reset_at_2 - reset_at_1 >= 2000ms（随墙钟漂移）-> unactivated_ready；
	//     若 reset_at 固定锁定 -> State B active_confirmed_zero，记录锚点并跳过！
	observedUsed := used1
	observedReset := resetAt1
	switch {
	case resetAt1 <= nowMS:
		// C(1) 直接放行
	case resetAfter1 >= fullFiveHourResetSec:
		// C(2) 满 5h 浮动窗口直接放行
	default:
		// C(3) 3 秒二次漂移复核
		if err := s.sleep(ctx, s.driftRecheckDelay); err != nil {
			entry := baseLog(codexcontract.WindowStateUnknown, codexcontract.ActivationStatusSkipped, "context_cancelled")
			entry.WorkspaceID = workspaceID
			_ = s.store.InsertActivationSkipLog(ctx, entry)
			return entry
		}
		quotaResp2, qErr2 := s.readCodexQuota(ctx, snap, target, workspaceID)
		if qErr2 != nil {
			entry := baseLog(codexcontract.WindowStateUnknown, codexcontract.ActivationStatusSkipped, "quota_recheck_error")
			entry.WorkspaceID = workspaceID
			entry.ErrorCode = "quota_recheck_error"
			entry.ErrorMessage = qErr2.Error()
			_ = s.store.InsertActivationSkipLog(ctx, entry)
			return entry
		}
		now2MS := s.now().UTC().UnixMilli()
		parsed2 := parseCodexQuotaRead(quotaResp2, policy)
		if parsed2.FiveHour == nil || parsed2.FiveHour.UsedPercent == nil {
			entry := baseLog(codexcontract.WindowStateUnknown, codexcontract.ActivationStatusSkipped, "five_hour_window_missing_recheck")
			entry.WorkspaceID = workspaceID
			_ = s.store.InsertActivationSkipLog(ctx, entry)
			return entry
		}
		used2 := *parsed2.FiveHour.UsedPercent
		resetAt2 := int64Val(parsed2.FiveHour.ResetAtMS)
		resetAfter2 := int64ValDefault(parsed2.FiveHour.ResetAfterSeconds, -1)
		observedUsed = used2
		observedReset = resetAt2

		if used2 > 0 && resetAt2 > now2MS {
			entry := baseLog(codexcontract.WindowStateActiveInProgress, codexcontract.ActivationStatusSkipped, "window_activated_during_recheck")
			entry.WorkspaceID = workspaceID
			entry.ObservedUsedPercent = &used2
			entry.ObservedResetAtMS = resetAt2
			entry.ConfirmedResetAtMS = resetAt2
			entry.WeeklyUsedPercent = cloneFloatPtr(parsed1.Weekly.UsedPercent)
			_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateActiveInProgress, resetAt2, now2MS)
			_ = s.store.InsertActivationSkipLog(ctx, entry)
			return entry
		}

		drifted := resetAt2-resetAt1 >= driftMinThresholdMS || resetAt2 <= now2MS || resetAfter2 >= fullFiveHourResetSec
		if !drifted {
			// 复核确认 reset_at 固定锁定（外部客户端已激活且仍显示 0%）-> 归入 State B，记录锚点并跳过。
			entry := baseLog(codexcontract.WindowStateActiveConfirmedZero, codexcontract.ActivationStatusSkipped, "window_reset_at_locked_on_recheck")
			entry.WorkspaceID = workspaceID
			entry.ObservedUsedPercent = &used2
			entry.ObservedResetAtMS = resetAt2
			entry.ConfirmedResetAtMS = resetAt2
			entry.WeeklyUsedPercent = cloneFloatPtr(parsed1.Weekly.UsedPercent)
			_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, accountID, codexcontract.WindowStateActiveConfirmedZero, resetAt2, now2MS)
			_ = s.store.InsertActivationSkipLog(ctx, entry)
			return entry
		}
	}

	// 9. 已确认为 State C (unactivated_ready)：先在 SQLite BEGIN IMMEDIATE 事务中原子抢占周期去重键与日预算，再发网络请求！
	claimNow := s.now().UTC()
	claimNowMS := claimNow.UnixMilli()
	tzLoc := loadLocationOrUTC(eff.ScheduleConfig.Timezone)
	dailyBucket := claimNow.In(tzLoc).Format("2006-01-02")
	cycleBucket := fmt.Sprintf("5h:%d", claimNowMS/fiveHourMillis)
	dedupeKey := fmt.Sprintf("codex|%s|%s|5h|%s", accountID, workspaceID, cycleBucket)

	runID := newID("actrun")
	stepID := "activate"
	claimLog := codexcontract.ActivationLog{
		LogID:               newID("act"),
		ServerID:            snap.ServerID,
		BillingDomain:       "codex",
		AccountID:           accountID,
		WorkspaceID:         workspaceID,
		WindowScope:         "5h",
		CycleBucket:         cycleBucket,
		DedupeKey:           dedupeKey,
		RunID:               runID,
		StepID:              stepID,
		TriggerSource:       triggerSource,
		ScheduleMode:        eff.ScheduleMode,
		WindowState:         codexcontract.WindowStateUnactivatedReady,
		Status:              codexcontract.ActivationStatusDispatching,
		ObservedUsedPercent: &observedUsed,
		ObservedResetAtMS:   observedReset,
		WeeklyUsedPercent:   cloneFloatPtr(parsed1.Weekly.UsedPercent),
		CreatedAtMS:         claimNowMS,
		UpdatedAtMS:         claimNowMS,
	}

	claimRes, claimErr := s.store.ClaimActivationDispatch(ctx, codexcontract.ClaimActivationDispatchInput{
		Log:         claimLog,
		DailyBucket: dailyBucket,
		DailyLimit:  eff.DailyBudget,
	})
	if claimErr != nil {
		entry := baseLog(codexcontract.WindowStateUnactivatedReady, codexcontract.ActivationStatusFailed, "")
		entry.WorkspaceID = workspaceID
		entry.ErrorCode = "claim_failed"
		entry.ErrorMessage = claimErr.Error()
		return entry
	}
	if claimRes.BudgetExhausted {
		entry := baseLog(codexcontract.WindowStateUnactivatedReady, codexcontract.ActivationStatusSkipped, "daily_budget_exhausted")
		entry.WorkspaceID = workspaceID
		entry.ObservedUsedPercent = &observedUsed
		entry.ObservedResetAtMS = observedReset
		entry.WeeklyUsedPercent = cloneFloatPtr(parsed1.Weekly.UsedPercent)
		_ = s.store.InsertActivationSkipLog(ctx, entry)
		return entry
	}
	if claimRes.DuplicateCycle {
		if claimRes.ExistingLog != nil {
			return *claimRes.ExistingLog
		}
		entry := baseLog(codexcontract.WindowStateUnactivatedReady, codexcontract.ActivationStatusSkipped, "duplicate_cycle")
		entry.WorkspaceID = workspaceID
		return entry
	}

	// 10. 事务已提交，持久化 task_step 后再发起受控 CPA diagnostic-runs 网络调用。
	activeStep := codexcontract.TaskStepRecord{
		ServerID:        snap.ServerID,
		RunID:           runID,
		StepID:          stepID,
		TaskKind:        "activation",
		TargetKind:      "auth",
		TargetID:        accountID,
		BindingRev:      target.BindingRev,
		TemplateVersion: cpaext.DiagnosticTemplateCodexActivationV1,
		Status:          cpaext.DiagnosticStatusRunning,
		StartedAtMS:     claimNowMS,
		UpdatedAtMS:     claimNowMS,
	}
	_ = s.store.UpsertTaskStep(ctx, activeStep)

	diagReq := cpaext.DiagnosticRunRequestDTO{
		RunID:           runID,
		StepID:          stepID,
		Kind:            cpaext.DiagnosticKindActivation,
		TemplateVersion: cpaext.DiagnosticTemplateCodexActivationV1,
		TargetKind:      "auth",
		TargetID:        accountID,
		BindingRev:      target.BindingRev,
		Model:           settings.Model,
		ReasoningEffort: settings.ReasoningEffort,
		MaxOutputTokens: defaultMaxOutputTokens,
		YieldOnInFlight: true,
	}

	diagResp, ambiguous, dispatchErr := s.dispatchAndPollDiagnosticRun(ctx, snap, diagReq, func(pendingDTO cpaext.DiagnosticRunResponseDTO) {
		// Persist remote diagnostic ID immediately on HTTP 202 before polling,
		// so restart/timeout always queries the original remote ID (V24).
		activeStep.Status = firstNonEmpty(pendingDTO.Status, cpaext.DiagnosticStatusPending)
		activeStep.UpdatedAtMS = s.now().UTC().UnixMilli()
		if b, mErr := json.Marshal(pendingDTO); mErr == nil {
			activeStep.ResultJSON = string(b)
		}
		persistCtx, cancel := detachedPersistContext(ctx)
		defer cancel()
		_ = s.store.UpsertTaskStep(persistCtx, activeStep)
	})
	if dispatchErr != nil || ambiguous {
		// 超时、网络异常或状态不明：一律标记 uncertain，保留原 run_id 及已收到的远端 ID 供只读对账，绝不新发 run_id！
		errMsg := "ambiguous activation dispatch outcome"
		if dispatchErr != nil {
			errMsg = sanitizeActivationErrMessage(dispatchErr)
		}
		claimLog.Status = codexcontract.ActivationStatusUncertain
		claimLog.ErrorCode = "dispatch_uncertain"
		claimLog.ErrorMessage = errMsg
		claimLog.UpdatedAtMS = s.now().UTC().UnixMilli()
		activeStep.Status = codexcontract.ActivationStatusUncertain
		activeStep.ErrorCode = "dispatch_uncertain"
		activeStep.ErrorMessage = errMsg
		activeStep.UpdatedAtMS = claimLog.UpdatedAtMS
		if strings.TrimSpace(diagResp.ID) != "" {
			if b, mErr := json.Marshal(diagResp); mErr == nil {
				activeStep.ResultJSON = string(b)
			}
		}
		persistCtx, cancel := detachedPersistContext(ctx)
		defer cancel()
		_ = s.store.UpdateActivationLog(persistCtx, claimLog)
		_ = s.store.UpsertTaskStep(persistCtx, activeStep)
		return claimLog
	}

	return s.finalizeDiagnosticOutcome(ctx, snap, settings, claimLog, diagResp, target, policy, parsed1.PlanType, parsed1.AccountEmail)
}

func (s *Service) finalizeDiagnosticOutcome(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	_ codexcontract.ActivationSettings,
	logEntry codexcontract.ActivationLog,
	diagResp cpaext.DiagnosticRunResponseDTO,
	target cpaext.RoutingTargetDTO,
	policy codexcontract.AccountPolicy,
	planType string,
	accountEmail string,
) codexcontract.ActivationLog {
	nowMS := s.now().UTC().UnixMilli()
	logEntry.LatencyMS = diagResp.LatencyMS
	if diagResp.Usage != nil {
		logEntry.InputTokens = diagResp.Usage.InputTokens
		logEntry.OutputTokens = diagResp.Usage.OutputTokens
	}
	logEntry.UpdatedAtMS = nowMS

	resultBytes, _ := json.Marshal(diagResp)
	stepRec := codexcontract.TaskStepRecord{
		ServerID:        snap.ServerID,
		RunID:           logEntry.RunID,
		StepID:          logEntry.StepID,
		TaskKind:        "activation",
		TargetKind:      "auth",
		TargetID:        logEntry.AccountID,
		BindingRev:      target.BindingRev,
		TemplateVersion: cpaext.DiagnosticTemplateCodexActivationV1,
		Status:          diagResp.Status,
		InnerHTTPStatus: diagResp.InnerHTTPStatus,
		ErrorCode:       diagResp.ErrorCode,
		ErrorMessage:    diagResp.ErrorMessage,
		ResultJSON:      string(resultBytes),
		StartedAtMS:     logEntry.CreatedAtMS,
		FinishedAtMS:    nowMS,
		UpdatedAtMS:     nowMS,
	}

	switch strings.ToLower(strings.TrimSpace(diagResp.Status)) {
	case cpaext.DiagnosticStatusYielded:
		// 在途真实业务让行：清晰记录 yielded，绝不标为 confirmed。
		logEntry.Status = codexcontract.ActivationStatusYielded
		logEntry.SkipReason = firstNonEmpty(diagResp.YieldedReason, "target_auth_in_flight_business")
		logEntry.ConfirmedResetAtMS = 0
		_ = s.store.UpdateActivationLog(ctx, logEntry)
		_ = s.store.UpsertTaskStep(ctx, stepRec)
		_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, logEntry.AccountID, codexcontract.WindowStateActiveInProgress, 0, nowMS)
		return logEntry

	case cpaext.DiagnosticStatusConflict:
		logEntry.Status = codexcontract.ActivationStatusFailed
		logEntry.ErrorCode = firstNonEmpty(diagResp.ErrorCode, "binding_conflict")
		logEntry.ErrorMessage = "diagnostic rejected due to binding or identity conflict"
		_ = s.store.UpdateActivationLog(ctx, logEntry)
		_ = s.store.UpsertTaskStep(ctx, stepRec)
		return logEntry

	case cpaext.DiagnosticStatusSucceeded:
		if diagResp.BindingDrifted ||
			(strings.TrimSpace(diagResp.ObservedBindingRev) != "" && strings.TrimSpace(target.BindingRev) != "" && strings.TrimSpace(diagResp.ObservedBindingRev) != strings.TrimSpace(target.BindingRev)) ||
			(strings.TrimSpace(diagResp.BootID) != "" && strings.TrimSpace(snap.BootID) != "" && strings.TrimSpace(diagResp.BootID) != strings.TrimSpace(snap.BootID)) {
			logEntry.Status = codexcontract.ActivationStatusFailed
			logEntry.ErrorCode = "binding_drifted"
			logEntry.ErrorMessage = "diagnostic observed drifted binding or boot identity"
			stepRec.Status = cpaext.DiagnosticStatusConflict
			stepRec.ErrorCode = "binding_drifted"
			stepRec.ErrorMessage = logEntry.ErrorMessage
			_ = s.store.UpdateActivationLog(ctx, logEntry)
			_ = s.store.UpsertTaskStep(ctx, stepRec)
			return logEntry
		}
		if diagResp.InnerHTTPStatus >= 400 {
			logEntry.Status = codexcontract.ActivationStatusFailed
			logEntry.ErrorCode = firstNonEmpty(diagResp.ErrorCode, fmt.Sprintf("inner_http_%d", diagResp.InnerHTTPStatus))
			logEntry.ErrorMessage = sanitizeActivationDiagMessage(logEntry.ErrorCode, diagResp.ErrorMessage)
			_ = s.store.UpdateActivationLog(ctx, logEntry)
			_ = s.store.UpsertTaskStep(ctx, stepRec)
			return logEntry
		}
		// Record diagnostic execution success separately from 5h window confirmation.
		stepRec.Status = taskStepStatusDiagnosticSucceeded
		_ = s.store.UpsertTaskStep(ctx, stepRec)
		return s.verifyAndConfirmActivation(ctx, snap, logEntry, &stepRec, target, policy, planType, accountEmail)

	case cpaext.DiagnosticStatusPending, cpaext.DiagnosticStatusRunning:
		logEntry.Status = codexcontract.ActivationStatusUncertain
		logEntry.ErrorCode = "diagnostic_still_running"
		_ = s.store.UpdateActivationLog(ctx, logEntry)
		stepRec.Status = codexcontract.ActivationStatusUncertain
		stepRec.FinishedAtMS = 0
		_ = s.store.UpsertTaskStep(ctx, stepRec)
		return logEntry

	default:
		logEntry.Status = codexcontract.ActivationStatusFailed
		logEntry.ErrorCode = firstNonEmpty(diagResp.ErrorCode, "diagnostic_failed")
		logEntry.ErrorMessage = diagResp.ErrorMessage
		_ = s.store.UpdateActivationLog(ctx, logEntry)
		_ = s.store.UpsertTaskStep(ctx, stepRec)
		return logEntry
	}
}

// hasValidConfirmedFiveHourWindow is the single shared strict evidence validator
// used by both immediate post-activation verification and read-only uncertain
// reconciliation. It requires a present 5h window, non-nil valid used_percent,
// a future ResetAtMS (> nowMS), and either positive usage or a reset timestamp
// matching createdAtMS + 5h within anchorMatchToleranceMS.
func hasValidConfirmedFiveHourWindow(parsed parsedCodexQuota, createdAtMS, nowMS int64) bool {
	if parsed.FiveHour == nil || parsed.FiveHour.ResetAtMS == nil || parsed.FiveHour.UsedPercent == nil {
		return false
	}
	resetAt := *parsed.FiveHour.ResetAtMS
	if resetAt <= nowMS {
		return false
	}
	used := *parsed.FiveHour.UsedPercent
	if math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
		return false
	}
	if used > 0 {
		return true
	}
	if createdAtMS <= 0 {
		return false
	}
	expectedReset := createdAtMS + fiveHourMillis
	return absInt64(resetAt-expectedReset) <= anchorMatchToleranceMS
}

func isDiagnosticSucceededStep(step codexcontract.TaskStepRecord) bool {
	st := strings.ToLower(strings.TrimSpace(step.Status))
	if st != taskStepStatusDiagnosticSucceeded && st != cpaext.DiagnosticStatusSucceeded {
		return false
	}
	return step.InnerHTTPStatus < 400
}

func (s *Service) applyConfirmedFiveHourWindow(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	logEntry codexcontract.ActivationLog,
	stepRec *codexcontract.TaskStepRecord,
	target cpaext.RoutingTargetDTO,
	policy codexcontract.AccountPolicy,
	planType string,
	accountEmail string,
	verifyResp cpaext.QuotaReadResponseDTO,
	parsed parsedCodexQuota,
	nowMS int64,
) codexcontract.ActivationLog {
	if parsed.PlanType != "" {
		planType = parsed.PlanType
	}
	if parsed.AccountEmail != "" {
		accountEmail = parsed.AccountEmail
	}
	if parsed.WorkspaceID != "" && logEntry.WorkspaceID == "" {
		logEntry.WorkspaceID = parsed.WorkspaceID
	}

	confirmedResetAtMS := *parsed.FiveHour.ResetAtMS
	used := *parsed.FiveHour.UsedPercent
	windowState := codexcontract.WindowStateActiveConfirmedZero
	if used > 0 {
		windowState = codexcontract.WindowStateActiveInProgress
	}

	logEntry.WindowState = windowState
	logEntry.ObservedUsedPercent = cloneFloatPtr(parsed.FiveHour.UsedPercent)
	logEntry.ObservedResetAtMS = confirmedResetAtMS
	logEntry.ConfirmedResetAtMS = confirmedResetAtMS
	if parsed.Weekly != nil && parsed.Weekly.UsedPercent != nil {
		logEntry.WeeklyUsedPercent = cloneFloatPtr(parsed.Weekly.UsedPercent)
	}
	logEntry.Status = codexcontract.ActivationStatusConfirmed
	logEntry.SkipReason = ""
	logEntry.ErrorCode = ""
	logEntry.ErrorMessage = ""
	logEntry.UpdatedAtMS = nowMS

	// Persist verified quota observation back to quotasnapshot.Service.Write.
	_ = s.writeVerifiedQuotaSnapshot(ctx, logEntry.RunID, target, policy, logEntry.WorkspaceID, planType, accountEmail, verifyResp, parsed)
	_ = s.store.UpdateActivationLog(ctx, logEntry)
	if stepRec != nil {
		_ = s.store.UpsertTaskStep(ctx, *stepRec)
	}
	_ = s.store.UpdateAccountConfirmedAnchor(ctx, snap.ServerID, logEntry.AccountID, windowState, confirmedResetAtMS, nowMS)
	return logEntry
}

func (s *Service) verifyAndConfirmActivation(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	logEntry codexcontract.ActivationLog,
	stepRec *codexcontract.TaskStepRecord,
	target cpaext.RoutingTargetDTO,
	policy codexcontract.AccountPolicy,
	planType string,
	accountEmail string,
) codexcontract.ActivationLog {
	nowMS := s.now().UTC().UnixMilli()
	verifyResp, vErr := s.readCodexQuota(ctx, snap, target, logEntry.WorkspaceID)
	if vErr == nil {
		parsed := parseCodexQuotaRead(verifyResp, policy)
		if hasValidConfirmedFiveHourWindow(parsed, logEntry.CreatedAtMS, nowMS) {
			return s.applyConfirmedFiveHourWindow(ctx, snap, logEntry, stepRec, target, policy, planType, accountEmail, verifyResp, parsed, nowMS)
		}
		// Quota read returned without strict 5h window confirmation: keep uncertain for
		// read-only reconciliation and never write a fake WindowStateActiveConfirmedZero.
		if parsed.WorkspaceID != "" && logEntry.WorkspaceID == "" {
			logEntry.WorkspaceID = parsed.WorkspaceID
		}
		if parsed.Weekly != nil && parsed.Weekly.UsedPercent != nil {
			logEntry.WeeklyUsedPercent = cloneFloatPtr(parsed.Weekly.UsedPercent)
		}
		if parsed.FiveHour != nil {
			if parsed.FiveHour.UsedPercent != nil {
				logEntry.ObservedUsedPercent = cloneFloatPtr(parsed.FiveHour.UsedPercent)
			}
			if parsed.FiveHour.ResetAtMS != nil && *parsed.FiveHour.ResetAtMS > 0 {
				logEntry.ObservedResetAtMS = *parsed.FiveHour.ResetAtMS
			}
		}
		switch {
		case parsed.FiveHour == nil:
			logEntry.ErrorCode = "diagnostic_succeeded_window_missing"
			logEntry.ErrorMessage = "diagnostic succeeded but 5h quota window was missing during verification"
		case parsed.FiveHour.ResetAtMS == nil || *parsed.FiveHour.ResetAtMS <= nowMS:
			logEntry.ErrorCode = "diagnostic_succeeded_reset_expired"
			logEntry.ErrorMessage = "diagnostic succeeded but 5h window reset_at_ms was missing or expired"
		default:
			logEntry.ErrorCode = "diagnostic_succeeded_window_unconfirmed"
			logEntry.ErrorMessage = "diagnostic succeeded but 5h window evidence did not match expected activation window"
		}
		// If an entire 5h cycle has elapsed and read-only quota verification still
		// returns no valid locked 5h window, converge to failed so future cycles are
		// not blocked indefinitely (never re-POSTs).
		if logEntry.CreatedAtMS > 0 && nowMS-logEntry.CreatedAtMS >= fiveHourMillis {
			logEntry.Status = codexcontract.ActivationStatusFailed
			logEntry.WindowState = codexcontract.WindowStateUnknown
			logEntry.SkipReason = taskStepStatusDiagnosticSucceeded
			logEntry.ConfirmedResetAtMS = 0
			logEntry.UpdatedAtMS = nowMS
			_ = s.store.UpdateActivationLog(ctx, logEntry)
			if stepRec != nil {
				_ = s.store.UpsertTaskStep(ctx, *stepRec)
			}
			return logEntry
		}
	} else {
		logEntry.ErrorCode = "diagnostic_succeeded_verification_error"
		logEntry.ErrorMessage = vErr.Error()
	}

	// Keep the record in the read-only uncertain reconciliation queue with the original run_id.
	logEntry.Status = codexcontract.ActivationStatusUncertain
	logEntry.WindowState = codexcontract.WindowStateUnknown
	logEntry.SkipReason = taskStepStatusDiagnosticSucceeded
	logEntry.ConfirmedResetAtMS = 0
	logEntry.UpdatedAtMS = nowMS
	_ = s.store.UpdateActivationLog(ctx, logEntry)
	if stepRec != nil {
		_ = s.store.UpsertTaskStep(ctx, *stepRec)
	}
	return logEntry
}

// reconcileUncertainLog reconciles pending uncertain/dispatching activation records
// strictly via read-only GET /v8/management/extensions/diagnostic-runs/:id and
// read-only quota-read. It never mints a new run_id or re-POSTs a diagnostic run.
func (s *Service) reconcileUncertainLog(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	settings codexcontract.ActivationSettings,
	logEntry codexcontract.ActivationLog,
	target cpaext.RoutingTargetDTO,
	policy codexcontract.AccountPolicy,
) codexcontract.ActivationLog {
	nowMS := s.now().UTC().UnixMilli()
	diagnosticAlreadySucceeded := strings.EqualFold(strings.TrimSpace(logEntry.SkipReason), taskStepStatusDiagnosticSucceeded)
	var (
		existingStep    codexcontract.TaskStepRecord
		hasExistingStep bool
	)
	if strings.TrimSpace(logEntry.RunID) != "" {
		if step, th, sErr := s.store.GetTaskStep(ctx, snap.ServerID, logEntry.RunID, logEntry.StepID); sErr == nil && !th && step.RunID != "" {
			existingStep = step
			hasExistingStep = true
			if isDiagnosticSucceededStep(step) {
				diagnosticAlreadySucceeded = true
			}
		}
	}

	// If diagnostic execution already succeeded and only 5h window confirmation is pending,
	// verify strictly via read-only quota-read using the shared validator.
	if diagnosticAlreadySucceeded {
		stepRec := existingStep
		if !hasExistingStep {
			stepRec = codexcontract.TaskStepRecord{
				ServerID:        snap.ServerID,
				RunID:           logEntry.RunID,
				StepID:          logEntry.StepID,
				TaskKind:        "activation",
				TargetKind:      "auth",
				TargetID:        logEntry.AccountID,
				BindingRev:      target.BindingRev,
				TemplateVersion: cpaext.DiagnosticTemplateCodexActivationV1,
				Status:          taskStepStatusDiagnosticSucceeded,
				StartedAtMS:     logEntry.CreatedAtMS,
				FinishedAtMS:    logEntry.UpdatedAtMS,
				UpdatedAtMS:     nowMS,
			}
		} else {
			stepRec.Status = taskStepStatusDiagnosticSucceeded
			stepRec.UpdatedAtMS = nowMS
		}
		return s.verifyAndConfirmActivation(ctx, snap, logEntry, &stepRec, target, policy, policy.PlanType, "")
	}

	if strings.TrimSpace(logEntry.RunID) != "" {
		probeIDs := []string{logEntry.RunID}
		stepBootMismatch := false
		if hasExistingStep && strings.TrimSpace(existingStep.ResultJSON) != "" {
			var prevDTO cpaext.DiagnosticRunResponseDTO
			if json.Unmarshal([]byte(existingStep.ResultJSON), &prevDTO) == nil {
				if prevDTO.BootID != "" && snap.BootID != "" && prevDTO.BootID != snap.BootID {
					stepBootMismatch = true
				}
				if strings.TrimSpace(prevDTO.ID) != "" && prevDTO.ID != logEntry.RunID {
					probeIDs = append([]string{strings.TrimSpace(prevDTO.ID)}, probeIDs...)
				}
			}
		}
		if !stepBootMismatch {
			if strings.TrimSpace(logEntry.StepID) != "" {
				probeIDs = append(probeIDs, logEntry.RunID+":"+logEntry.StepID)
			}
			var (
				diagResp   cpaext.DiagnosticRunResponseDTO
				statusCode int
				err        error
			)
			for _, id := range probeIDs {
				diagResp, statusCode, err = s.getDiagnosticRun(ctx, snap, id)
				if err == nil && statusCode >= 200 && statusCode < 300 {
					st := strings.ToLower(strings.TrimSpace(diagResp.Status))
					if st == cpaext.DiagnosticStatusPending || st == cpaext.DiagnosticStatusRunning {
						return logEntry
					}
					return s.finalizeDiagnosticOutcome(ctx, snap, settings, logEntry, diagResp, target, policy, policy.PlanType, "")
				}
				if statusCode != http.StatusNotFound {
					// Transient network error: keep uncertain for next read-only check.
					return logEntry
				}
			}
		}
	}

	// If CPA no longer has the original run_id (404, e.g. after restart), fall back
	// to read-only quota-read using the exact same shared 5h window evidence validator.
	verifyResp, qErr := s.readCodexQuota(ctx, snap, target, logEntry.WorkspaceID)
	if qErr != nil {
		return logEntry
	}
	parsed := parseCodexQuotaRead(verifyResp, policy)
	if hasValidConfirmedFiveHourWindow(parsed, logEntry.CreatedAtMS, nowMS) {
		return s.applyConfirmedFiveHourWindow(ctx, snap, logEntry, nil, target, policy, policy.PlanType, "", verifyResp, parsed, nowMS)
	}

	// After 10 minutes with run_id not found and no locked 5h window observed, converge
	// to failed so subsequent cycles are not permanently blocked (never re-POSTs).
	if nowMS-logEntry.CreatedAtMS >= int64(10*time.Minute/time.Millisecond) {
		logEntry.Status = codexcontract.ActivationStatusFailed
		logEntry.ErrorCode = "reconcile_not_found_unconfirmed"
		logEntry.ErrorMessage = "original diagnostic run not found and quota window remained unactivated"
		logEntry.UpdatedAtMS = nowMS
		_ = s.store.UpdateActivationLog(ctx, logEntry)
	}
	return logEntry
}

// writeVerifiedQuotaSnapshot 将只读核验获得的真实 Codex 窗口观测写回 quotasnapshot.Service.Write，
// 准确区分 complete 与 partial 盘点模式。
func (s *Service) writeVerifiedQuotaSnapshot(
	ctx context.Context,
	runID string,
	target cpaext.RoutingTargetDTO,
	policy codexcontract.AccountPolicy,
	workspaceID string,
	planType string,
	accountEmail string,
	resp cpaext.QuotaReadResponseDTO,
	parsed parsedCodexQuota,
) error {
	if s.quotaWriter == nil {
		return nil
	}
	observedAtMS := resp.ObservedAtUnixMS
	if observedAtMS <= 0 {
		observedAtMS = s.now().UTC().UnixMilli()
	}
	obsID := fmt.Sprintf("codex-activation:%s", firstNonEmpty(runID, newID("obs")))

	statusOK := (strings.EqualFold(resp.Status, "ok") ||
		strings.EqualFold(resp.Status, "succeeded") ||
		strings.EqualFold(resp.Status, "completed") ||
		resp.Status == "") &&
		resp.ErrorCode == "" &&
		(resp.InnerHTTPStatus == 0 || (resp.InnerHTTPStatus >= 200 && resp.InnerHTTPStatus < 300))
	inventoryMode := "partial"
	if resp.Complete && statusOK {
		inventoryMode = "complete"
	}

	windows := make([]quotasnapshot.WindowInput, 0, 2)
	if parsed.FiveHour != nil {
		w := buildCodexWindowInput("five-hour", "five_hour", fiveHourSeconds, parsed.FiveHour, obsID, observedAtMS, planType)
		if parsed.Weekly != nil {
			w.RelationshipKind = "concurrent_subwindow"
			w.ContainerWindowID = "weekly"
		}
		windows = append(windows, w)
	}
	if parsed.Weekly != nil {
		w := buildCodexWindowInput("weekly", "weekly", weeklySeconds, parsed.Weekly, obsID, observedAtMS, planType)
		windows = append(windows, w)
	}
	if len(windows) == 0 && inventoryMode == "partial" {
		return nil
	}

	account := quotasnapshot.AccountTarget{
		AuthFileSnapshot:      firstNonEmpty(target.DisplayName, policy.DisplayName, target.TargetID),
		AuthProviderSnapshot:  "codex",
		AuthIndex:             firstNonEmpty(target.AuthIndex, policy.AuthIndex, target.TargetID),
		AuthAccountIDSnapshot: firstNonEmpty(workspaceID, policy.WorkspaceID),
		AccountSnapshot:       firstNonEmpty(accountEmail, policy.DisplayName),
		Source:                firstNonEmpty(target.DisplayName, policy.DisplayName, target.TargetID),
	}

	_, err := s.quotaWriter.Write(ctx, quotasnapshot.WriteRequest{
		Entries: []quotasnapshot.WriteEntry{{
			RowKey:   target.TargetID,
			Provider: "codex",
			Account:  account,
			Observation: &quotasnapshot.ObservationInput{
				Source:              "api_query",
				SourceObservationID: obsID,
				ObservedAtMS:        observedAtMS,
				InventoryScopeKey:   "codex:rate-limits",
				InventoryMode:       inventoryMode,
			},
			Windows: windows,
		}},
	})
	return err
}

func buildCodexWindowInput(
	providerWindowID string,
	windowKind string,
	durationSec int64,
	metric *cpaext.QuotaMetricDTO,
	obsID string,
	observedAtMS int64,
	planType string,
) quotasnapshot.WindowInput {
	dur := durationSec
	mode := "unknown"
	accuracy := "unknown"
	var cycleStartMS, cycleEndMS *int64
	if metric.ResetAtMS != nil && *metric.ResetAtMS > 0 {
		end := *metric.ResetAtMS
		start := end - durationSec*1000
		if start > 0 {
			mode = "fixed"
			accuracy = "exact"
			cycleStartMS = &start
			cycleEndMS = &end
		}
	}
	used := cloneValidPercent(metric.UsedPercent)
	var rem *float64
	if used != nil {
		r := math.Max(0, math.Min(100, 100-*used))
		rem = &r
	}
	return quotasnapshot.WindowInput{
		ProviderWindowID:    providerWindowID,
		WindowKind:          windowKind,
		WindowMode:          mode,
		ModelScopeKind:      "family",
		ModelScopeKey:       codexquota.MainScopeKey,
		Source:              "api_query",
		SourceObservationID: obsID,
		ObservedAtMS:        observedAtMS,
		BoundaryAccuracy:    accuracy,
		CycleStartMS:        cycleStartMS,
		CycleEndMS:          cycleEndMS,
		DurationSeconds:     &dur,
		UsedPercent:         used,
		RemainingPercent:    rem,
		PlanType:            planType,
	}
}

// --- CPA v8 管理接口通信辅助 ---

func (s *Service) fetchCodexAuthTargets(ctx context.Context) ([]cpaext.RoutingTargetDTO, error) {
	if s.authority == nil {
		return nil, cpaext.ErrAuthorityNotConfigured
	}
	resp, err := s.authority.Do(ctx, cpaext.ManagementRequest{
		Method: http.MethodGet,
		Path:   cpaRoutingTargetsPath,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cpa routing targets HTTP %d", resp.StatusCode)
	}
	var dto cpaext.RoutingTargetsDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		return nil, fmt.Errorf("decode routing targets: %w", err)
	}
	out := make([]cpaext.RoutingTargetDTO, 0)
	for _, t := range dto.Targets {
		if strings.EqualFold(t.TargetKind, "auth") && strings.EqualFold(t.Provider, "codex") {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *Service) readCodexQuota(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	target cpaext.RoutingTargetDTO,
	workspaceID string,
) (cpaext.QuotaReadResponseDTO, error) {
	reqBody, err := json.Marshal(cpaext.QuotaReadRequestDTO{
		Source:      "codex",
		TargetKind:  "auth",
		TargetID:    target.TargetID,
		BindingRev:  target.BindingRev,
		AccountID:   target.TargetID,
		WorkspaceID: workspaceID,
	})
	if err != nil {
		return cpaext.QuotaReadResponseDTO{}, err
	}
	headers := make(http.Header)
	headers.Set(cpaext.HeaderGuard, cpaext.HeaderGuardStrict)
	if snap.ServerID != "" {
		headers.Set(cpaext.HeaderServerID, snap.ServerID)
	}
	if snap.BootID != "" {
		headers.Set(cpaext.HeaderBootID, snap.BootID)
	}
	resp, err := s.authority.Do(ctx, cpaext.ManagementRequest{
		Method:  http.MethodPost,
		Path:    cpaQuotaReadPath,
		Headers: headers,
		Body:    reqBody,
	})
	if err != nil {
		return cpaext.QuotaReadResponseDTO{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cpaext.QuotaReadResponseDTO{}, fmt.Errorf("quota-read HTTP %d", resp.StatusCode)
	}
	var dto cpaext.QuotaReadResponseDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		return cpaext.QuotaReadResponseDTO{}, fmt.Errorf("decode quota-read: %w", err)
	}

	// 支持异步 202 轮询。
	for attempt := 0; attempt < s.quotaPollMax && isAsyncPendingStatus(dto.Status) && dto.JobID != ""; attempt++ {
		if err := s.sleep(ctx, s.quotaPollInterval); err != nil {
			return cpaext.QuotaReadResponseDTO{}, err
		}
		pollResp, pollErr := s.authority.Do(ctx, cpaext.ManagementRequest{
			Method:  http.MethodGet,
			Path:    cpaQuotaReadPath + "/" + url.PathEscape(dto.JobID),
			Headers: headers,
		})
		if pollErr != nil {
			return cpaext.QuotaReadResponseDTO{}, pollErr
		}
		if pollResp.StatusCode < 200 || pollResp.StatusCode >= 300 {
			return cpaext.QuotaReadResponseDTO{}, fmt.Errorf("quota-read poll HTTP %d", pollResp.StatusCode)
		}
		if err := json.Unmarshal(pollResp.Body, &dto); err != nil {
			return cpaext.QuotaReadResponseDTO{}, fmt.Errorf("decode quota-read poll: %w", err)
		}
	}

	if dto.InnerHTTPStatus >= 400 || dto.ErrorCode != "" || strings.EqualFold(dto.Status, "error") || strings.EqualFold(dto.Status, "failed") {
		return dto, fmt.Errorf("codex quota-read failed (status=%q inner=%d code=%q)", dto.Status, dto.InnerHTTPStatus, dto.ErrorCode)
	}
	if isAsyncPendingStatus(dto.Status) {
		return dto, errors.New("codex quota-read poll timed out")
	}
	return dto, nil
}

func (s *Service) dispatchAndPollDiagnosticRun(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	req cpaext.DiagnosticRunRequestDTO,
	onPending func(cpaext.DiagnosticRunResponseDTO),
) (cpaext.DiagnosticRunResponseDTO, bool, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return cpaext.DiagnosticRunResponseDTO{}, false, err
	}
	headers := make(http.Header)
	headers.Set(cpaext.HeaderGuard, cpaext.HeaderGuardStrict)
	if snap.ServerID != "" {
		headers.Set(cpaext.HeaderServerID, snap.ServerID)
	}
	if snap.BootID != "" {
		headers.Set(cpaext.HeaderBootID, snap.BootID)
	}
	resp, err := cpaext.DoGuardedWrite(ctx, s.authority, cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionProbeAuto,
		RequiredCapabilities:    []string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1},
		InstallationID:          snap.InstallationID,
		ConnectionID:            snap.ConnectionID,
		ExpectedServerID:        snap.ServerID,
		ExpectedBootID:          snap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(snap.ConnectionEpoch),
		RequirePersisted:        true,
		StrictGuard:             true,
	}, cpaext.ManagementRequest{
		Method:  http.MethodPost,
		Path:    cpaDiagnosticRunsPath,
		Headers: headers,
		Body:    body,
	})
	if err != nil {
		if cpaext.IsWritePolicyError(err) || errors.Is(err, cpaext.ErrGenerationMismatch) ||
			errors.Is(err, cpaext.ErrExternalEpochReadFail) || errors.Is(err, cpaext.ErrRequiredCapability) ||
			errors.Is(err, cpaext.ErrMissingPrecondition) {
			return cpaext.DiagnosticRunResponseDTO{
				RunID:        req.RunID,
				StepID:       req.StepID,
				Status:       cpaext.DiagnosticStatusFailed,
				ErrorCode:    "write_guard_blocked",
				ErrorMessage: sanitizeActivationErrMessage(err),
			}, false, nil
		}
		return cpaext.DiagnosticRunResponseDTO{}, true, err
	}
	if resp.StatusCode >= 500 {
		return cpaext.DiagnosticRunResponseDTO{}, true, fmt.Errorf("diagnostic-runs HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errDTO cpaext.DiagnosticRunResponseDTO
		if uErr := json.Unmarshal(resp.Body, &errDTO); uErr == nil && errDTO.Status != "" {
			errDTO.ErrorMessage = sanitizeActivationDiagMessage(errDTO.ErrorCode, errDTO.ErrorMessage)
			return errDTO, false, nil
		}
		return cpaext.DiagnosticRunResponseDTO{
			RunID:        req.RunID,
			StepID:       req.StepID,
			Status:       cpaext.DiagnosticStatusFailed,
			ErrorCode:    fmt.Sprintf("http_%d", resp.StatusCode),
			ErrorMessage: fmt.Sprintf("diagnostic-runs HTTP %d", resp.StatusCode),
		}, false, nil
	}

	var dto cpaext.DiagnosticRunResponseDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		return cpaext.DiagnosticRunResponseDTO{}, true, fmt.Errorf("decode diagnostic-runs: %w", err)
	}
	if resp.StatusCode == http.StatusAccepted && dto.Status == "" {
		dto.Status = cpaext.DiagnosticStatusPending
	}
	if isAsyncPendingStatus(dto.Status) && onPending != nil {
		onPending(dto)
	}

	pollID := firstNonEmpty(dto.ID, dto.RunID, req.RunID)
	for attempt := 0; attempt < s.diagPollMax && isAsyncPendingStatus(dto.Status); attempt++ {
		if err := s.sleep(ctx, s.diagPollInterval); err != nil {
			return dto, true, err
		}
		polled, code, pollErr := s.getDiagnosticRun(ctx, snap, pollID)
		if pollErr != nil || code >= 500 {
			return dto, true, pollErr
		}
		if code >= 200 && code < 300 {
			dto = polled
		} else {
			return dto, true, fmt.Errorf("poll diagnostic-runs HTTP %d", code)
		}
	}
	if isAsyncPendingStatus(dto.Status) {
		return dto, true, errors.New("diagnostic run poll timed out")
	}
	return dto, false, nil
}

func (s *Service) getDiagnosticRun(ctx context.Context, snap cpaext.AuthoritySnapshot, runOrDiagID string) (cpaext.DiagnosticRunResponseDTO, int, error) {
	headers := make(http.Header)
	headers.Set(cpaext.HeaderGuard, cpaext.HeaderGuardStrict)
	if snap.ServerID != "" {
		headers.Set(cpaext.HeaderServerID, snap.ServerID)
	}
	if snap.BootID != "" {
		headers.Set(cpaext.HeaderBootID, snap.BootID)
	}
	resp, err := s.authority.Do(ctx, cpaext.ManagementRequest{
		Method:  http.MethodGet,
		Path:    cpaDiagnosticRunsPath + "/" + url.PathEscape(runOrDiagID),
		Headers: headers,
	})
	if err != nil {
		return cpaext.DiagnosticRunResponseDTO{}, 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cpaext.DiagnosticRunResponseDTO{}, resp.StatusCode, fmt.Errorf("get diagnostic run HTTP %d", resp.StatusCode)
	}
	var dto cpaext.DiagnosticRunResponseDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		return cpaext.DiagnosticRunResponseDTO{}, resp.StatusCode, err
	}
	return dto, resp.StatusCode, nil
}

func sanitizeActivationErrMessage(err error) string {
	if err == nil {
		return ""
	}
	var msErr *cpaext.ManagementStatusError
	if errors.As(err, &msErr) {
		return fmt.Sprintf("cpa_http_%d", msErr.StatusCode)
	}
	msg := strings.TrimSpace(err.Error())
	if len(msg) > 120 {
		msg = msg[:120]
	}
	return msg
}

func sanitizeActivationDiagMessage(code, raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	if c := strings.TrimSpace(code); c != "" {
		return c
	}
	return "diagnostic_error"
}

// --- Quota Metric 解析辅助 ---

type parsedCodexQuota struct {
	PlanType     string
	WorkspaceID  string
	AccountEmail string
	FiveHour     *cpaext.QuotaMetricDTO
	Weekly       *cpaext.QuotaMetricDTO
}

func parseCodexQuotaRead(resp cpaext.QuotaReadResponseDTO, policy codexcontract.AccountPolicy) parsedCodexQuota {
	out := parsedCodexQuota{
		PlanType:    strings.ToLower(strings.TrimSpace(policy.PlanType)),
		WorkspaceID: strings.TrimSpace(policy.WorkspaceID),
	}
	if resp.Metadata != nil {
		if pt := metaString(resp.Metadata, "plan_type", "planType"); pt != "" {
			out.PlanType = strings.ToLower(pt)
		}
		if ws := metaString(resp.Metadata, "workspace_id", "workspaceId", "chatgpt_account_id", "account_id"); ws != "" {
			out.WorkspaceID = ws
		}
		if em := metaString(resp.Metadata, "email", "account_email", "account"); em != "" {
			out.AccountEmail = em
		}
	}

	for i := range resp.Metrics {
		m := resp.Metrics[i]
		if m.Kind != "" && !strings.EqualFold(m.Kind, "window") {
			continue
		}
		if !isMainCodexMetricScope(m.ModelScope, m.Key) {
			continue
		}
		if out.FiveHour == nil && isCodexFiveHourMetric(m) {
			cp := m
			out.FiveHour = &cp
			continue
		}
		if out.Weekly == nil && isCodexWeeklyMetric(m) {
			cp := m
			out.Weekly = &cp
			continue
		}
	}
	return out
}

func isMainCodexMetricScope(modelScope, key string) bool {
	s := strings.ToLower(strings.TrimSpace(modelScope))
	k := strings.ToLower(strings.TrimSpace(key))
	for _, blocked := range []string{"spark", "code_review", "code-review"} {
		if strings.Contains(s, blocked) || strings.Contains(k, blocked) {
			return false
		}
	}
	return s == "" || s == "all" || s == "__all__" || s == "main" || s == "codex_main" || s == "primary" || s == "codex"
}

func isCodexFiveHourMetric(m cpaext.QuotaMetricDTO) bool {
	p := strings.ToLower(strings.TrimSpace(m.Period))
	switch p {
	case "5h", "5hr", "five_hour", "five-hour", "18000", "18000s":
		return true
	}
	k := strings.ToLower(strings.TrimSpace(m.Key))
	return k == "5h" || k == "five-hour" || k == "five_hour" || k == "primary" ||
		strings.HasSuffix(k, ".5h") || strings.Contains(k, "five_hour") || strings.Contains(k, "five-hour")
}

func isCodexWeeklyMetric(m cpaext.QuotaMetricDTO) bool {
	p := strings.ToLower(strings.TrimSpace(m.Period))
	switch p {
	case "7d", "week", "weekly", "604800", "604800s":
		return true
	}
	k := strings.ToLower(strings.TrimSpace(m.Key))
	return k == "7d" || k == "weekly" || k == "secondary" ||
		strings.HasSuffix(k, ".7d") || strings.Contains(k, "weekly")
}

// --- Authority & Helper Functions ---

func (s *Service) resolveReadServerID(ctx context.Context) (serverID string, unsupported bool, err error) {
	if s.authority == nil {
		return s.serverIDFallback, false, nil
	}
	snap, err := s.authority.Snapshot(ctx)
	if err != nil {
		if s.serverIDFallback != "" {
			return s.serverIDFallback, false, nil
		}
		return "", false, err
	}
	if !snap.Supported && snap.ReadOnlyReason == cpaext.ReasonExtensionsUnsupported {
		return "", true, nil
	}
	if snap.ServerID != "" {
		return snap.ServerID, false, nil
	}
	return s.serverIDFallback, false, nil
}

func mapActivationGuardError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, cpaext.ErrWriteFrozen) {
		return ErrWriteFrozen
	}
	if errors.Is(err, cpaext.ErrWriteModeObserve) {
		return readOnlyAuthorityError(cpaext.ReasonWriteModeObserve)
	}
	if errors.Is(err, cpaext.ErrActionNotEnabled) {
		return readOnlyAuthorityError(cpaext.ReasonActionNotEnabled)
	}
	if errors.Is(err, cpaext.ErrIdentityNotPersisted) {
		return readOnlyAuthorityError(cpaext.ReasonIdentityNotPersisted)
	}
	if errors.Is(err, cpaext.ErrRequiredCapability) {
		return readOnlyAuthorityError(cpaext.ReasonExtensionsUnsupported)
	}
	if errors.Is(err, cpaext.ErrGenerationMismatch) {
		return &httpStatusError{status: http.StatusConflict, msg: err.Error()}
	}
	return readOnlyAuthorityError(err.Error())
}

func (s *Service) requireWritableAuthority(ctx context.Context) (cpaext.AuthoritySnapshot, error) {
	if middleware.IsProcessStartupWriteFreezeActive() || middleware.IsProcessTrialHoldActive() {
		return cpaext.AuthoritySnapshot{}, ErrWriteFrozen
	}
	if s.authority == nil {
		return cpaext.AuthoritySnapshot{}, cpaext.ErrAuthorityNotConfigured
	}
	snap, err := s.authority.Snapshot(ctx)
	if err != nil {
		return cpaext.AuthoritySnapshot{}, err
	}
	if !snap.Writable {
		return snap, readOnlyAuthorityError(snap.ReadOnlyReason)
	}
	if snap.ServerID == "" {
		return snap, cpaext.ErrIdentityNotPersisted
	}
	return snap, nil
}

func (s *Service) countEligibleAccounts(ctx context.Context, allowedPlans []string) int {
	if len(allowedPlans) == 0 {
		allowedPlans = []string{"plus"}
	}
	serverID, unsupported, err := s.resolveReadServerID(ctx)
	if err != nil || unsupported {
		return 0
	}
	policyMap := map[string]codexcontract.AccountPolicy{}
	if s.store != nil {
		if policies, th, pErr := s.store.ListAccountPolicies(ctx, serverID); pErr == nil && !th {
			for _, p := range policies {
				policyMap[p.AccountID] = p
			}
		}
	}
	targets, err := s.fetchCodexAuthTargets(ctx)
	if err != nil || len(targets) == 0 {
		count := 0
		for _, p := range policyMap {
			if strings.EqualFold(p.Mode, codexcontract.AccountPolicyDisabled) {
				continue
			}
			if p.PlanType == "" || isPlanTypeAllowed(p.PlanType, allowedPlans) {
				count++
			}
		}
		return count
	}
	count := 0
	for _, t := range targets {
		if t.Disabled || !t.Available {
			continue
		}
		p := policyMap[t.TargetID]
		if strings.EqualFold(p.Mode, codexcontract.AccountPolicyDisabled) {
			continue
		}
		if p.PlanType != "" && !isPlanTypeAllowed(p.PlanType, allowedPlans) {
			continue
		}
		count++
	}
	return count
}

func normalizeActivationSettings(in codexcontract.ActivationSettings, serverID string) codexcontract.ActivationSettings {
	def := DefaultActivationSettings(serverID)
	out := in
	if strings.TrimSpace(out.ServerID) == "" {
		out.ServerID = serverID
	}
	if len(out.AllowedPlanTypes) == 0 {
		out.AllowedPlanTypes = def.AllowedPlanTypes
	} else {
		cleaned := make([]string, 0, len(out.AllowedPlanTypes))
		seen := make(map[string]struct{}, len(out.AllowedPlanTypes))
		for _, p := range out.AllowedPlanTypes {
			norm := strings.ToLower(strings.TrimSpace(p))
			if norm == "" {
				continue
			}
			if _, ok := seen[norm]; ok {
				continue
			}
			seen[norm] = struct{}{}
			cleaned = append(cleaned, norm)
		}
		if len(cleaned) == 0 {
			cleaned = def.AllowedPlanTypes
		}
		out.AllowedPlanTypes = cleaned
	}
	if strings.TrimSpace(out.DefaultScheduleMode) == "" {
		out.DefaultScheduleMode = def.DefaultScheduleMode
	}
	if strings.TrimSpace(out.DefaultScheduleConfig.Timezone) == "" {
		out.DefaultScheduleConfig.Timezone = def.DefaultScheduleConfig.Timezone
	}
	if out.DefaultDailyBudget <= 0 {
		out.DefaultDailyBudget = def.DefaultDailyBudget
	}
	if out.WeeklyUsageCeilingPercent <= 0 || out.WeeklyUsageCeilingPercent > 100 {
		out.WeeklyUsageCeilingPercent = def.WeeklyUsageCeilingPercent
	}
	if strings.TrimSpace(out.Model) == "" {
		out.Model = def.Model
	}
	if strings.TrimSpace(out.ReasoningEffort) == "" {
		out.ReasoningEffort = def.ReasoningEffort
	}
	if out.PostResetDelaySec <= 0 {
		out.PostResetDelaySec = def.PostResetDelaySec
	}
	if out.DefaultScheduleConfig.PostResetDelayS <= 0 {
		out.DefaultScheduleConfig.PostResetDelayS = out.PostResetDelaySec
	}
	return out
}

func isPlanTypeAllowed(planType string, allowed []string) bool {
	norm := strings.ToLower(strings.TrimSpace(planType))
	if norm == "" {
		return false
	}
	for _, item := range allowed {
		if strings.EqualFold(strings.TrimSpace(item), norm) {
			return true
		}
	}
	return false
}

func isAsyncPendingStatus(status string) bool {
	st := strings.ToLower(strings.TrimSpace(status))
	return st == cpaext.DiagnosticStatusPending || st == cpaext.DiagnosticStatusRunning || st == "queued"
}

func defaultContextSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func detachedPersistContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent != nil && parent.Err() == nil {
		return context.WithTimeout(parent, 5*time.Second)
	}
	return context.WithTimeout(context.Background(), 5*time.Second)
}

func metaString(meta map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := meta[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func loadLocationOrUTC(tz string) *time.Location {
	if strings.TrimSpace(tz) == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(strings.TrimSpace(tz))
	if err != nil {
		return time.UTC
	}
	return loc
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func int64Val(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func int64ValDefault(p *int64, def int64) int64 {
	if p == nil {
		return def
	}
	return *p
}

func float64Val(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneValidPercent(p *float64) *float64 {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) || *p < 0 || *p > 100 {
		return nil
	}
	v := *p
	return &v
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func newID(prefix string) string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return prefix + "_" + hex.EncodeToString(buf[:])
}
