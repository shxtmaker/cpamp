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
	probeGuardSpec := cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionProbeAuto,
		RequiredCapabilities:    []string{cpaext.CapDiagnosticRunV1},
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

	// 查询路由目标以解析 binding_rev、display_name 与模型输入模态（非致命）。
	routingTargets, _ := s.fetchRoutingTargets(ctx)
	for _, rt := range routingTargets {
		if strings.EqualFold(rt.TargetKind, target.TargetKind) && rt.TargetID == target.TargetID {
			if target.BindingRev == "" {
				target.BindingRev = strings.TrimSpace(rt.BindingRev)
			}
			if target.DisplayName == "" {
				target.DisplayName = strings.TrimSpace(rt.DisplayName)
			}
			break
		}
	}

	model := firstNonEmpty(target.Model, policy.DefaultModel, DefaultProbeModel)
	audioCapable := ResolveAudioCapability(target, model, policy, routingTargets)
	triggerSource := firstNonEmpty(req.TriggerSource, "manual")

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
	})
	textEval := ClassifyTextStep(textResp, textErr)
	textStepEndMS := s.nowFunc().UTC().UnixMilli()

	run.TextStepStatus = textEval.StepStatus
	run.TextTopP = textEval.TopP
	run.TextTopPOk = textEval.TopPOk
	run.TextLatencyMS = textResp.LatencyMS
	if textResp.Usage != nil {
		run.TextInputTokens = textResp.Usage.InputTokens
		run.TextOutputTokens = textResp.Usage.OutputTokens
	}
	mergeObservationMetadata(&run, textResp)

	textStep.Status = textEval.StepStatus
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
	} else if textEval.StepStatus == TextStepStatusTransportOrAuth || textEval.StepStatus == TextStepStatusYielded {
		run.AudioStepStatus = codexcontract.AudioStatusSkipped
		detail["audio_skip_reason"] = "text_step_" + textEval.StepStatus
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
			})
			audioEval := ClassifyAudioStep(audioCapable, audioResp, audioErr)
			audioStepEndMS := s.nowFunc().UTC().UnixMilli()

			run.AudioStepStatus = audioEval.StepStatus
			run.AudioReply = audioEval.Reply
			run.AudioHTTPStatus = audioEval.HTTPStatus
			run.AudioLatencyMS = audioResp.LatencyMS
			if audioResp.Usage != nil {
				run.AudioInputTokens = audioResp.Usage.InputTokens
				run.AudioOutputTokens = audioResp.Usage.OutputTokens
			}
			mergeObservationMetadata(&run, audioResp)

			audioStep.Status = audioEval.StepStatus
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

	// --- 步骤 3：质量确认门禁评估（完全解耦 25% HTTP 错误率）与租约联动 ---
	finishedMS := s.nowFunc().UTC().UnixMilli()
	run.FinishedAtMS = finishedMS
	run.UpdatedAtMS = finishedMS
	run.Status = RunStatusCompleted

	since3hMS := finishedMS - ConfirmationWindowMS
	priorRuns, _, _ := s.store.ListProbeRuns(ctx, serverID, target.TargetID, since3hMS, 50)
	recentObs, _, _ := s.store.ListResponseObservations(ctx, serverID, target.TargetID, since3hMS, 200)
	// 若为 Codex auth 目标，且按 target_id 查无观测，补充按全量近期观测过滤 auth_id 匹配。
	if target.TargetKind == "auth" && len(recentObs) == 0 {
		allObs, _, _ := s.store.ListResponseObservations(ctx, serverID, "", since3hMS, 200)
		for _, o := range allObs {
			if observationMatchesTarget(o, target.TargetKind, target.TargetID) {
				recentObs = append(recentObs, o)
			}
		}
	}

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
			Body:       string(resp.Body),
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
		detail["lease_error"] = err.Error()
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
		detail["lease_error"] = err.Error()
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
		detail["lease_error"] = enqErr.Error()
		return
	}
	acked, flushErr := s.outbox.FlushOutbox(ctx, afterSnap.ServerID, afterSnap.BootID)
	s.leaseMu.Unlock()

	if flushErr != nil {
		detail["lease_flush_error"] = flushErr.Error()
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
			if remoteSuppressed, remoteReason, ok := s.lookupRemoteSlotSuppression(ctx, afterSnap.BootID, slotID); ok {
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

// applyRecoveryRevocation 在健康探针通过且无更新被动异常时，立即撤销此前生效的 codex_degradation 租约槽。
func (s *Service) applyRecoveryRevocation(
	ctx context.Context,
	beforeSnap cpaext.AuthoritySnapshot,
	policy codexcontract.ProbePolicyConfig,
	run *codexcontract.ProbeRunRecord,
	priorRuns []codexcontract.ProbeRunRecord,
	detail map[string]any,
	actorSession string,
	nowMS int64,
) {
	if s.outbox == nil {
		return
	}

	// 判断当前目标是否存在需撤销的活跃降智租约（来自 SlotReader 或历史探针动作记录）。
	var targetSlot *extquota.LeaseSlotRecord
	if s.slotReader != nil {
		if slots, err := s.slotReader.ListLeaseSlots(ctx, beforeSnap.ServerID, true); err == nil {
			for i := range slots {
				sl := slots[i]
				if strings.EqualFold(sl.Source, LeaseSourceCodexDegradation) &&
					sameTarget(sl.TargetKind, sl.TargetID, run.TargetKind, run.TargetID) &&
					sl.DesiredState == extquota.LeaseStateActive {
					cp := sl
					targetSlot = &cp
					break
				}
			}
		}
	}

	hadPriorLeaseAction := false
	priorBindingRev := run.BindingRev
	priorModel := run.Model
	if targetSlot == nil {
		// 按时间降序检查最近一次动作是否为降智租约下发（未被后续 lease_revoked 覆盖）。
		sorted := append([]codexcontract.ProbeRunRecord(nil), priorRuns...)
		sort.Slice(sorted, func(i, j int) bool {
			return runEffectiveTimestampMS(sorted[i]) > runEffectiveTimestampMS(sorted[j])
		})
		for _, r := range sorted {
			if r.RunID == run.RunID || !sameTarget(r.TargetKind, r.TargetID, run.TargetKind, run.TargetID) {
				continue
			}
			switch r.ActionTaken {
			case ActionTakenDeprioritize, ActionTakenCooldownSwitch, ActionTakenSuppressedNoAlt:
				hadPriorLeaseAction = true
				if r.BindingRev != "" {
					priorBindingRev = r.BindingRev
				}
				if r.Model != "" {
					priorModel = r.Model
				}
			case ActionTakenLeaseRevoked:
				hadPriorLeaseAction = false
			default:
				continue
			}
			break
		}
	}

	if targetSlot == nil && !hadPriorLeaseAction {
		return
	}

	afterSnap, err := s.authority.Snapshot(ctx)
	if err != nil {
		detail["revoke_error"] = err.Error()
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
		detail["revoke_error"] = valErr.Error()
		return
	}
	if _, guardErr := cpaext.GuardWrite(ctx, s.authority, cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionAutoRecover,
		RequiredCapabilities:    []string{cpaext.CapRuntimeLeaseV1},
		InstallationID:          afterSnap.InstallationID,
		ConnectionID:            afterSnap.ConnectionID,
		ExpectedServerID:        afterSnap.ServerID,
		ExpectedBootID:          afterSnap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(afterSnap.ConnectionEpoch),
		RequirePersisted:        true,
	}); guardErr != nil {
		detail["revoke_blocked"] = guardErr.Error()
		return
	}

	delInput := providerquota.LeaseDeleteInput{
		InstallationID: firstNonEmpty(afterSnap.InstallationID, "default"),
		ConnectionID:   firstNonEmpty(afterSnap.ConnectionID, "default"),
		ServerID:       afterSnap.ServerID,
		BootID:         afterSnap.BootID,
		TargetKind:     run.TargetKind,
		TargetID:       run.TargetID,
		BindingRev:     priorBindingRev,
		ModelScope:     leaseModelScope(run.TargetKind, priorModel),
		Source:         LeaseSourceCodexDegradation,
		Reason:         LeaseReasonDegradationConfirm,
		ConstraintID:   LeaseConstraintDegradation,
		PolicyRev:      policy.PolicyRev,
	}
	if targetSlot != nil {
		delInput.SlotID = targetSlot.SlotID
		delInput.BindingRev = targetSlot.BindingRev
		delInput.ModelScope = targetSlot.ModelScope
		delInput.Action = targetSlot.Action
	}

	s.leaseMu.Lock()
	slotRec, _, enqErr := s.outbox.EnqueueDelete(ctx, afterSnap, delInput)
	if enqErr != nil {
		s.leaseMu.Unlock()
		detail["revoke_error"] = enqErr.Error()
		return
	}
	_, flushErr := s.outbox.FlushOutbox(ctx, afterSnap.ServerID, afterSnap.BootID)
	s.leaseMu.Unlock()

	if flushErr != nil {
		detail["revoke_flush_error"] = flushErr.Error()
	}
	run.ActionTaken = ActionTakenLeaseRevoked
	detail["revoked_slot_id"] = slotRec.SlotID

	auditBytes, _ := json.Marshal(map[string]any{
		"run_id":      run.RunID,
		"target_kind": run.TargetKind,
		"target_id":   run.TargetID,
		"slot_id":     slotRec.SlotID,
	})
	_ = s.store.InsertAuditEvent(ctx, codexcontract.AuditEventRecord{
		EventID:      newID("audit"),
		ServerID:     afterSnap.ServerID,
		Category:     "codex_probe",
		Action:       "degradation_lease_revoked",
		ActorSession: strings.TrimSpace(actorSession),
		TargetID:     run.TargetID,
		DetailJSON:   string(auditBytes),
		CreatedAtMS:  nowMS,
	})
}

func (s *Service) executeDiagnosticStep(
	ctx context.Context,
	snap cpaext.AuthoritySnapshot,
	reqDTO cpaext.DiagnosticRunRequestDTO,
) (cpaext.DiagnosticRunResponseDTO, error) {
	body, err := json.Marshal(reqDTO)
	if err != nil {
		return cpaext.DiagnosticRunResponseDTO{}, err
	}
	hdr := http.Header{}
	if snap.BootID != "" {
		hdr.Set(cpaext.BootIDHeader, snap.BootID)
	}
	resp, err := cpaext.DoGuardedWrite(ctx, s.authority, cpaext.WriteGuardSpec{
		Action:                  cpaext.ActionProbeAuto,
		RequiredCapabilities:    []string{cpaext.CapDiagnosticRunV1},
		InstallationID:          snap.InstallationID,
		ConnectionID:            snap.ConnectionID,
		ExpectedServerID:        snap.ServerID,
		ExpectedBootID:          snap.BootID,
		ExpectedConnectionEpoch: cpaext.Uint64Ptr(snap.ConnectionEpoch),
		RequirePersisted:        true,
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
			Body:       string(resp.Body),
		}
	}

	var out cpaext.DiagnosticRunResponseDTO
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return cpaext.DiagnosticRunResponseDTO{}, fmt.Errorf("codexprobe: decode diagnostic-runs response: %w", err)
	}

	// 若 CPA 返回 202 pending/running，按原诊断 ID 轮询直至终态。
	pollID := firstNonEmpty(out.ID, reqDTO.RunID+"-"+reqDTO.StepID)
	for attempts := 0; (out.Status == cpaext.DiagnosticStatusPending || out.Status == cpaext.DiagnosticStatusRunning) && attempts < s.pollMaxAttempts; attempts++ {
		timer := time.NewTimer(s.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return out, ctx.Err()
		case <-s.stopCh:
			timer.Stop()
			return out, context.Canceled
		case <-timer.C:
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
				Body:       string(pollResp.Body),
			}
		}
		var next cpaext.DiagnosticRunResponseDTO
		if err := json.Unmarshal(pollResp.Body, &next); err != nil {
			return out, fmt.Errorf("codexprobe: decode diagnostic-runs poll response: %w", err)
		}
		out = next
	}

	return out, nil
}

func (s *Service) fetchRoutingTargets(ctx context.Context) ([]cpaext.RoutingTargetDTO, error) {
	if s == nil || s.authority == nil {
		return nil, nil
	}
	resp, err := s.authority.Do(ctx, cpaext.ManagementRequest{
		Method: http.MethodGet,
		Path:   cpaRoutingTargetsPath,
	})
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, err
	}
	var dto cpaext.RoutingTargetsDTO
	if err := json.Unmarshal(resp.Body, &dto); err != nil {
		return nil, err
	}
	return dto.Targets, nil
}

func (s *Service) lookupRemoteSlotSuppression(ctx context.Context, bootID, slotID string) (bool, string, bool) {
	if s == nil || s.authority == nil {
		return false, "", false
	}
	hdr := http.Header{}
	if bootID != "" {
		hdr.Set(cpaext.BootIDHeader, bootID)
	}
	resp, err := s.authority.Do(ctx, cpaext.ManagementRequest{
		Method:  http.MethodGet,
		Path:    cpaRuntimeOverridesPath,
		Headers: hdr,
	})
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, "", false
	}
	var list cpaext.RuntimeOverrideListResponseDTO
	if err := json.Unmarshal(resp.Body, &list); err != nil {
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
	if strings.EqualFold(strings.TrimSpace(targetKind), "auth") {
		return "*"
	}
	if trimmed := strings.TrimSpace(model); trimmed != "" {
		return trimmed
	}
	return "*"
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
