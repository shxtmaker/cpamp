package codexprobe

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
)

// 编译期接口契约校验：确保 Service 实现 codexcontract.ProbeService，且 Wave 1 组件可直接注入。
var (
	_ codexcontract.ProbeService = (*Service)(nil)
	_ LeaseOutbox                = (*providerquota.LeaseOutboxWorker)(nil)
	_ LeaseSlotReader            = (*extquota.Repository)(nil)
)

const (
	defaultCoverageSyncInterval = 60 * time.Second
	defaultScheduleTick         = 30 * time.Second
	defaultPollInterval         = 150 * time.Millisecond
	defaultPollMaxAttempts      = 40
	defaultPassiveRecheckTO     = 30 * time.Second
)

// Service 实现 GPT 降智主动双探针引擎、被动异常自动复核、质量确认门禁、
// Wave 1 Lease Outbox 联动处置与后台覆盖率窗口同步。
type Service struct {
	authority  cpaext.GatewayExtensionAuthority
	store      codexcontract.Store
	outbox     LeaseOutbox
	slotReader LeaseSlotReader

	nowFunc          func() time.Time
	sleep            func(ctx context.Context, d time.Duration) error
	coverageInterval time.Duration
	scheduleTick     time.Duration
	pollInterval     time.Duration
	pollMaxAttempts  int

	mu              sync.Mutex
	leaseMu         sync.Mutex // 串行化降智租约下发与撤销，防止同组并发绕过 R06 替代检查。
	lastServerID    string
	recheckInFlight map[string]bool
	lastScheduledAt map[string]int64
	runCtx          context.Context
	runCancel       context.CancelFunc
	started         bool
	stopped         bool

	wg     sync.WaitGroup
	stopCh chan struct{}
}

// New 创建 GPT 降智主动双探针服务实例。
func New(
	authority cpaext.GatewayExtensionAuthority,
	store codexcontract.Store,
	outbox LeaseOutbox,
	opts Options,
) *Service {
	nowFn := opts.NowFunc
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	sleepFn := opts.Sleep
	covInt := opts.CoverageSyncInterval
	if covInt <= 0 {
		covInt = defaultCoverageSyncInterval
	}
	schedTick := opts.ScheduleTick
	if schedTick <= 0 {
		schedTick = defaultScheduleTick
	}
	pollInt := opts.DiagnosticPollInterval
	if pollInt <= 0 {
		pollInt = defaultPollInterval
	}
	pollMax := opts.DiagnosticPollMaxAttempts
	if pollMax <= 0 {
		pollMax = defaultPollMaxAttempts
	}

	slotReader := opts.SlotReader
	if slotReader == nil {
		if sr, ok := outbox.(LeaseSlotReader); ok {
			slotReader = sr
		}
	}

	return &Service{
		authority:        authority,
		store:            store,
		outbox:           outbox,
		slotReader:       slotReader,
		nowFunc:          nowFn,
		sleep:            sleepFn,
		coverageInterval: covInt,
		scheduleTick:     schedTick,
		pollInterval:     pollInt,
		pollMaxAttempts:  pollMax,
		recheckInFlight:  make(map[string]bool),
		lastScheduledAt:  make(map[string]int64),
		stopCh:           make(chan struct{}),
	}
}

// Start 启动后台覆盖率窗口同步与可选定时主动巡检循环。
// 在 60s Trial Hold 写冻结或 Wave 2 表未就绪期间自动挂起，不执行任何写入或主动探测。
func (s *Service) Start(ctx context.Context) {
	if s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.stopped || s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	if s.runCtx == nil {
		s.runCtx, s.runCancel = context.WithCancel(ctx)
	}
	bgCtx := s.runCtx
	s.wg.Add(2)
	s.mu.Unlock()

	// 覆盖率窗口同步循环。
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(s.coverageInterval)
		defer ticker.Stop()
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-s.stopCh:
				return
			case <-ticker.C:
				if !s.canRunBackgroundMutation(bgCtx) {
					continue
				}
				done, blocked := middleware.BeginBackgroundMutation()
				if blocked {
					continue
				}
				_ = s.SyncCoverageOnce(bgCtx)
				done()
			}
		}
	}()

	// 定时主动探测循环（仅在管理员显式启用 ScheduledEnabled 时生效）。
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(s.scheduleTick)
		defer ticker.Stop()
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-s.stopCh:
				return
			case <-ticker.C:
				if !s.canRunBackgroundMutation(bgCtx) {
					continue
				}
				done, blocked := middleware.BeginBackgroundMutation()
				if blocked {
					continue
				}
				s.runScheduledCycle(bgCtx)
				done()
			}
		}
	}()
}

// Stop 优雅停止全部后台覆盖率同步、定时巡检及在途被动复核任务。
func (s *Service) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	var cancel context.CancelFunc
	if !s.stopped {
		s.stopped = true
		close(s.stopCh)
		cancel = s.runCancel
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

// GetPolicy 读取当前服务器的降智检测与处置策略；Trial Hold 表未建时优雅返回默认策略与 trial_hold_uninitialized。
func (s *Service) GetPolicy(ctx context.Context) (string, codexcontract.ProbePolicyConfig, error) {
	serverID := s.resolveServerIDForRead(ctx)
	fallback := DefaultProbePolicy(serverID)
	if s == nil || s.store == nil {
		return cpaext.TrialHoldUninitializedStatus, fallback, nil
	}
	policy, trialHold, err := s.store.GetProbePolicy(ctx, serverID)
	if err != nil {
		return "", fallback, err
	}
	if trialHold {
		return cpaext.TrialHoldUninitializedStatus, fallback, nil
	}
	if policy.Action == "" && policy.DefaultModel == "" && policy.HourlyBudgetPerTarget == 0 {
		policy = fallback
	} else {
		_ = NormalizeAndValidatePolicy(&policy, serverID)
	}
	return "ok", policy, nil
}

// SavePolicy 校验并持久化降智检测策略；当动作从自动处置降级为 alert_only 时安全封存旧降智租约。
func (s *Service) SavePolicy(ctx context.Context, policy codexcontract.ProbePolicyConfig, actorSession string) (codexcontract.ProbePolicyConfig, error) {
	if err := s.guardMutation(ctx); err != nil {
		return codexcontract.ProbePolicyConfig{}, err
	}
	if s.store == nil {
		return codexcontract.ProbePolicyConfig{}, ErrTrialHoldUninitialized
	}
	authSnap, err := s.snapshotAuthorityOrDefault(ctx)
	if err != nil && !errors.Is(err, cpaext.ErrAuthorityNotConfigured) {
		return codexcontract.ProbePolicyConfig{}, err
	}
	serverID := firstNonEmpty(policy.ServerID, authSnap.ServerID, s.resolveServerIDForRead(ctx), "local")
	if err := NormalizeAndValidatePolicy(&policy, serverID); err != nil {
		return codexcontract.ProbePolicyConfig{}, err
	}

	prev, trialHold, err := s.store.GetProbePolicy(ctx, serverID)
	if err != nil {
		return codexcontract.ProbePolicyConfig{}, err
	}
	if trialHold {
		return codexcontract.ProbePolicyConfig{}, ErrTrialHoldUninitialized
	}

	nowMS := s.nowFunc().UTC().UnixMilli()
	policy.ServerID = serverID
	if prev.PolicyRev > policy.PolicyRev {
		policy.PolicyRev = prev.PolicyRev
	}
	policy.PolicyRev++
	policy.UpdatedAtMS = nowMS

	if err := s.store.SaveProbePolicy(ctx, policy); err != nil {
		return codexcontract.ProbePolicyConfig{}, err
	}

	// 若动作从 deprioritize/cooldown_switch 切回 alert_only，则封存并撤销 codex_degradation 租约。
	if fencer, ok := s.outbox.(leaseFencer); ok {
		prevAutomated := prev.Action == codexcontract.ProbeActionDeprioritize || prev.Action == codexcontract.ProbeActionCooldownSwitch
		nextAutomated := policy.Action == codexcontract.ProbeActionDeprioritize || policy.Action == codexcontract.ProbeActionCooldownSwitch
		if prevAutomated && !nextAutomated {
			_, _ = fencer.FenceAndDisable(ctx, authSnap, providerquota.FenceRequest{
				InstallationID: authSnap.InstallationID,
				ConnectionID:   authSnap.ConnectionID,
				Source:         LeaseSourceCodexDegradation,
				Reason:         "codex_probe_policy_switched_to_alert_only",
			})
		} else if nextAutomated {
			fencer.UnfenceScope(LeaseSourceCodexDegradation, "", "")
		}
	}

	detailBytes, _ := json.Marshal(map[string]any{
		"action":                   policy.Action,
		"auto_recheck_on_passive":  policy.AutoRecheckOnPassive,
		"scheduled_enabled":        policy.ScheduledEnabled,
		"hourly_budget_per_target": policy.HourlyBudgetPerTarget,
		"lease_duration_sec":       policy.LeaseDurationSec,
		"policy_rev":               policy.PolicyRev,
	})
	_ = s.store.InsertAuditEvent(ctx, codexcontract.AuditEventRecord{
		EventID:      newID("audit"),
		ServerID:     serverID,
		Category:     "codex_probe",
		Action:       "save_policy",
		ActorSession: strings.TrimSpace(actorSession),
		DetailJSON:   string(detailBytes),
		CreatedAtMS:  nowMS,
	})

	return policy, nil
}

// PreviewBudget 计算单测或批量探针的每目标小时预算剩余、音频能力及预估步骤/Token 消耗。
func (s *Service) PreviewBudget(ctx context.Context, req codexcontract.ProbeBudgetPreviewRequest) (codexcontract.ProbeBudgetPreviewResponse, error) {
	now := s.nowFunc().UTC()
	hourBucket := formatHourBucket(now)
	serverID := s.resolveServerIDForRead(ctx)

	policyStatus, policy, err := s.GetPolicy(ctx)
	if err != nil {
		return codexcontract.ProbeBudgetPreviewResponse{}, err
	}
	trialHold := policyStatus == cpaext.TrialHoldUninitializedStatus

	var routingTargets []cpaext.RoutingTargetDTO
	if !trialHold && s.authority != nil {
		routingTargets, _ = s.fetchRoutingTargets(ctx)
	}

	resp := codexcontract.ProbeBudgetPreviewResponse{
		PreviewID: newID("prv"),
		Targets:   make([]codexcontract.ProbeBudgetPreviewTarget, 0, len(req.Targets)),
	}

	for _, rawTarget := range req.Targets {
		t := rawTarget
		if err := ValidateTargetSpec(&t); err != nil {
			resp.BlockedCount++
			resp.Targets = append(resp.Targets, codexcontract.ProbeBudgetPreviewTarget{
				TargetKind:    t.TargetKind,
				TargetID:      t.TargetID,
				Model:         firstNonEmpty(t.Model, policy.DefaultModel, DefaultProbeModel),
				HourlyLimit:   policy.HourlyBudgetPerTarget,
				CanRun:        false,
				BlockedReason: err.Error(),
			})
			continue
		}

		model := firstNonEmpty(t.Model, policy.DefaultModel, DefaultProbeModel)
		audioCapable := ResolveAudioCapability(t, model, policy, routingTargets)
		estSteps := 1
		estTokens := int64(EstimatedTextProbeTokens)
		if audioCapable {
			estSteps = 2
			estTokens += EstimatedAudioProbeTokens
		}

		hourlyLimit := policy.HourlyBudgetPerTarget
		if hourlyLimit <= 0 {
			hourlyLimit = DefaultHourlyBudgetPerTarget
		}

		if trialHold || s.store == nil {
			resp.BlockedCount++
			resp.Targets = append(resp.Targets, codexcontract.ProbeBudgetPreviewTarget{
				TargetKind:      t.TargetKind,
				TargetID:        t.TargetID,
				Model:           model,
				AudioCapable:    audioCapable,
				HourlyUsed:      0,
				HourlyLimit:     hourlyLimit,
				CanRun:          false,
				BlockedReason:   cpaext.TrialHoldUninitializedStatus,
				EstimatedSteps:  estSteps,
				EstimatedTokens: estTokens,
			})
			continue
		}

		textBudget, thText, err := s.store.GetTaskBudget(ctx, serverID, TaskKindProbeText, t.TargetID, hourBucket)
		if err != nil {
			return codexcontract.ProbeBudgetPreviewResponse{}, err
		}
		used := textBudget.UsedCount
		if audioCapable && !thText {
			if audioBudget, thAudio, aErr := s.store.GetTaskBudget(ctx, serverID, TaskKindProbeAudio, t.TargetID, hourBucket); aErr == nil && !thAudio {
				if audioBudget.UsedCount > used {
					used = audioBudget.UsedCount
				}
			}
		}

		canRun := used < hourlyLimit
		blockedReason := ""
		if !canRun {
			blockedReason = "hourly_budget_exhausted"
		}
		if canRun {
			resp.EligibleCount++
			resp.TotalEstimatedSteps += estSteps
			resp.TotalEstimatedTokens += estTokens
		} else {
			resp.BlockedCount++
		}
		resp.Targets = append(resp.Targets, codexcontract.ProbeBudgetPreviewTarget{
			TargetKind:      t.TargetKind,
			TargetID:        t.TargetID,
			Model:           model,
			AudioCapable:    audioCapable,
			HourlyUsed:      used,
			HourlyLimit:     hourlyLimit,
			CanRun:          canRun,
			BlockedReason:   blockedReason,
			EstimatedSteps:  estSteps,
			EstimatedTokens: estTokens,
		})
	}

	return resp, nil
}

// RunSingleProbe 执行单目标能力感知双探针、评估质量确认门禁并按策略联动 Wave 1 Lease Outbox。
func (s *Service) RunSingleProbe(ctx context.Context, req codexcontract.ProbeTriggerRequest, actorSession string) (codexcontract.ProbeRunRecord, error) {
	if err := s.guardMutation(ctx); err != nil {
		return codexcontract.ProbeRunRecord{}, err
	}
	if s.store == nil {
		return codexcontract.ProbeRunRecord{}, ErrTrialHoldUninitialized
	}
	if s.authority == nil {
		return codexcontract.ProbeRunRecord{}, cpaext.ErrAuthorityNotConfigured
	}

	target := req.Target
	if err := ValidateTargetSpec(&target); err != nil {
		return codexcontract.ProbeRunRecord{}, err
	}

	beforeSnap, err := s.authority.Snapshot(ctx)
	if err != nil {
		return codexcontract.ProbeRunRecord{}, err
	}
	if !beforeSnap.Writable || !beforeSnap.IdentityPersisted || beforeSnap.ServerID == "" {
		return codexcontract.ProbeRunRecord{}, &WriteNotAllowedError{
			Reason: firstNonEmpty(beforeSnap.ReadOnlyReason, cpaext.ReasonIdentityNotPersisted),
		}
	}
	probeCaps := []string{cpaext.CapDiagnosticRunV1, cpaext.CapDiagnosticBindingV1}
	if policyStatus, pol, pErr := s.GetPolicy(ctx); pErr == nil && policyStatus != cpaext.TrialHoldUninitializedStatus {
		if pol.Action == codexcontract.ProbeActionDeprioritize || pol.Action == codexcontract.ProbeActionCooldownSwitch {
			probeCaps = append(probeCaps, cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1)
		}
	}
	probeGuardSpec := cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionProbeAuto,
		RequiredCapabilities:    probeCaps,
		InstallationID:          beforeSnap.InstallationID,
		ConnectionID:            beforeSnap.ConnectionID,
		ExpectedServerID:        beforeSnap.ServerID,
		ExpectedBootID:          beforeSnap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(beforeSnap.ConnectionEpoch),
		RequirePersisted:        true,
	}
	if _, guardErr := cpaext.GuardWrite(ctx, s.authority, probeGuardSpec); guardErr != nil {
		return codexcontract.ProbeRunRecord{}, mapWriteGuardError(guardErr)
	}
	serverID := beforeSnap.ServerID
	s.rememberServerID(serverID)

	policyStatus, policy, err := s.GetPolicy(ctx)
	if err != nil {
		return codexcontract.ProbeRunRecord{}, err
	}
	if policyStatus == cpaext.TrialHoldUninitializedStatus {
		return codexcontract.ProbeRunRecord{}, ErrTrialHoldUninitialized
	}

	// Strictly validate target uniqueness and live binding_rev BEFORE consuming budget.
	routingTargets, liveTarget, err := s.validateLiveTarget(ctx, target)
	if err != nil {
		return codexcontract.ProbeRunRecord{}, err
	}
	target.BindingRev = strings.TrimSpace(liveTarget.BindingRev)
	if target.DisplayName == "" {
		target.DisplayName = strings.TrimSpace(liveTarget.DisplayName)
	}

	model := firstNonEmpty(target.Model, policy.DefaultModel, DefaultProbeModel)
	audioCapable := ResolveAudioCapability(target, model, policy, routingTargets)
	triggerSource := firstNonEmpty(req.TriggerSource, "manual")

	// If a pending/running probe run already exists for the exact same identity & model,
	// resume polling its original remote ID instead of consuming duplicate budget (V24).
	if existingPending := s.findResumablePendingRun(ctx, serverID, beforeSnap.BootID, target.TargetKind, target.TargetID, target.BindingRev, model); existingPending != nil {
		return s.resumePendingRun(ctx, beforeSnap, policy, *existingPending, actorSession)
	}

	now := s.nowFunc().UTC()
	nowMS := now.UnixMilli()
	hourBucket := formatHourBucket(now)
	hourlyLimit := policy.HourlyBudgetPerTarget
	if hourlyLimit <= 0 {
		hourlyLimit = DefaultHourlyBudgetPerTarget
	}

	// 步骤 1 预算独立预占（文本探针）。
	claimedText, _, err := s.store.ReserveTaskBudget(ctx, serverID, TaskKindProbeText, target.TargetID, hourBucket, hourlyLimit, nowMS)
	if err != nil {
		return codexcontract.ProbeRunRecord{}, err
	}
	if !claimedText {
		return codexcontract.ProbeRunRecord{}, ErrBudgetExhausted
	}

	runID := newID("prb")
	run := codexcontract.ProbeRunRecord{
		RunID:           runID,
		ServerID:        serverID,
		BootID:          beforeSnap.BootID,
		TargetKind:      target.TargetKind,
		TargetID:        target.TargetID,
		BindingRev:      target.BindingRev,
		DisplayName:     target.DisplayName,
		Model:           model,
		TriggerSource:   triggerSource,
		Status:          RunStatusRunning,
		Verdict:         codexcontract.ProbeVerdictUnknown,
		AudioCapable:    audioCapable,
		AudioStepStatus: codexcontract.AudioStatusSkipped,
		StartedAtMS:     nowMS,
		UpdatedAtMS:     nowMS,
	}
	if err := s.store.UpsertProbeRun(ctx, run); err != nil {
		return codexcontract.ProbeRunRecord{}, err
	}

	detail := map[string]any{
		"trigger_source": triggerSource,
	}
	if strings.TrimSpace(req.PreviewID) != "" {
		detail["preview_id"] = strings.TrimSpace(req.PreviewID)
	}

	// --- 步骤 1：文本 top_p 探针 ---
	textStepStartMS := s.nowFunc().UTC().UnixMilli()
	textStep := codexcontract.TaskStepRecord{
		ServerID:        serverID,
		RunID:           runID,
		StepID:          "step-text",
		TaskKind:        TaskKindProbeText,
		TargetKind:      target.TargetKind,
		TargetID:        target.TargetID,
		BindingRev:      target.BindingRev,
		TemplateVersion: cpaext.DiagnosticTemplateCodexProbeTextV1,
		Status:          cpaext.DiagnosticStatusRunning,
		StartedAtMS:     textStepStartMS,
		UpdatedAtMS:     textStepStartMS,
	}
	_ = s.store.UpsertTaskStep(ctx, textStep)

	textResp, textErr := s.executeDiagnosticStep(ctx, beforeSnap, cpaext.DiagnosticRunRequestDTO{
		RunID:           runID,
		StepID:          "step-text",
		Kind:            cpaext.DiagnosticKindProbeText,
		TemplateVersion: cpaext.DiagnosticTemplateCodexProbeTextV1,
		TargetKind:      target.TargetKind,
		TargetID:        target.TargetID,
		BindingRev:      target.BindingRev,
		Model:           model,
		ReasoningEffort: "low",
		MaxOutputTokens: 16,
	}, func(pendingDTO cpaext.DiagnosticRunResponseDTO) {
		textStep.Status = firstNonEmpty(pendingDTO.Status, cpaext.DiagnosticStatusPending)
		textStep.UpdatedAtMS = s.nowFunc().UTC().UnixMilli()
		if b, mErr := json.Marshal(pendingDTO); mErr == nil {
			textStep.ResultJSON = string(b)
		}
		_ = s.store.UpsertTaskStep(ctx, textStep)
	})
	if textErr != nil && isAsyncPendingStatus(textResp.Status) && strings.TrimSpace(textResp.ID) != "" {
		// Preserve running state and original remote ID for restart/timeout resume (zero duplicate budget).
		textStep.Status = textResp.Status
		textStep.ErrorCode = "poll_interrupted"
		textStep.ErrorMessage = sanitizeErrMessage(textErr)
		textStep.UpdatedAtMS = s.nowFunc().UTC().UnixMilli()
		if b, mErr := json.Marshal(textResp); mErr == nil {
			textStep.ResultJSON = string(b)
		}
		_ = s.store.UpsertTaskStep(ctx, textStep)
		detail["pending_step"] = "step-text"
		detail["remote_diag_id"] = textResp.ID
		if detailBytes, mErr := json.Marshal(detail); mErr == nil {
			run.DetailJSON = string(detailBytes)
		}
		run.Status = RunStatusRunning
		run.UpdatedAtMS = textStep.UpdatedAtMS
		_ = s.store.UpsertProbeRun(ctx, run)
		return run, textErr
	}

	textEval := ClassifyTextStep(textResp, textErr)
	textEval.ErrorMsg = sanitizeDiagnosticErrorMsg(textEval.ErrorCode, textEval.ErrorMsg)
	textStepEndMS := s.nowFunc().UTC().UnixMilli()

	textDriftReason := diagnosticIdentityDrift(run, textResp)
	identityDrift := textDriftReason != ""
	if identityDrift {
		detail["identity_drift"] = true
		detail["text_drift_reason"] = textDriftReason
		if textResp.BindingDrifted {
			detail["binding_drifted"] = true
		}
		if strings.TrimSpace(textResp.ObservedBindingRev) != "" {
			detail["observed_binding_rev"] = strings.TrimSpace(textResp.ObservedBindingRev)
		}
		run.TextStepStatus = firstNonEmpty(textResp.Status, TextStepStatusTransportOrAuth)
	} else {
		run.TextStepStatus = textEval.StepStatus
		run.TextTopP = textEval.TopP
		run.TextTopPOk = textEval.TopPOk
		mergeObservationMetadata(&run, textResp)
	}
	run.TextLatencyMS = textResp.LatencyMS
	if textResp.Usage != nil {
		run.TextInputTokens = textResp.Usage.InputTokens
		run.TextOutputTokens = textResp.Usage.OutputTokens
	}

	textStep.Status = run.TextStepStatus
	textStep.InnerHTTPStatus = textEval.HTTPStatus
	textStep.ErrorCode = textEval.ErrorCode
	textStep.ErrorMessage = textEval.ErrorMsg
	textStep.FinishedAtMS = textStepEndMS
	textStep.UpdatedAtMS = textStepEndMS
	if b, mErr := json.Marshal(textResp); mErr == nil {
		textStep.ResultJSON = string(b)
	}
	_ = s.store.UpsertTaskStep(ctx, textStep)
	if textEval.ErrorMsg != "" {
		detail["text_error"] = textEval.ErrorMsg
	}

	// --- 步骤 2：能力感知 0.5s 双音 WAV 音频探针 ---
	if !audioCapable {
		run.AudioStepStatus = codexcontract.AudioStatusSkipped
		detail["audio_skip_reason"] = "model_not_audio_capable"
	} else if identityDrift {
		run.AudioStepStatus = codexcontract.AudioStatusSkipped
		detail["audio_skip_reason"] = "text_step_" + textDriftReason
	} else if textEval.StepStatus == TextStepStatusTransportOrAuth || textEval.StepStatus == TextStepStatusYielded {
		run.AudioStepStatus = codexcontract.AudioStatusSkipped
		detail["audio_skip_reason"] = "text_step_" + textEval.StepStatus
	} else {
		// Re-verify connection generation, boot_id, binding_rev, and model between text and audio steps.
		if midReason := s.reverifyStepIdentity(ctx, beforeSnap, target, model, probeCaps); midReason != "" {
			identityDrift = true
			detail["identity_drift"] = true
			detail["audio_skip_reason"] = midReason
			run.AudioStepStatus = codexcontract.AudioStatusSkipped
		} else {
			audioStepStartMS := s.nowFunc().UTC().UnixMilli()
			claimedAudio, _, bErr := s.store.ReserveTaskBudget(ctx, serverID, TaskKindProbeAudio, target.TargetID, hourBucket, hourlyLimit, audioStepStartMS)
			if bErr != nil || !claimedAudio {
				run.AudioStepStatus = codexcontract.AudioStatusSkipped
				detail["audio_skip_reason"] = "audio_budget_exhausted"
			} else {
				audioStep := codexcontract.TaskStepRecord{
					ServerID:        serverID,
					RunID:           runID,
					StepID:          "step-audio",
					TaskKind:        TaskKindProbeAudio,
					TargetKind:      target.TargetKind,
					TargetID:        target.TargetID,
					BindingRev:      target.BindingRev,
					TemplateVersion: cpaext.DiagnosticTemplateCodexProbeAudioV1,
					Status:          cpaext.DiagnosticStatusRunning,
					StartedAtMS:     audioStepStartMS,
					UpdatedAtMS:     audioStepStartMS,
				}
				_ = s.store.UpsertTaskStep(ctx, audioStep)

				audioResp, audioErr := s.executeDiagnosticStep(ctx, beforeSnap, cpaext.DiagnosticRunRequestDTO{
					RunID:           runID,
					StepID:          "step-audio",
					Kind:            cpaext.DiagnosticKindProbeAudio,
					TemplateVersion: cpaext.DiagnosticTemplateCodexProbeAudioV1,
					TargetKind:      target.TargetKind,
					TargetID:        target.TargetID,
					BindingRev:      target.BindingRev,
					Model:           model,
					ReasoningEffort: "low",
					MaxOutputTokens: 16,
					AudioDataURI:    DualToneWAVDataURI(),
				}, func(pendingDTO cpaext.DiagnosticRunResponseDTO) {
					audioStep.Status = firstNonEmpty(pendingDTO.Status, cpaext.DiagnosticStatusPending)
					audioStep.UpdatedAtMS = s.nowFunc().UTC().UnixMilli()
					if b, mErr := json.Marshal(pendingDTO); mErr == nil {
						audioStep.ResultJSON = string(b)
					}
					_ = s.store.UpsertTaskStep(ctx, audioStep)
				})
				if audioErr != nil && isAsyncPendingStatus(audioResp.Status) && strings.TrimSpace(audioResp.ID) != "" {
					audioStep.Status = audioResp.Status
					audioStep.ErrorCode = "poll_interrupted"
					audioStep.ErrorMessage = sanitizeErrMessage(audioErr)
					audioStep.UpdatedAtMS = s.nowFunc().UTC().UnixMilli()
					if b, mErr := json.Marshal(audioResp); mErr == nil {
						audioStep.ResultJSON = string(b)
					}
					_ = s.store.UpsertTaskStep(ctx, audioStep)
					detail["pending_step"] = "step-audio"
					detail["remote_diag_id"] = audioResp.ID
					if detailBytes, mErr := json.Marshal(detail); mErr == nil {
						run.DetailJSON = string(detailBytes)
					}
					run.Status = RunStatusRunning
					run.UpdatedAtMS = audioStep.UpdatedAtMS
					_ = s.store.UpsertProbeRun(ctx, run)
					return run, audioErr
				}

				audioEval := ClassifyAudioStep(audioCapable, audioResp, audioErr)
				audioEval.ErrorMsg = sanitizeDiagnosticErrorMsg(audioEval.ErrorCode, audioEval.ErrorMsg)
				audioStepEndMS := s.nowFunc().UTC().UnixMilli()

				if audioDriftReason := diagnosticIdentityDrift(run, audioResp); audioDriftReason != "" {
					// Never merge evidence across mismatched identities!
					identityDrift = true
					detail["identity_drift"] = true
					detail["audio_drift_reason"] = audioDriftReason
					if audioResp.BindingDrifted {
						detail["binding_drifted"] = true
					}
					if strings.TrimSpace(audioResp.ObservedBindingRev) != "" {
						detail["observed_binding_rev"] = strings.TrimSpace(audioResp.ObservedBindingRev)
					}
					run.AudioStepStatus = codexcontract.AudioStatusSkipped
					audioStep.Status = firstNonEmpty(audioResp.Status, cpaext.DiagnosticStatusConflict)
				} else {
					run.AudioStepStatus = audioEval.StepStatus
					run.AudioReply = audioEval.Reply
					run.AudioHTTPStatus = audioEval.HTTPStatus
					mergeObservationMetadata(&run, audioResp)
					audioStep.Status = audioEval.StepStatus
				}
				run.AudioLatencyMS = audioResp.LatencyMS
				if audioResp.Usage != nil {
					run.AudioInputTokens = audioResp.Usage.InputTokens
					run.AudioOutputTokens = audioResp.Usage.OutputTokens
				}

				audioStep.InnerHTTPStatus = audioEval.HTTPStatus
				audioStep.ErrorCode = audioEval.ErrorCode
				audioStep.ErrorMessage = audioEval.ErrorMsg
				audioStep.FinishedAtMS = audioStepEndMS
				audioStep.UpdatedAtMS = audioStepEndMS
				if b, mErr := json.Marshal(audioResp); mErr == nil {
					audioStep.ResultJSON = string(b)
				}
				_ = s.store.UpsertTaskStep(ctx, audioStep)
				if audioEval.ErrorMsg != "" {
					detail["audio_error"] = audioEval.ErrorMsg
				}
			}
		}
	}

	return s.finalizeProbeRun(ctx, beforeSnap, policy, run, detail, identityDrift, actorSession)
}

// RunBatchProbe 串行执行多目标主动双探针（串行化保证同组多目标在 R06 替代路径检查下不竞态）。
func (s *Service) RunBatchProbe(ctx context.Context, req codexcontract.ProbeBatchTriggerRequest, actorSession string) ([]codexcontract.ProbeRunRecord, error) {
	if err := s.guardMutation(ctx); err != nil {
		return nil, err
	}
	if len(req.Targets) == 0 {
		return nil, fmt.Errorf("%w: at least one target is required", ErrInvalidRequest)
	}
	results := make([]codexcontract.ProbeRunRecord, 0, len(req.Targets))
	for _, target := range req.Targets {
		if ctx.Err() != nil {
			return results, ctx.Err()
		}
		run, err := s.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
			Target:        target,
			TriggerSource: firstNonEmpty(req.TriggerSource, "batch"),
			PreviewID:     req.PreviewID,
		}, actorSession)
		if err != nil {
			if errors.Is(err, ErrBudgetExhausted) {
				nowMS := s.nowFunc().UTC().UnixMilli()
				results = append(results, codexcontract.ProbeRunRecord{
					RunID:         newID("prb-skip"),
					ServerID:      s.resolveServerIDForRead(ctx),
					TargetKind:    strings.ToLower(strings.TrimSpace(target.TargetKind)),
					TargetID:      strings.TrimSpace(target.TargetID),
					BindingRev:    strings.TrimSpace(target.BindingRev),
					DisplayName:   strings.TrimSpace(target.DisplayName),
					Model:         firstNonEmpty(target.Model, DefaultProbeModel),
					TriggerSource: firstNonEmpty(req.TriggerSource, "batch"),
					Status:        RunStatusSkipped,
					Verdict:       codexcontract.ProbeVerdictUnknown,
					ActionTaken:   ActionTakenBudgetExhausted,
					DetailJSON:    `{"reason":"hourly_budget_exhausted"}`,
					StartedAtMS:   nowMS,
					FinishedAtMS:  nowMS,
					UpdatedAtMS:   nowMS,
				})
				continue
			}
			return results, err
		}
		results = append(results, run)
	}
	return results, nil
}

// ListRuns 只读列出主动探针运行历史；Trial Hold 未初始化时返回 trial_hold_uninitialized + 空切片。
func (s *Service) ListRuns(ctx context.Context, targetID string, limit int) (string, []codexcontract.ProbeRunRecord, error) {
	if s == nil || s.store == nil {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.ProbeRunRecord{}, nil
	}
	if limit <= 0 {
		limit = 50
	}
	serverID := s.resolveServerIDForRead(ctx)
	items, trialHold, err := s.store.ListProbeRuns(ctx, serverID, strings.TrimSpace(targetID), 0, limit)
	if err != nil {
		return "", nil, err
	}
	if trialHold {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.ProbeRunRecord{}, nil
	}
	if items == nil {
		items = []codexcontract.ProbeRunRecord{}
	}
	for i := range items {
		hydrateSuppressedReason(&items[i])
	}
	return "ok", items, nil
}

// GetRun 只读查询单次主动探针自测报告详情。
func (s *Service) GetRun(ctx context.Context, runID string) (string, *codexcontract.ProbeRunRecord, error) {
	if s == nil || s.store == nil {
		return cpaext.TrialHoldUninitializedStatus, nil, nil
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return "", nil, fmt.Errorf("%w: run_id is required", ErrInvalidRequest)
	}
	serverID := s.resolveServerIDForRead(ctx)
	rec, trialHold, err := s.store.GetProbeRun(ctx, serverID, id)
	if err != nil {
		return "", nil, err
	}
	if trialHold {
		return cpaext.TrialHoldUninitializedStatus, nil, nil
	}
	if rec.RunID == "" {
		return "ok", nil, nil
	}
	hydrateSuppressedReason(&rec)
	return "ok", &rec, nil
}

// ListTargetSummaries 聚合全部已知账号与提供商的当前降智状态徽章摘要。
func (s *Service) ListTargetSummaries(ctx context.Context) (string, []codexcontract.TargetDegradationSummary, error) {
	if s == nil || s.store == nil {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.TargetDegradationSummary{}, nil
	}
	ready, err := s.store.IsSchemaReady(ctx)
	if err != nil {
		return "", nil, err
	}
	if !ready {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.TargetDegradationSummary{}, nil
	}

	nowMS := s.nowFunc().UTC().UnixMilli()
	since3hMS := nowMS - ConfirmationWindowMS
	serverID := s.resolveServerIDForRead(ctx)

	runs, trialHold, err := s.store.ListProbeRuns(ctx, serverID, "", 0, 500)
	if err != nil {
		return "", nil, err
	}
	if trialHold {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.TargetDegradationSummary{}, nil
	}

	observations, obsTrialHold, err := s.store.ListResponseObservations(ctx, serverID, "", since3hMS, 1000)
	if err != nil {
		return "", nil, err
	}
	if obsTrialHold {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.TargetDegradationSummary{}, nil
	}

	type targetBucket struct {
		targetKind  string
		targetID    string
		bindingRev  string
		displayName string
		model       string
		runs        []codexcontract.ProbeRunRecord
		obs         []codexcontract.ResponseObservationRecord
		activeLease *extquota.LeaseSlotRecord
	}

	buckets := make(map[string]*targetBucket)
	getOrCreate := func(kind, id string) *targetBucket {
		k := strings.ToLower(strings.TrimSpace(kind))
		if k == "" {
			k = "auth"
		}
		tid := strings.TrimSpace(id)
		if tid == "" {
			return nil
		}
		key := k + ":" + tid
		b, ok := buckets[key]
		if !ok {
			b = &targetBucket{targetKind: k, targetID: tid}
			buckets[key] = b
		}
		return b
	}

	// 1. 纳入 CPA 路由目标目录（非致命）。
	if s.authority != nil {
		if targets, tErr := s.fetchRoutingTargets(ctx); tErr == nil {
			for _, rt := range targets {
				kind := strings.ToLower(strings.TrimSpace(rt.TargetKind))
				if kind != "auth" && kind != "provider" && kind != "key" {
					continue
				}
				b := getOrCreate(kind, rt.TargetID)
				if b == nil {
					continue
				}
				b.bindingRev = firstNonEmpty(b.bindingRev, rt.BindingRev)
				b.displayName = firstNonEmpty(b.displayName, rt.DisplayName)
				if b.model == "" && len(rt.Models) > 0 {
					b.model = rt.Models[0].Name
				}
			}
		}
	}

	// 2. 纳入历史主动探针运行。
	for _, r := range runs {
		b := getOrCreate(r.TargetKind, r.TargetID)
		if b == nil {
			continue
		}
		b.runs = append(b.runs, r)
		b.bindingRev = firstNonEmpty(b.bindingRev, r.BindingRev)
		b.displayName = firstNonEmpty(b.displayName, r.DisplayName)
		b.model = firstNonEmpty(b.model, r.Model)
	}

	// 3. 纳入近期被动响应观测。
	for _, o := range observations {
		kind := strings.ToLower(strings.TrimSpace(o.TargetKind))
		tid := strings.TrimSpace(o.TargetID)
		if tid == "" && strings.TrimSpace(o.AuthID) != "" {
			kind = "auth"
			tid = strings.TrimSpace(o.AuthID)
		}
		if kind == "" {
			if strings.TrimSpace(o.AuthID) != "" {
				kind = "auth"
			} else {
				kind = "provider"
			}
		}
		b := getOrCreate(kind, tid)
		if b == nil {
			continue
		}
		b.obs = append(b.obs, o)
		b.model = firstNonEmpty(b.model, o.Model, o.ResponseModel)
	}

	// 4. 纳入 Wave 1 活跃 codex_degradation 租约槽（如已注入 SlotReader）。
	if s.slotReader != nil {
		if slots, sErr := s.slotReader.ListLeaseSlots(ctx, serverID, true); sErr == nil {
			for i := range slots {
				sl := slots[i]
				if !strings.EqualFold(sl.Source, LeaseSourceCodexDegradation) {
					continue
				}
				b := getOrCreate(sl.TargetKind, sl.TargetID)
				if b == nil {
					continue
				}
				slotCopy := sl
				if b.activeLease == nil || slotCopy.UpdatedAtMS > b.activeLease.UpdatedAtMS {
					b.activeLease = &slotCopy
				}
			}
		}
	}

	items := make([]codexcontract.TargetDegradationSummary, 0, len(buckets))
	for _, b := range buckets {
		items = append(items, ComputeTargetDegradationSummary(
			nowMS, b.targetKind, b.targetID, b.bindingRev, b.displayName, b.model,
			b.runs, b.obs, b.activeLease,
		))
	}

	// 稳定排序：confirmed_degraded > suspected > normal > unknown，同级按 target_id 升序。
	sort.Slice(items, func(i, j int) bool {
		ri, rj := badgeSortRank(items[i].Badge), badgeSortRank(items[j].Badge)
		if ri != rj {
			return ri < rj
		}
		if items[i].TargetKind != items[j].TargetKind {
			return items[i].TargetKind < items[j].TargetKind
		}
		return items[i].TargetID < items[j].TargetID
	})

	return "ok", items, nil
}

// ListObservations 只读列出被动流 response_observation 观测记录。
func (s *Service) ListObservations(ctx context.Context, targetID string, limit int) (string, []codexcontract.ResponseObservationRecord, error) {
	if s == nil || s.store == nil {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.ResponseObservationRecord{}, nil
	}
	if limit <= 0 {
		limit = 100
	}
	serverID := s.resolveServerIDForRead(ctx)
	items, trialHold, err := s.store.ListResponseObservations(ctx, serverID, strings.TrimSpace(targetID), 0, limit)
	if err != nil {
		return "", nil, err
	}
	if trialHold {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.ResponseObservationRecord{}, nil
	}
	if items == nil {
		items = []codexcontract.ResponseObservationRecord{}
	}
	return "ok", items, nil
}

// ListCoverageWindows 只读列出已持久化的业务流量连续序号覆盖窗口。
func (s *Service) ListCoverageWindows(ctx context.Context, limit int) (string, []codexcontract.CoverageWindowRecord, error) {
	if s == nil || s.store == nil {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.CoverageWindowRecord{}, nil
	}
	if limit <= 0 {
		limit = 100
	}
	serverID := s.resolveServerIDForRead(ctx)
	items, trialHold, err := s.store.ListCoverageWindows(ctx, serverID, "", limit)
	if err != nil {
		return "", nil, err
	}
	if trialHold {
		return cpaext.TrialHoldUninitializedStatus, []codexcontract.CoverageWindowRecord{}, nil
	}
	if items == nil {
		items = []codexcontract.CoverageWindowRecord{}
	}
	return "ok", items, nil
}

// OnPassiveObservation 由 collector 在收到业务流 response_observation 时回调：
//   - 若为客户端/payload 规则显式自定义 top_p 或正常 top_p==1.0，直接忽略（零告警、零复核）；
//   - 若为默认可比对 top_p 异常（哪怕 HTTP 200 OK）且策略启用 auto_recheck_on_passive，
//     在小时预算允许时异步调度 1 次独立主动双探针复核。
func (s *Service) OnPassiveObservation(ctx context.Context, obs codexcontract.ResponseObservationRecord) {
	if s == nil || s.store == nil || s.authority == nil {
		return
	}
	if !IsPassiveComparableAnomaly(obs) {
		return
	}
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return
	}
	if !cpaext.IsActionAllowedByPolicy(s.authority, cpaext.ActionProbeAuto) {
		return
	}

	if ctx == nil {
		ctx = context.Background()
	}
	policyStatus, policy, err := s.GetPolicy(ctx)
	if err != nil || policyStatus == cpaext.TrialHoldUninitializedStatus {
		return
	}
	if !policy.AutoRecheckOnPassive {
		return
	}

	targetKind := strings.ToLower(strings.TrimSpace(obs.TargetKind))
	targetID := strings.TrimSpace(obs.TargetID)
	if targetID == "" && strings.TrimSpace(obs.AuthID) != "" {
		targetKind = "auth"
		targetID = strings.TrimSpace(obs.AuthID)
	}
	if targetKind == "" {
		if strings.TrimSpace(obs.AuthID) != "" {
			targetKind = "auth"
		} else {
			targetKind = "provider"
		}
	}
	if targetID == "" || (targetKind != "auth" && targetKind != "provider" && targetKind != "key") {
		return
	}

	dedupeKey := targetKind + ":" + targetID
	s.mu.Lock()
	if s.stopped || s.recheckInFlight[dedupeKey] {
		s.mu.Unlock()
		return
	}
	s.recheckInFlight[dedupeKey] = true
	baseCtx := s.runCtx
	s.wg.Add(1)
	s.mu.Unlock()

	if baseCtx == nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	model := firstNonEmpty(obs.Model, obs.ResponseModel, policy.DefaultModel, DefaultProbeModel)

	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.recheckInFlight, dedupeKey)
			s.mu.Unlock()
		}()

		recheckCtx, cancel := context.WithTimeout(baseCtx, defaultPassiveRecheckTO)
		defer cancel()
		_, _ = s.RunSingleProbe(recheckCtx, codexcontract.ProbeTriggerRequest{
			Target: codexcontract.ProbeTargetSpec{
				TargetKind: targetKind,
				TargetID:   targetID,
				Model:      model,
			},
			TriggerSource: "passive_recheck",
		}, "system:passive_recheck")
	}()
}

// SyncCoverageOnce 拉取 CPA GET /v8/management/extensions/coverage 并持久化已完成窗口。
func (s *Service) SyncCoverageOnce(ctx context.Context) error {
	if s == nil || s.authority == nil || s.store == nil {
		return nil
	}
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return nil
	}
	ready, err := s.store.IsSchemaReady(ctx)
	if err != nil || !ready {
		return err
	}
	snap, err := s.authority.Snapshot(ctx)
	if err != nil || !snap.Supported || snap.ServerID == "" {
		return err
	}
	s.rememberServerID(snap.ServerID)

	hdr := http.Header{}
	if snap.BootID != "" {
		hdr.Set(cpaext.BootIDHeader, snap.BootID)
	}
	resp, err := s.authority.Do(ctx, cpaext.ManagementRequest{
		Method:  http.MethodGet,
		Path:    cpaCoveragePath,
		Headers: hdr,
	})
	if err != nil || resp.StatusCode == http.StatusNotFound {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &cpaext.ManagementStatusError{
			Path:       cpaCoveragePath,
			StatusCode: resp.StatusCode,
			Status:     http.StatusText(resp.StatusCode),
		}
	}

	var cov cpaext.CoverageResponseDTO
	if err := json.Unmarshal(resp.Body, &cov); err != nil {
		return fmt.Errorf("codexprobe: decode coverage response: %w", err)
	}
	if len(cov.Windows) == 0 {
		return nil
	}

	serverID := firstNonEmpty(cov.ServerID, snap.ServerID)
	bootID := firstNonEmpty(cov.BootID, snap.BootID)
	minStart := cov.Windows[0].WindowStartUnixMS
	for _, w := range cov.Windows[1:] {
		if w.WindowStartUnixMS < minStart {
			minStart = w.WindowStartUnixMS
		}
	}

	obsList, trialHold, _ := s.store.ListResponseObservations(ctx, serverID, "", minStart, 5000)
	if trialHold {
		return nil
	}

	nowMS := s.nowFunc().UTC().UnixMilli()
	for _, w := range cov.Windows {
		var observed uint64
		for _, o := range obsList {
			if bootID != "" && o.BootID != "" && o.BootID != bootID {
				continue
			}
			if o.TrafficKind != "" && !strings.EqualFold(o.TrafficKind, cpaext.TrafficKindBusiness) {
				continue
			}
			if o.ObservedAtMS >= w.WindowStartUnixMS && o.ObservedAtMS < w.WindowEndUnixMS {
				observed++
			}
		}
		complete := w.Complete
		if w.ExpectedCount > 0 {
			complete = w.Complete && observed >= w.ExpectedCount
		}
		if err := s.store.UpsertCoverageWindow(ctx, codexcontract.CoverageWindowRecord{
			ServerID:      serverID,
			BootID:        bootID,
			WindowStartMS: w.WindowStartUnixMS,
			WindowEndMS:   w.WindowEndUnixMS,
			FirstSeq:      w.FirstSeq,
			LastSeq:       w.LastSeq,
			ExpectedCount: w.ExpectedCount,
			ObservedCount: observed,
			Complete:      complete,
			UpdatedAtMS:   nowMS,
		}); err != nil {
			return err
		}
	}
	return nil
}

// applyConfirmedDegradationPolicy 在质量确认门禁达成后按策略执行 alert_only / deprioritize / cooldown_switch。
func (s *Service) applyConfirmedDegradationPolicy(
	ctx context.Context,
	beforeSnap cpaext.AuthoritySnapshot,
	policy codexcontract.ProbePolicyConfig,
	run *codexcontract.ProbeRunRecord,
	detail map[string]any,
	actorSession string,
	nowMS int64,
) {
	if policy.Action == "" || policy.Action == codexcontract.ProbeActionAlertOnly {
		run.ActionTaken = ActionTakenAlertOnly
		return
	}
	if s.outbox == nil {
		run.ActionTaken = ActionTakenAlertOnly
		detail["lease_note"] = "lease_outbox_not_configured"
		return
	}

	// 写租约前二次校验世代锚定（防御 A -> B -> A 实例切换）。
	afterSnap, err := s.authority.Snapshot(ctx)
	if err != nil {
		run.ActionTaken = ActionTakenLeaseEnqueueFailed
		detail["lease_error"] = sanitizeErrMessage(err)
		return
	}
	if err := cpaext.ValidateGeneration(
		cpaext.GenerationTuple{
			ServerID:           beforeSnap.ServerID,
			IdentityPersisted:  beforeSnap.IdentityPersisted,
			BootID:             beforeSnap.BootID,
			ConnectionEpoch:    beforeSnap.ConnectionEpoch,
			HasConnectionEpoch: true,
		},
		cpaext.GenerationTuple{
			ServerID:           afterSnap.ServerID,
			IdentityPersisted:  afterSnap.IdentityPersisted,
			BootID:             afterSnap.BootID,
			ConnectionEpoch:    afterSnap.ConnectionEpoch,
			HasConnectionEpoch: true,
		},
		true,
	); err != nil {
		run.ActionTaken = ActionTakenLeaseEnqueueFailed
		detail["lease_error"] = sanitizeErrMessage(err)
		return
	}
	if _, guardErr := cpaext.GuardWrite(ctx, s.authority, cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionProbeAuto,
		RequiredCapabilities:    []string{cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
		InstallationID:          afterSnap.InstallationID,
		ConnectionID:            afterSnap.ConnectionID,
		ExpectedServerID:        afterSnap.ServerID,
		ExpectedBootID:          afterSnap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(afterSnap.ConnectionEpoch),
		RequirePersisted:        true,
	}); guardErr != nil {
		run.ActionTaken = ActionTakenLeaseEnqueueFailed
		detail["lease_error"] = sanitizeErrMessage(guardErr)
		return
	}
	// Re-verify target uniqueness and binding_rev right before lease mutation.
	if _, _, tErr := s.validateLiveTarget(ctx, codexcontract.ProbeTargetSpec{
		TargetKind: run.TargetKind,
		TargetID:   run.TargetID,
		BindingRev: run.BindingRev,
	}); tErr != nil {
		run.ActionTaken = ActionTakenLeaseEnqueueFailed
		detail["lease_error"] = sanitizeErrMessage(tErr)
		return
	}

	leaseAction := providerquota.AutoActionDeprioritize
	if policy.Action == codexcontract.ProbeActionCooldownSwitch {
		leaseAction = providerquota.AutoActionCooldown
	}

	leaseSec := policy.LeaseDurationSec
	if leaseSec <= 0 {
		leaseSec = DefaultLeaseDurationSec
	}
	if leaseSec > MaxLeaseDurationSec {
		leaseSec = MaxLeaseDurationSec
	}
	pollSec := leaseSec / 2
	if pollSec < providerquota.DefaultPollIntervalSec {
		pollSec = providerquota.DefaultPollIntervalSec
	}
	policyDeadlineMS := nowMS + int64(leaseSec)*1000
	modelScope := leaseModelScope(run.TargetKind, run.Model)

	s.leaseMu.Lock()
	slotRec, _, enqErr := s.outbox.EnqueuePut(ctx, afterSnap, providerquota.LeasePutInput{
		OperationID:        newID("op_put"),
		InstallationID:     firstNonEmpty(afterSnap.InstallationID, "default"),
		ConnectionID:       firstNonEmpty(afterSnap.ConnectionID, "default"),
		ServerID:           afterSnap.ServerID,
		BootID:             afterSnap.BootID,
		ConnectionEpoch:    afterSnap.ConnectionEpoch,
		PolicyRev:          policy.PolicyRev,
		TargetKind:         run.TargetKind,
		TargetID:           run.TargetID,
		BindingRev:         run.BindingRev,
		ModelScope:         modelScope,
		Source:             LeaseSourceCodexDegradation,
		Reason:             LeaseReasonDegradationConfirm,
		ConstraintID:       LeaseConstraintDegradation,
		Action:             leaseAction,
		PollIntervalSec:    pollSec,
		PolicyDeadlineMS:   policyDeadlineMS,
		RequireAlternative: true, // R06 强制替代路径核验
	})
	if enqErr != nil {
		s.leaseMu.Unlock()
		run.ActionTaken = ActionTakenLeaseEnqueueFailed
		detail["lease_error"] = sanitizeErrMessage(enqErr)
		return
	}
	acked, flushErr := s.outbox.FlushOutbox(ctx, afterSnap.ServerID, afterSnap.BootID)
	s.leaseMu.Unlock()

	if flushErr != nil {
		detail["lease_flush_error"] = sanitizeErrMessage(flushErr)
	}
	slotID := slotRec.SlotID
	if slotID == "" {
		slotID = providerquota.ComputeSlotID(
			afterSnap.ServerID, run.TargetKind, run.TargetID, run.BindingRev,
			modelScope, LeaseSourceCodexDegradation, LeaseReasonDegradationConfirm, LeaseConstraintDegradation,
		)
	}
	detail["lease_slot_id"] = slotID

	// 核查 CPA 是否因 R06（受影响授权组无健康替代路径）抑制了该租约动作。
	suppressed := slotRec.Suppressed
	suppressedReason := strings.TrimSpace(slotRec.SuppressedReason)
	if !suppressed && slotID != "" {
		if s.slotReader != nil {
			if synced, gErr := s.slotReader.GetLeaseSlot(ctx, afterSnap.ServerID, slotID); gErr == nil {
				suppressed = synced.Suppressed
				suppressedReason = strings.TrimSpace(synced.SuppressedReason)
			}
		} else if acked > 0 {
			if remoteSuppressed, remoteReason, ok := s.lookupRemoteSlotSuppression(ctx, afterSnap.ServerID, afterSnap.BootID, slotID); ok {
				suppressed = remoteSuppressed
				suppressedReason = remoteReason
			}
		}
	}

	if suppressed {
		run.ActionTaken = ActionTakenSuppressedNoAlt
		run.SuppressedReason = firstNonEmpty(suppressedReason, "no_healthy_alternative")
	} else {
		run.ActionTaken = policy.Action
	}

	auditBytes, _ := json.Marshal(map[string]any{
		"run_id":            run.RunID,
		"target_kind":       run.TargetKind,
		"target_id":         run.TargetID,
		"action_taken":      run.ActionTaken,
		"suppressed_reason": run.SuppressedReason,
		"slot_id":           slotID,
	})
	_ = s.store.InsertAuditEvent(ctx, codexcontract.AuditEventRecord{
		EventID:      newID("audit"),
		ServerID:     afterSnap.ServerID,
		Category:     "codex_probe",
		Action:       "degradation_lease_put",
		ActorSession: strings.TrimSpace(actorSession),
		TargetID:     run.TargetID,
		DetailJSON:   string(auditBytes),
		CreatedAtMS:  nowMS,
	})
}

// applyRecoveryRevocation locates the UNIQUE active/suppressed slot matching the
// canonical 8-tuple (server_id, target_kind, target_id, binding_rev, model_scope,
// source, reason, constraint_id) across local SlotReader (when present) and live
// remote GET /v8/management/routing/runtime-overrides, and issues a guarded DELETE
// carrying X-CPA-Expected-Slot-Revision. If no unique match exists, ZERO DELETE
// requests are emitted. It never falls back to the first list row or history rows.
func (s *Service) applyRecoveryRevocation(
	ctx context.Context,
	beforeSnap cpaext.AuthoritySnapshot,
	policy codexcontract.ProbePolicyConfig,
	run *codexcontract.ProbeRunRecord,
	_ []codexcontract.ProbeRunRecord,
	detail map[string]any,
	actorSession string,
	nowMS int64,
) {
	if s.outbox == nil {
		return
	}

	afterSnap, err := s.authority.Snapshot(ctx)
	if err != nil {
		detail["revoke_error"] = sanitizeErrMessage(err)
		return
	}
	if !afterSnap.Writable || !afterSnap.IdentityPersisted {
		return
	}
	if valErr := cpaext.ValidateGeneration(
		cpaext.GenerationTuple{
			ServerID:           beforeSnap.ServerID,
			IdentityPersisted:  beforeSnap.IdentityPersisted,
			BootID:             beforeSnap.BootID,
			ConnectionEpoch:    beforeSnap.ConnectionEpoch,
			HasConnectionEpoch: true,
		},
		cpaext.GenerationTuple{
			ServerID:           afterSnap.ServerID,
			IdentityPersisted:  afterSnap.IdentityPersisted,
			BootID:             afterSnap.BootID,
			ConnectionEpoch:    afterSnap.ConnectionEpoch,
			HasConnectionEpoch: true,
		},
		true,
	); valErr != nil {
		detail["revoke_error"] = sanitizeErrMessage(valErr)
		return
	}
	if _, guardErr := cpaext.GuardWrite(ctx, s.authority, cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionAutoRecover,
		RequiredCapabilities:    []string{cpaext.CapRuntimeLeaseV1, cpaext.CapLeaseGuardV1},
		InstallationID:          afterSnap.InstallationID,
		ConnectionID:            afterSnap.ConnectionID,
		ExpectedServerID:        afterSnap.ServerID,
		ExpectedBootID:          afterSnap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(afterSnap.ConnectionEpoch),
		RequirePersisted:        true,
	}); guardErr != nil {
		detail["revoke_blocked"] = sanitizeErrMessage(guardErr)
		return
	}

	wantServerID := strings.TrimSpace(afterSnap.ServerID)
	wantTargetKind := strings.ToLower(strings.TrimSpace(run.TargetKind))
	wantTargetID := strings.TrimSpace(run.TargetID)
	wantBindingRev := strings.TrimSpace(run.BindingRev)
	wantModelScope := normalizeModelScope(wantTargetKind, run.Model)
	wantSource := LeaseSourceCodexDegradation
	wantReason := LeaseReasonDegradationConfirm
	wantConstraintID := LeaseConstraintDegradation

	if wantBindingRev == "" {
		detail["revoke_skipped"] = "missing_binding_rev"
		return
	}

	expectedSlotID := providerquota.ComputeSlotID(
		wantServerID, wantTargetKind, wantTargetID, wantBindingRev,
		wantModelScope, wantSource, wantReason, wantConstraintID,
	)

	// 1. Check local SlotReader (when present) strictly against the canonical 8-tuple.
	var localMatch *extquota.LeaseSlotRecord
	if s.slotReader != nil {
		slots, sErr := s.slotReader.ListLeaseSlots(ctx, wantServerID, true)
		if sErr != nil {
			detail["revoke_skipped"] = "local_slot_lookup_failed"
			return
		}
		var localMatches []extquota.LeaseSlotRecord
		for _, sl := range slots {
			if sl.DesiredState != extquota.LeaseStateActive {
				continue
			}
			if canonicalSlotTupleMatches(
				wantServerID, wantTargetKind, wantTargetID, wantBindingRev, wantModelScope, wantSource, wantReason, wantConstraintID,
				sl.ServerID, sl.TargetKind, sl.TargetID, sl.BindingRev, sl.ModelScope, sl.Source, sl.Reason, sl.ConstraintID,
			) {
				localMatches = append(localMatches, sl)
			}
		}
		if len(localMatches) > 1 {
			detail["revoke_skipped"] = "ambiguous_local_slot"
			return
		}
		if len(localMatches) == 1 {
			cp := localMatches[0]
			localMatch = &cp
		}
	}

	// 2. Always query live remote runtime-overrides to confirm exact unique slot & current revision.
	remoteList, rErr := s.fetchRemoteRuntimeOverrides(ctx, wantServerID, afterSnap.BootID)
	if rErr != nil {
		detail["revoke_skipped"] = "remote_slot_lookup_failed"
		detail["revoke_error"] = sanitizeErrMessage(rErr)
		return
	}
	if remoteList.ServerID != "" && remoteList.ServerID != wantServerID {
		detail["revoke_skipped"] = "remote_server_id_mismatch"
		return
	}
	if remoteList.BootID != "" && afterSnap.BootID != "" && remoteList.BootID != afterSnap.BootID {
		detail["revoke_skipped"] = "remote_boot_id_mismatch"
		return
	}

	var remoteMatches []cpaext.RuntimeOverrideSlotDTO
	for _, sl := range remoteList.Slots {
		effStatus := strings.ToLower(strings.TrimSpace(sl.EffectiveStatus()))
		if effStatus == "revoked" || effStatus == "expired" || effStatus == "deleted" {
			continue
		}
		if !sl.Active && effStatus != "active" && effStatus != "suppressed" {
			continue
		}
		slotServerID := firstNonEmpty(sl.ServerID, remoteList.ServerID)
		if canonicalSlotTupleMatches(
			wantServerID, wantTargetKind, wantTargetID, wantBindingRev, wantModelScope, wantSource, wantReason, wantConstraintID,
			slotServerID, sl.TargetKind, sl.TargetID, sl.BindingRev, sl.ModelScope, sl.Source, sl.Reason, sl.ConstraintID,
		) {
			remoteMatches = append(remoteMatches, sl)
		}
	}
	if len(remoteMatches) == 0 {
		detail["revoke_skipped"] = "no_matching_remote_slot"
		return
	}
	if len(remoteMatches) > 1 {
		detail["revoke_skipped"] = "ambiguous_remote_slot"
		return
	}
	remoteMatch := remoteMatches[0]

	if remoteMatch.BootID != "" && afterSnap.BootID != "" && remoteMatch.BootID != afterSnap.BootID {
		detail["revoke_skipped"] = "remote_slot_boot_id_mismatch"
		return
	}
	if remoteMatch.SlotID != "" && remoteMatch.SlotID != expectedSlotID {
		detail["revoke_skipped"] = "remote_slot_id_mismatch"
		return
	}
	if localMatch != nil && localMatch.SlotID != "" && localMatch.SlotID != expectedSlotID {
		detail["revoke_skipped"] = "local_remote_slot_mismatch"
		return
	}
	if remoteMatch.Revision == 0 {
		detail["revoke_skipped"] = "missing_remote_revision"
		return
	}

	delInput := providerquota.LeaseDeleteInput{
		OperationID:             newID("op_del"),
		InstallationID:          firstNonEmpty(afterSnap.InstallationID, "default"),
		ConnectionID:            firstNonEmpty(afterSnap.ConnectionID, "default"),
		ServerID:                wantServerID,
		BootID:                  afterSnap.BootID,
		SlotID:                  firstNonEmpty(remoteMatch.SlotID, expectedSlotID),
		TargetKind:              wantTargetKind,
		TargetID:                wantTargetID,
		BindingRev:              wantBindingRev,
		ModelScope:              wantModelScope,
		Source:                  wantSource,
		Reason:                  wantReason,
		ConstraintID:            wantConstraintID,
		Action:                  remoteMatch.Action,
		PolicyRev:               policy.PolicyRev,
		ExpectedSlotRevision:    remoteMatch.Revision,
		HasExpectedSlotRevision: true,
	}
	if localMatch != nil && delInput.Action == "" {
		delInput.Action = localMatch.Action
	}

	s.leaseMu.Lock()
	slotRec, _, enqErr := s.outbox.EnqueueDelete(ctx, afterSnap, delInput)
	if enqErr != nil {
		s.leaseMu.Unlock()
		detail["revoke_error"] = sanitizeErrMessage(enqErr)
		return
	}
	_, flushErr := s.outbox.FlushOutbox(ctx, wantServerID, afterSnap.BootID)
	s.leaseMu.Unlock()

	if flushErr != nil {
		detail["revoke_flush_error"] = sanitizeErrMessage(flushErr)
		return
	}
	run.ActionTaken = ActionTakenLeaseRevoked
	detail["revoked_slot_id"] = firstNonEmpty(slotRec.SlotID, delInput.SlotID)
	detail["expected_slot_revision"] = remoteMatch.Revision

	auditBytes, _ := json.Marshal(map[string]any{
		"run_id":                 run.RunID,
		"target_kind":            wantTargetKind,
		"target_id":              wantTargetID,
		"slot_id":                firstNonEmpty(slotRec.SlotID, delInput.SlotID),
		"expected_slot_revision": remoteMatch.Revision,
	})
	_ = s.store.InsertAuditEvent(ctx, codexcontract.AuditEventRecord{
		EventID:      newID("audit"),
		ServerID:     wantServerID,
		Category:     "codex_probe",
		Action:       "degradation_lease_revoked",
		ActorSession: strings.TrimSpace(actorSession),
		TargetID:     wantTargetID,
		DetailJSON:   string(auditBytes),
		CreatedAtMS:  nowMS,
	})
}

func (s *Service) executeDiagnosticStep(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	reqDTO cpaext.DiagnosticRunRequestDTO,
	onPending func(cpaext.DiagnosticRunResponseDTO),
) (cpaext.DiagnosticRunResponseDTO, error) {
	body, err := json.Marshal(reqDTO)
	if err != nil {
		return cpaext.DiagnosticRunResponseDTO{}, err
	}
	hdr := http.Header{}
	hdr.Set(cpaext.HeaderGuard, cpaext.HeaderGuardStrict)
	if snap.ServerID != "" {
		hdr.Set(cpaext.HeaderServerID, snap.ServerID)
	}
	if snap.BootID != "" {
		hdr.Set(cpaext.BootIDHeader, snap.BootID)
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
		Headers: hdr,
		Body:    body,
	})
	if err != nil {
		return cpaext.DiagnosticRunResponseDTO{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cpaext.DiagnosticRunResponseDTO{}, &cpaext.ManagementStatusError{
			Path:       cpaDiagnosticRunsPath,
			StatusCode: resp.StatusCode,
			Status:     http.StatusText(resp.StatusCode),
		}
	}

	var out cpaext.DiagnosticRunResponseDTO
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return cpaext.DiagnosticRunResponseDTO{}, fmt.Errorf("codexprobe: decode diagnostic-runs response: %w", err)
	}
	if resp.StatusCode == http.StatusAccepted && out.Status == "" {
		out.Status = cpaext.DiagnosticStatusPending
	}
	if isAsyncPendingStatus(out.Status) {
		if onPending != nil {
			onPending(out)
		}
		pollID := firstNonEmpty(out.ID, reqDTO.RunID+"-"+reqDTO.StepID)
		return s.pollDiagnosticByID(ctx, snap, pollID, out)
	}
	return out, nil
}

func (s *Service) pollDiagnosticByID(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	pollID string,
	initial cpaext.DiagnosticRunResponseDTO,
) (cpaext.DiagnosticRunResponseDTO, error) {
	out := initial
	hdr := http.Header{}
	hdr.Set(cpaext.HeaderGuard, cpaext.HeaderGuardStrict)
	if snap.ServerID != "" {
		hdr.Set(cpaext.HeaderServerID, snap.ServerID)
	}
	if snap.BootID != "" {
		hdr.Set(cpaext.BootIDHeader, snap.BootID)
	}
	for attempts := 0; isAsyncPendingStatus(out.Status) && attempts < s.pollMaxAttempts; attempts++ {
		if err := s.sleepWait(ctx, s.pollInterval); err != nil {
			return out, err
		}
		pollResp, pollErr := s.authority.Do(ctx, cpaext.ManagementRequest{
			Method:  http.MethodGet,
			Path:    cpaDiagnosticRunsPath + "/" + url.PathEscape(pollID),
			Headers: hdr,
		})
		if pollErr != nil {
			return out, pollErr
		}
		if pollResp.StatusCode < 200 || pollResp.StatusCode >= 300 {
			return out, &cpaext.ManagementStatusError{
				Path:       cpaDiagnosticRunsPath + "/" + pollID,
				StatusCode: pollResp.StatusCode,
				Status:     http.StatusText(pollResp.StatusCode),
			}
		}
		var next cpaext.DiagnosticRunResponseDTO
		if err := json.Unmarshal(pollResp.Body, &next); err != nil {
			return out, fmt.Errorf("codexprobe: decode diagnostic-runs poll response: %w", err)
		}
		out = next
	}
	if isAsyncPendingStatus(out.Status) {
		return out, errors.New("codexprobe: diagnostic run poll timed out")
	}
	return out, nil
}

// ResumePendingRun queries an existing pending/running probe run's original remote
// diagnostic ID to terminal state with ZERO new POSTs and ZERO duplicate budget consumption (V24).
func (s *Service) ResumePendingRun(ctx context.Context, runID, actorSession string) (codexcontract.ProbeRunRecord, error) {
	if s == nil || s.store == nil {
		return codexcontract.ProbeRunRecord{}, ErrTrialHoldUninitialized
	}
	if s.authority == nil {
		return codexcontract.ProbeRunRecord{}, cpaext.ErrAuthorityNotConfigured
	}
	snap, err := s.authority.Snapshot(ctx)
	if err != nil {
		return codexcontract.ProbeRunRecord{}, err
	}
	rec, trialHold, err := s.store.GetProbeRun(ctx, snap.ServerID, strings.TrimSpace(runID))
	if err != nil {
		return codexcontract.ProbeRunRecord{}, err
	}
	if trialHold {
		return codexcontract.ProbeRunRecord{}, ErrTrialHoldUninitialized
	}
	if rec.RunID == "" {
		return codexcontract.ProbeRunRecord{}, ErrNotFound
	}
	if rec.Status != RunStatusRunning {
		return rec, nil
	}
	_, policy, err := s.GetPolicy(ctx)
	if err != nil {
		return rec, err
	}
	return s.resumePendingRun(ctx, snap, policy, rec, actorSession)
}

// ReconcilePendingRuns resumes all persisted pending/running probe runs matching the current server & boot identity.
func (s *Service) ReconcilePendingRuns(ctx context.Context, actorSession string) ([]codexcontract.ProbeRunRecord, error) {
	if s == nil || s.store == nil || s.authority == nil {
		return nil, nil
	}
	snap, err := s.authority.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	runs, trialHold, err := s.store.ListProbeRuns(ctx, snap.ServerID, "", 0, 100)
	if err != nil || trialHold {
		return nil, err
	}
	_, policy, err := s.GetPolicy(ctx)
	if err != nil {
		return nil, err
	}
	var results []codexcontract.ProbeRunRecord
	for _, r := range runs {
		if r.Status != RunStatusRunning {
			continue
		}
		if r.BootID != "" && snap.BootID != "" && r.BootID != snap.BootID {
			continue
		}
		resumed, rErr := s.resumePendingRun(ctx, snap, policy, r, actorSession)
		if rErr != nil {
			continue
		}
		results = append(results, resumed)
	}
	return results, nil
}

func (s *Service) findResumablePendingRun(ctx context.Context, serverID, bootID, targetKind, targetID, bindingRev, model string) *codexcontract.ProbeRunRecord {
	runs, trialHold, err := s.store.ListProbeRuns(ctx, serverID, targetID, 0, 50)
	if err != nil || trialHold {
		return nil
	}
	for i := range runs {
		r := runs[i]
		if r.Status != RunStatusRunning {
			continue
		}
		if r.BootID != "" && bootID != "" && r.BootID != bootID {
			continue
		}
		if !sameTarget(r.TargetKind, r.TargetID, targetKind, targetID) {
			continue
		}
		if r.BindingRev != bindingRev || r.Model != model {
			continue
		}
		// Only resume if a step has a persisted remote diagnostic ID.
		for _, stepID := range []string{"step-audio", "step-text"} {
			st, th, sErr := s.store.GetTaskStep(ctx, serverID, r.RunID, stepID)
			if sErr == nil && !th && isAsyncPendingStatus(st.Status) && remoteIDFromStepResult(st.ResultJSON) != "" {
				cp := r
				return &cp
			}
		}
	}
	return nil
}

func (s *Service) resumePendingRun(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	policy codexcontract.ProbePolicyConfig,
	run codexcontract.ProbeRunRecord,
	actorSession string,
) (codexcontract.ProbeRunRecord, error) {
	if run.BootID != "" && snap.BootID != "" && run.BootID != snap.BootID {
		return run, fmt.Errorf("%w: run boot_id %q does not match live boot_id %q", ErrBindingDrift, run.BootID, snap.BootID)
	}
	detail := map[string]any{}
	if strings.TrimSpace(run.DetailJSON) != "" {
		_ = json.Unmarshal([]byte(run.DetailJSON), &detail)
	}
	identityDrift := detail["identity_drift"] == true

	// Resume step-text if pending.
	textStep, th, err := s.store.GetTaskStep(ctx, run.ServerID, run.RunID, "step-text")
	if err == nil && !th && isAsyncPendingStatus(textStep.Status) {
		remoteID := remoteIDFromStepResult(textStep.ResultJSON)
		if remoteID == "" {
			return run, errors.New("codexprobe: pending text step missing remote diagnostic ID")
		}
		var prev cpaext.DiagnosticRunResponseDTO
		_ = json.Unmarshal([]byte(textStep.ResultJSON), &prev)
		textResp, pollErr := s.pollDiagnosticByID(ctx, snap, remoteID, prev)
		if pollErr != nil && isAsyncPendingStatus(textResp.Status) {
			return run, pollErr
		}
		textEval := ClassifyTextStep(textResp, pollErr)
		textEval.ErrorMsg = sanitizeDiagnosticErrorMsg(textEval.ErrorCode, textEval.ErrorMsg)
		textDriftReason := diagnosticIdentityDrift(run, textResp)
		if textDriftReason != "" {
			identityDrift = true
			detail["identity_drift"] = true
			detail["text_drift_reason"] = textDriftReason
			if textResp.BindingDrifted {
				detail["binding_drifted"] = true
			}
			if strings.TrimSpace(textResp.ObservedBindingRev) != "" {
				detail["observed_binding_rev"] = strings.TrimSpace(textResp.ObservedBindingRev)
			}
			run.TextStepStatus = firstNonEmpty(textResp.Status, TextStepStatusTransportOrAuth)
		} else {
			run.TextStepStatus = textEval.StepStatus
			run.TextTopP = textEval.TopP
			run.TextTopPOk = textEval.TopPOk
			mergeObservationMetadata(&run, textResp)
		}
		run.TextLatencyMS = textResp.LatencyMS
		if textResp.Usage != nil {
			run.TextInputTokens = textResp.Usage.InputTokens
			run.TextOutputTokens = textResp.Usage.OutputTokens
		}
		nowMS := s.nowFunc().UTC().UnixMilli()
		textStep.Status = run.TextStepStatus
		textStep.InnerHTTPStatus = textEval.HTTPStatus
		textStep.ErrorCode = textEval.ErrorCode
		textStep.ErrorMessage = textEval.ErrorMsg
		textStep.FinishedAtMS = nowMS
		textStep.UpdatedAtMS = nowMS
		if b, mErr := json.Marshal(textResp); mErr == nil {
			textStep.ResultJSON = string(b)
		}
		_ = s.store.UpsertTaskStep(ctx, textStep)
	}

	// Resume step-audio if pending (zero new POST, zero duplicate budget consumption).
	audioStep, thAudio, aErr := s.store.GetTaskStep(ctx, run.ServerID, run.RunID, "step-audio")
	if aErr == nil && !thAudio && isAsyncPendingStatus(audioStep.Status) {
		remoteID := remoteIDFromStepResult(audioStep.ResultJSON)
		if remoteID == "" {
			return run, errors.New("codexprobe: pending audio step missing remote diagnostic ID")
		}
		var prev cpaext.DiagnosticRunResponseDTO
		_ = json.Unmarshal([]byte(audioStep.ResultJSON), &prev)
		audioResp, pollErr := s.pollDiagnosticByID(ctx, snap, remoteID, prev)
		if pollErr != nil && isAsyncPendingStatus(audioResp.Status) {
			return run, pollErr
		}
		audioEval := ClassifyAudioStep(run.AudioCapable, audioResp, pollErr)
		audioEval.ErrorMsg = sanitizeDiagnosticErrorMsg(audioEval.ErrorCode, audioEval.ErrorMsg)
		if audioDriftReason := diagnosticIdentityDrift(run, audioResp); audioDriftReason != "" {
			identityDrift = true
			detail["identity_drift"] = true
			detail["audio_drift_reason"] = audioDriftReason
			if audioResp.BindingDrifted {
				detail["binding_drifted"] = true
			}
			if strings.TrimSpace(audioResp.ObservedBindingRev) != "" {
				detail["observed_binding_rev"] = strings.TrimSpace(audioResp.ObservedBindingRev)
			}
			run.AudioStepStatus = codexcontract.AudioStatusSkipped
			audioStep.Status = firstNonEmpty(audioResp.Status, cpaext.DiagnosticStatusConflict)
		} else {
			run.AudioStepStatus = audioEval.StepStatus
			run.AudioReply = audioEval.Reply
			run.AudioHTTPStatus = audioEval.HTTPStatus
			mergeObservationMetadata(&run, audioResp)
			audioStep.Status = audioEval.StepStatus
		}
		run.AudioLatencyMS = audioResp.LatencyMS
		if audioResp.Usage != nil {
			run.AudioInputTokens = audioResp.Usage.InputTokens
			run.AudioOutputTokens = audioResp.Usage.OutputTokens
		}
		nowMS := s.nowFunc().UTC().UnixMilli()
		audioStep.InnerHTTPStatus = audioEval.HTTPStatus
		audioStep.ErrorCode = audioEval.ErrorCode
		audioStep.ErrorMessage = audioEval.ErrorMsg
		audioStep.FinishedAtMS = nowMS
		audioStep.UpdatedAtMS = nowMS
		if b, mErr := json.Marshal(audioResp); mErr == nil {
			audioStep.ResultJSON = string(b)
		}
		_ = s.store.UpsertTaskStep(ctx, audioStep)
	}

	delete(detail, "pending_step")
	delete(detail, "remote_diag_id")
	return s.finalizeProbeRun(ctx, snap, policy, run, detail, identityDrift, actorSession)
}

func (s *Service) finalizeProbeRun(
	ctx context.Context,
	beforeSnap cpaext.AuthoritySnapshot,
	policy codexcontract.ProbePolicyConfig,
	run codexcontract.ProbeRunRecord,
	detail map[string]any,
	identityDrift bool,
	actorSession string,
) (codexcontract.ProbeRunRecord, error) {
	finishedMS := s.nowFunc().UTC().UnixMilli()
	run.FinishedAtMS = finishedMS
	run.UpdatedAtMS = finishedMS
	run.Status = RunStatusCompleted

	since3hMS := finishedMS - ConfirmationWindowMS
	priorRuns, _, _ := s.store.ListProbeRuns(ctx, run.ServerID, run.TargetID, since3hMS, 50)
	recentObs, _, _ := s.store.ListResponseObservations(ctx, run.ServerID, run.TargetID, since3hMS, 200)
	if run.TargetKind == "auth" && len(recentObs) == 0 {
		allObs, _, _ := s.store.ListResponseObservations(ctx, run.ServerID, "", since3hMS, 200)
		for _, o := range allObs {
			if observationMatchesTarget(o, run.TargetKind, run.TargetID) {
				recentObs = append(recentObs, o)
			}
		}
	}

	if identityDrift {
		// Identity drift or binding mismatch strictly prevents auto degradation or recovery.
		run.Verdict = codexcontract.ProbeVerdictUnknown
		detail["gate_reason"] = "identity_drift_quarantined"
	} else {
		gate := EvaluateQualityGate(finishedMS, run, priorRuns, recentObs)
		run.Verdict = gate.Verdict
		detail["gate_reason"] = gate.Reason

		if gate.ConfirmedDegraded {
			s.applyConfirmedDegradationPolicy(ctx, beforeSnap, policy, &run, detail, actorSession, finishedMS)
		} else if gate.Recovered {
			s.applyRecoveryRevocation(ctx, beforeSnap, policy, &run, priorRuns, detail, actorSession, finishedMS)
		} else if gate.Verdict == codexcontract.ProbeVerdictSuspected {
			run.ActionTaken = ActionTakenAlertOnly
		}
	}

	if run.SuppressedReason != "" {
		detail["suppressed_reason"] = run.SuppressedReason
	}
	if detailBytes, mErr := json.Marshal(detail); mErr == nil {
		run.DetailJSON = string(detailBytes)
	}

	if err := s.store.UpsertProbeRun(ctx, run); err != nil {
		return run, err
	}
	return run, nil
}

func (s *Service) validateLiveTarget(ctx context.Context, target codexcontract.ProbeTargetSpec) ([]cpaext.RoutingTargetDTO, cpaext.RoutingTargetDTO, error) {
	targets, err := s.fetchRoutingTargetsStrict(ctx)
	if err != nil {
		return nil, cpaext.RoutingTargetDTO{}, fmt.Errorf("codexprobe: live routing targets unavailable: %w", err)
	}
	var matches []cpaext.RoutingTargetDTO
	for _, rt := range targets {
		if strings.EqualFold(strings.TrimSpace(rt.TargetKind), target.TargetKind) &&
			strings.TrimSpace(rt.TargetID) == target.TargetID {
			matches = append(matches, rt)
		}
	}
	if len(matches) == 0 {
		return targets, cpaext.RoutingTargetDTO{}, fmt.Errorf("%w: %s/%s", ErrTargetNotFound, target.TargetKind, target.TargetID)
	}
	if len(matches) > 1 {
		return targets, cpaext.RoutingTargetDTO{}, fmt.Errorf("%w: %s/%s (%d matches)", ErrAmbiguousTarget, target.TargetKind, target.TargetID, len(matches))
	}
	live := matches[0]
	if live.Disabled || !live.Available {
		return targets, live, fmt.Errorf("%w: target %s/%s is disabled or unavailable", ErrInvalidRequest, target.TargetKind, target.TargetID)
	}
	liveRev := strings.TrimSpace(live.BindingRev)
	if liveRev == "" {
		return targets, live, fmt.Errorf("%w: live binding_rev is empty for %s/%s", ErrBindingDrift, target.TargetKind, target.TargetID)
	}
	if wantRev := strings.TrimSpace(target.BindingRev); wantRev != "" && wantRev != liveRev {
		return targets, live, fmt.Errorf("%w: expected %q, live %q", ErrBindingDrift, wantRev, liveRev)
	}
	return targets, live, nil
}

func (s *Service) reverifyStepIdentity(ctx context.Context, beforeSnap cpaext.AuthoritySnapshot, target codexcontract.ProbeTargetSpec, model string, requiredCaps []string) string {
	afterSnap, err := s.authority.Snapshot(ctx)
	if err != nil {
		return "authority_snapshot_error"
	}
	if !afterSnap.Writable || !afterSnap.IdentityPersisted {
		return "authority_not_writable"
	}
	if err := cpaext.ValidateGeneration(
		cpaext.GenerationTuple{
			ServerID:           beforeSnap.ServerID,
			IdentityPersisted:  beforeSnap.IdentityPersisted,
			BootID:             beforeSnap.BootID,
			ConnectionEpoch:    beforeSnap.ConnectionEpoch,
			HasConnectionEpoch: true,
		},
		cpaext.GenerationTuple{
			ServerID:           afterSnap.ServerID,
			IdentityPersisted:  afterSnap.IdentityPersisted,
			BootID:             afterSnap.BootID,
			ConnectionEpoch:    afterSnap.ConnectionEpoch,
			HasConnectionEpoch: true,
		},
		true,
	); err != nil {
		return "generation_mismatch"
	}
	if _, guardErr := cpaext.GuardWrite(ctx, s.authority, cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionProbeAuto,
		RequiredCapabilities:    requiredCaps,
		InstallationID:          afterSnap.InstallationID,
		ConnectionID:            afterSnap.ConnectionID,
		ExpectedServerID:        afterSnap.ServerID,
		ExpectedBootID:          afterSnap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(afterSnap.ConnectionEpoch),
		RequirePersisted:        true,
	}); guardErr != nil {
		return "write_guard_blocked"
	}
	if _, _, tErr := s.validateLiveTarget(ctx, target); tErr != nil {
		if errors.Is(tErr, ErrBindingDrift) {
			return "binding_rev_drift"
		}
		if errors.Is(tErr, ErrAmbiguousTarget) {
			return "ambiguous_target"
		}
		return "target_unavailable"
	}
	if strings.TrimSpace(target.Model) != "" && strings.TrimSpace(target.Model) != model {
		return "model_mismatch"
	}
	return ""
}

func diagnosticIdentityDrift(run codexcontract.ProbeRunRecord, resp cpaext.DiagnosticRunResponseDTO) string {
	if strings.EqualFold(strings.TrimSpace(resp.Status), cpaext.DiagnosticStatusConflict) {
		return "diagnostic_conflict"
	}
	if resp.BindingDrifted {
		return "binding_drifted"
	}
	if obsRev := strings.TrimSpace(resp.ObservedBindingRev); obsRev != "" && run.BindingRev != "" && obsRev != run.BindingRev {
		return "observed_binding_rev_mismatch"
	}
	if resp.BootID != "" && run.BootID != "" && resp.BootID != run.BootID {
		return "boot_id_mismatch"
	}
	if resp.BindingRev != "" && run.BindingRev != "" && resp.BindingRev != run.BindingRev {
		return "binding_rev_mismatch"
	}
	if resp.Model != "" && run.Model != "" && !strings.EqualFold(strings.TrimSpace(resp.Model), strings.TrimSpace(run.Model)) {
		return "model_mismatch"
	}
	return ""
}

func remoteIDFromStepResult(resultJSON string) string {
	trimmed := strings.TrimSpace(resultJSON)
	if trimmed == "" || trimmed == "{}" {
		return ""
	}
	var dto cpaext.DiagnosticRunResponseDTO
	if err := json.Unmarshal([]byte(trimmed), &dto); err != nil {
		return ""
	}
	return strings.TrimSpace(dto.ID)
}

func isAsyncPendingStatus(status string) bool {
	st := strings.ToLower(strings.TrimSpace(status))
	return st == cpaext.DiagnosticStatusPending || st == cpaext.DiagnosticStatusRunning || st == "queued"
}

func (s *Service) sleepWait(ctx context.Context, d time.Duration) error {
	if s.sleep != nil {
		return s.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopCh:
		return context.Canceled
	case <-timer.C:
		return nil
	}
}

func sanitizeErrMessage(err error) string {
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

func sanitizeDiagnosticErrorMsg(code, raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	if c := strings.TrimSpace(code); c != "" {
		return c
	}
	return "diagnostic_step_error"
}

func (s *Service) fetchRoutingTargets(ctx context.Context) ([]cpaext.RoutingTargetDTO, error) {
	targets, err := s.fetchRoutingTargetsStrict(ctx)
	if err != nil {
		return nil, err
	}
	return targets, nil
}

func (s *Service) fetchRoutingTargetsStrict(ctx context.Context) ([]cpaext.RoutingTargetDTO, error) {
	if s == nil || s.authority == nil {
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
		return nil, &cpaext.ManagementStatusError{
			Path:       cpaRoutingTargetsPath,
			StatusCode: resp.StatusCode,
			Status:     http.StatusText(resp.StatusCode),
		}
	}
	var dto cpaext.RoutingTargetsDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		return nil, fmt.Errorf("codexprobe: decode routing targets: %w", err)
	}
	return dto.Targets, nil
}

func (s *Service) fetchRemoteRuntimeOverrides(ctx context.Context, serverID, bootID string) (cpaext.RuntimeOverrideListResponseDTO, error) {
	if s == nil || s.authority == nil {
		return cpaext.RuntimeOverrideListResponseDTO{}, cpaext.ErrAuthorityNotConfigured
	}
	hdr := http.Header{}
	hdr.Set(cpaext.HeaderGuard, cpaext.HeaderGuardStrict)
	if strings.TrimSpace(serverID) != "" {
		hdr.Set(cpaext.HeaderServerID, strings.TrimSpace(serverID))
	}
	if strings.TrimSpace(bootID) != "" {
		hdr.Set(cpaext.BootIDHeader, strings.TrimSpace(bootID))
	}
	resp, err := s.authority.Do(ctx, cpaext.ManagementRequest{
		Method:  http.MethodGet,
		Path:    cpaRuntimeOverridesPath,
		Headers: hdr,
	})
	if err != nil {
		return cpaext.RuntimeOverrideListResponseDTO{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cpaext.RuntimeOverrideListResponseDTO{}, &cpaext.ManagementStatusError{
			Path:       cpaRuntimeOverridesPath,
			StatusCode: resp.StatusCode,
			Status:     http.StatusText(resp.StatusCode),
		}
	}
	var list cpaext.RuntimeOverrideListResponseDTO
	if err := json.Unmarshal(resp.Body, &list); err != nil {
		return cpaext.RuntimeOverrideListResponseDTO{}, fmt.Errorf("codexprobe: decode runtime-overrides: %w", err)
	}
	return list, nil
}

func (s *Service) lookupRemoteSlotSuppression(ctx context.Context, serverID, bootID, slotID string) (bool, string, bool) {
	list, err := s.fetchRemoteRuntimeOverrides(ctx, serverID, bootID)
	if err != nil {
		return false, "", false
	}
	for _, sl := range list.Slots {
		if sl.SlotID == slotID {
			return sl.Suppressed, strings.TrimSpace(sl.SuppressedReason), true
		}
	}
	return false, "", false
}

func (s *Service) runScheduledCycle(ctx context.Context) {
	if !cpaext.IsActionAllowedByPolicy(s.authority, cpaext.ActionProbeAuto) {
		return
	}
	policyStatus, policy, err := s.GetPolicy(ctx)
	if err != nil || policyStatus == cpaext.TrialHoldUninitializedStatus || !policy.ScheduledEnabled {
		return
	}
	targets, err := s.fetchRoutingTargets(ctx)
	if err != nil || len(targets) == 0 {
		return
	}
	nowMS := s.nowFunc().UTC().UnixMilli()
	intervalMS := int64(max(policy.ScheduledIntervalMin, MinScheduledIntervalMin)) * 60 * 1000

	for _, rt := range targets {
		if ctx.Err() != nil {
			return
		}
		if rt.Disabled || !rt.Available {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(rt.TargetKind))
		if kind != "auth" && kind != "provider" && kind != "key" {
			continue
		}
		key := kind + ":" + rt.TargetID
		s.mu.Lock()
		lastAt := s.lastScheduledAt[key]
		if lastAt > 0 && nowMS-lastAt < intervalMS {
			s.mu.Unlock()
			continue
		}
		s.lastScheduledAt[key] = nowMS
		s.mu.Unlock()

		_, _ = s.RunSingleProbe(ctx, codexcontract.ProbeTriggerRequest{
			Target: codexcontract.ProbeTargetSpec{
				TargetKind:  kind,
				TargetID:    rt.TargetID,
				BindingRev:  rt.BindingRev,
				DisplayName: rt.DisplayName,
				Model:       policy.DefaultModel,
			},
			TriggerSource: "scheduled",
		}, "system:scheduled_probe")
	}
}

func (s *Service) canRunBackgroundMutation(ctx context.Context) bool {
	if s == nil || s.store == nil || s.authority == nil {
		return false
	}
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return false
	}
	ready, err := s.store.IsSchemaReady(ctx)
	if err != nil || !ready {
		return false
	}
	return true
}

func mapWriteGuardError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, cpaext.ErrWriteFrozen) {
		return ErrWriteFrozen
	}
	if errors.Is(err, cpaext.ErrWriteModeObserve) {
		return &WriteNotAllowedError{Reason: cpaext.ReasonWriteModeObserve}
	}
	if errors.Is(err, cpaext.ErrActionNotEnabled) {
		return &WriteNotAllowedError{Reason: cpaext.ReasonActionNotEnabled}
	}
	if errors.Is(err, cpaext.ErrWriteBlockedByPolicy) {
		return &WriteNotAllowedError{Reason: err.Error()}
	}
	if errors.Is(err, cpaext.ErrRequiredCapability) {
		return &WriteNotAllowedError{Reason: cpaext.ReasonExtensionsUnsupported}
	}
	return err
}

func (s *Service) guardMutation(ctx context.Context) error {
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		return ErrWriteFrozen
	}
	if s.store != nil {
		ready, err := s.store.IsSchemaReady(ctx)
		if err != nil {
			return err
		}
		if !ready {
			return ErrTrialHoldUninitialized
		}
	}
	if s.authority != nil {
		allowed, reason := s.authority.WriteAllowed(ctx)
		if !allowed {
			if reason == cpaext.TrialHoldUninitializedStatus {
				return ErrTrialHoldUninitialized
			}
			if reason == cpaext.ReasonTrialHoldActive {
				return ErrWriteFrozen
			}
			return &WriteNotAllowedError{Reason: reason}
		}
	}
	return nil
}

func (s *Service) snapshotAuthorityOrDefault(ctx context.Context) (cpaext.AuthoritySnapshot, error) {
	if s.authority == nil {
		return cpaext.AuthoritySnapshot{
			Mode:     cpaext.ModeUnknown,
			ServerID: s.resolveServerIDForRead(ctx),
		}, cpaext.ErrAuthorityNotConfigured
	}
	snap, err := s.authority.Snapshot(ctx)
	if err == nil && snap.ServerID != "" {
		s.rememberServerID(snap.ServerID)
	}
	return snap, err
}

func (s *Service) resolveServerIDForRead(ctx context.Context) string {
	if s != nil && s.authority != nil {
		if snap, err := s.authority.Snapshot(ctx); err == nil && snap.ServerID != "" {
			s.rememberServerID(snap.ServerID)
			return snap.ServerID
		}
	}
	if s == nil {
		return "local"
	}
	s.mu.Lock()
	sid := firstNonEmpty(s.lastServerID, "local")
	s.mu.Unlock()
	return sid
}

func (s *Service) rememberServerID(serverID string) {
	if s == nil || strings.TrimSpace(serverID) == "" {
		return
	}
	s.mu.Lock()
	s.lastServerID = strings.TrimSpace(serverID)
	s.mu.Unlock()
}

func mergeObservationMetadata(run *codexcontract.ProbeRunRecord, resp cpaext.DiagnosticRunResponseDTO) {
	if run == nil {
		return
	}
	obs := resp.Observation
	if obs == nil {
		if run.ResponseModel == "" && resp.Model != "" {
			run.ResponseModel = resp.Model
		}
		return
	}
	if obs.ResponseModel != "" {
		run.ResponseModel = obs.ResponseModel
	} else if run.ResponseModel == "" && resp.Model != "" {
		run.ResponseModel = resp.Model
	}
	if obs.ServiceTier != "" {
		run.ServiceTier = obs.ServiceTier
	}
	if obs.SafetyBufferingEnabled != nil {
		v := *obs.SafetyBufferingEnabled
		run.SafetyBufferingEnabled = &v
	}
	if obs.SafetyBufferingFastModel != "" {
		run.SafetyBufferingFastModel = obs.SafetyBufferingFastModel
	}
	if obs.CFRay != "" {
		run.CFRay = obs.CFRay
	}
	if pop := firstNonEmpty(obs.CFRayPop, parseCFRayPop(obs.CFRay)); pop != "" {
		run.CFRayPop = pop
	}
}

func leaseModelScope(targetKind, model string) string {
	return normalizeModelScope(targetKind, model)
}

func formatHourBucket(t time.Time) string {
	return t.UTC().Format("2006010215")
}

func badgeSortRank(badge string) int {
	switch badge {
	case codexcontract.DegradationBadgeConfirmed:
		return 0
	case codexcontract.DegradationBadgeSuspected:
		return 1
	case codexcontract.DegradationBadgeNormal:
		return 2
	default:
		return 3
	}
}

func newID(prefix string) string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(raw[:]))
}
