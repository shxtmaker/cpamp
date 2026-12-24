package codexprobe

import (
	"encoding/json"
	"math"
	"sort"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
)

// IsTopPOk 检查返回的 top_p 是否满足 |response_top_p - 1.0| < 1e-9。
func IsTopPOk(topP *float64) bool {
	if topP == nil {
		return false
	}
	return math.Abs(*topP-1.0) < TopPEpsilon
}

// IsPassiveComparableAnomaly 判断一条被动观测记录是否为有效的默认 top_p 偏离异常：
//   - 仅统计业务流量（business），过滤 activation / probe 主动任务流量；
//   - 若请求由客户端或 payload 规则显式指定了自定义 top_p（client / payload_rule），永不误报；
//   - 即使 HTTP 200 OK 且零 5xx 错误，只要可比对且 |response_top_p - 1.0| >= 1e-9 即为有效异常。
func IsPassiveComparableAnomaly(obs codexcontract.ResponseObservationRecord) bool {
	if obs.TrafficKind != "" && !strings.EqualFold(strings.TrimSpace(obs.TrafficKind), cpaext.TrafficKindBusiness) {
		return false
	}
	src := strings.ToLower(strings.TrimSpace(obs.RequestTopPSource))
	if src != "" && src != cpaext.TopPSourceDefault {
		return false
	}
	if !obs.TopPComparable {
		return false
	}
	if obs.ResponseTopP != nil {
		return math.Abs(*obs.ResponseTopP-1.0) >= TopPEpsilon
	}
	return obs.TopPAnomalous
}

// NormalizeAudioReply 规范化模型对音频探针的回复文本（去首尾空白与标点后转大写）。
func NormalizeAudioReply(reply string) string {
	trimmed := strings.TrimSpace(reply)
	trimmed = strings.Trim(trimmed, " \t\r\n.,!?:;\"'`()[]{}")
	return strings.ToUpper(trimmed)
}

// ResolveAudioCapability 按以下优先级解析目标模型是否具备音频输入能力：
//  1. 请求目标显式覆盖 target.AudioCapable；
//  2. CPA /v8/management/routing/targets 中目标模型声明的 input_modalities（非空时以是否含 "audio" 为准）；
//  3. 策略配置的 policy.AudioCapableModels 目录与默认内置目录（默认包含 gpt-6.3-astra）。
func ResolveAudioCapability(
	target codexcontract.ProbeTargetSpec,
	model string,
	policy codexcontract.ProbePolicyConfig,
	routingTargets []cpaext.RoutingTargetDTO,
) bool {
	if target.AudioCapable != nil {
		return *target.AudioCapable
	}

	normModel := strings.TrimSpace(model)
	if normModel == "" {
		normModel = firstNonEmpty(policy.DefaultModel, DefaultProbeModel)
	}

	// 优先查询 CPA 路由目标声明的模型输入模态。
	for _, rt := range routingTargets {
		if !strings.EqualFold(strings.TrimSpace(rt.TargetKind), target.TargetKind) ||
			strings.TrimSpace(rt.TargetID) != target.TargetID {
			continue
		}
		for _, m := range rt.Models {
			if !modelMatchesNameOrAlias(normModel, m.Name, m.Alias) {
				continue
			}
			if len(m.InputModalities) > 0 {
				for _, mod := range m.InputModalities {
					if strings.EqualFold(strings.TrimSpace(mod), "audio") {
						return true
					}
				}
				return false
			}
		}
	}

	// 检查策略配置的 AudioCapableModels：若显式传入非 nil 列表（含空切片 []string{}），
	// 严格以管理员配置为准；仅在 policy.AudioCapableModels == nil 时回退默认内置目录（gpt-6.3-astra）。
	if policy.AudioCapableModels != nil {
		for _, configured := range policy.AudioCapableModels {
			if modelMatchesCatalogEntry(normModel, configured) {
				return true
			}
		}
		return false
	}

	// 默认内置音频能力目录包含 gpt-6.3-astra。
	return modelMatchesCatalogEntry(normModel, DefaultProbeModel)
}

// TextStepEvaluation 描述步骤 1（文本 top_p 探针）的分级结果。
type TextStepEvaluation struct {
	StepStatus string
	TopP       *float64
	TopPOk     *bool
	HTTPStatus int
	ErrorCode  string
	ErrorMsg   string
}

// ClassifyTextStep 对步骤 1（文本 top_p 探针）的 CPA 响应进行分级。
func ClassifyTextStep(resp cpaext.DiagnosticRunResponseDTO, callErr error) TextStepEvaluation {
	if callErr != nil {
		return TextStepEvaluation{
			StepStatus: TextStepStatusTransportOrAuth,
			ErrorCode:  "transport_error",
			ErrorMsg:   callErr.Error(),
		}
	}
	if strings.EqualFold(resp.Status, cpaext.DiagnosticStatusYielded) {
		return TextStepEvaluation{
			StepStatus: TextStepStatusYielded,
			HTTPStatus: resp.InnerHTTPStatus,
			ErrorCode:  "yielded",
			ErrorMsg:   firstNonEmpty(resp.YieldedReason, resp.ErrorMessage),
		}
	}

	inner := resp.InnerHTTPStatus
	if isTransportOrAuthHTTPStatus(inner) ||
		isTransportOrAuthError(resp.ErrorCode, resp.ErrorMessage) {
		return TextStepEvaluation{
			StepStatus: TextStepStatusTransportOrAuth,
			HTTPStatus: inner,
			ErrorCode:  firstNonEmpty(resp.ErrorCode, "transport_or_auth_error"),
			ErrorMsg:   resp.ErrorMessage,
		}
	}

	if resp.Status != "" && !strings.EqualFold(resp.Status, cpaext.DiagnosticStatusSucceeded) {
		return TextStepEvaluation{
			StepStatus: TextStepStatusTransportOrAuth,
			HTTPStatus: inner,
			ErrorCode:  firstNonEmpty(resp.ErrorCode, resp.Status),
			ErrorMsg:   resp.ErrorMessage,
		}
	}

	if inner == 0 {
		inner = 200
	}
	eval := TextStepEvaluation{
		HTTPStatus: inner,
	}
	if resp.Observation != nil && resp.Observation.ResponseTopP != nil {
		v := *resp.Observation.ResponseTopP
		ok := IsTopPOk(&v)
		eval.TopP = &v
		eval.TopPOk = &ok
		if ok {
			eval.StepStatus = TextStepStatusOK
		} else {
			eval.StepStatus = TextStepStatusTopPAnomalous
		}
		return eval
	}

	eval.StepStatus = TextStepStatusTopPMissing
	return eval
}

// AudioStepEvaluation 描述步骤 2（能力感知音频探针）的分级结果。
type AudioStepEvaluation struct {
	StepStatus string
	Reply      string
	HTTPStatus int
	ErrorCode  string
	ErrorMsg   string
}

// ClassifyAudioStep 按目标模型 audio_capable 能力标志对步骤 2（音频探针）进行分级：
//   - 超时 / 401 / 403 / 429 / 5xx -> transport_or_auth_error（绝不混同于降智）；
//   - 目标未声明支持 audio 且返回 400/415/422 或模态拒收 -> audio_unsupported（绝不判降智）；
//   - 目标已声明支持 audio（如 gpt-6.3-astra）：
//   - HTTP 200 且规范化回复 == "BEEP" -> ok；
//   - HTTP 400/415/422、音频模态拒收错误、或回复 != "BEEP"（如 SILENCE/拒答/乱码）-> audio_degraded。
func ClassifyAudioStep(audioCapable bool, resp cpaext.DiagnosticRunResponseDTO, callErr error) AudioStepEvaluation {
	if callErr != nil {
		return AudioStepEvaluation{
			StepStatus: codexcontract.AudioStatusTransportOrAuthErr,
			ErrorCode:  "transport_error",
			ErrorMsg:   callErr.Error(),
		}
	}
	if strings.EqualFold(resp.Status, cpaext.DiagnosticStatusYielded) {
		return AudioStepEvaluation{
			StepStatus: codexcontract.AudioStatusSkipped,
			HTTPStatus: resp.InnerHTTPStatus,
			ErrorCode:  "yielded",
			ErrorMsg:   firstNonEmpty(resp.YieldedReason, resp.ErrorMessage),
		}
	}

	inner := resp.InnerHTTPStatus
	reply := strings.TrimSpace(resp.ResponseText)

	// 1. 优先按 HTTP 状态码识别鉴权/限流/超时/服务端错误，永不混同降智。
	if isTransportOrAuthHTTPStatus(inner) {
		return AudioStepEvaluation{
			StepStatus: codexcontract.AudioStatusTransportOrAuthErr,
			Reply:      reply,
			HTTPStatus: inner,
			ErrorCode:  firstNonEmpty(resp.ErrorCode, "transport_or_auth_error"),
			ErrorMsg:   resp.ErrorMessage,
		}
	}

	// 2. 400 / 415 / 422 或显式音频模态拒收错误，按 audioCapable 分级判定（优先于宽松关键词匹配）。
	if inner == 400 || inner == 415 || inner == 422 || isAudioModalityRejectionError(resp.ErrorCode, resp.ErrorMessage) {
		status := codexcontract.AudioStatusUnsupported
		if audioCapable {
			status = codexcontract.AudioStatusDegraded
		}
		return AudioStepEvaluation{
			StepStatus: status,
			Reply:      reply,
			HTTPStatus: inner,
			ErrorCode:  firstNonEmpty(resp.ErrorCode, "audio_modality_rejected"),
			ErrorMsg:   resp.ErrorMessage,
		}
	}

	// 3. 无 400/415/422 状态码时的底层传输/鉴权错误关键词兜底。
	if isTransportOrAuthError(resp.ErrorCode, resp.ErrorMessage) {
		return AudioStepEvaluation{
			StepStatus: codexcontract.AudioStatusTransportOrAuthErr,
			Reply:      reply,
			HTTPStatus: inner,
			ErrorCode:  firstNonEmpty(resp.ErrorCode, "transport_or_auth_error"),
			ErrorMsg:   resp.ErrorMessage,
		}
	}

	if resp.Status != "" && !strings.EqualFold(resp.Status, cpaext.DiagnosticStatusSucceeded) {
		return AudioStepEvaluation{
			StepStatus: codexcontract.AudioStatusTransportOrAuthErr,
			Reply:      reply,
			HTTPStatus: inner,
			ErrorCode:  firstNonEmpty(resp.ErrorCode, resp.Status),
			ErrorMsg:   resp.ErrorMessage,
		}
	}

	if inner == 0 {
		inner = 200
	}
	if !audioCapable {
		// 非音频模型若未提前跳过但偶然返回 200：仅在正常 BEEP 时记 ok，否则 audio_unsupported。
		if NormalizeAudioReply(reply) == "BEEP" {
			return AudioStepEvaluation{
				StepStatus: codexcontract.AudioStatusOK,
				Reply:      reply,
				HTTPStatus: inner,
			}
		}
		return AudioStepEvaluation{
			StepStatus: codexcontract.AudioStatusUnsupported,
			Reply:      reply,
			HTTPStatus: inner,
		}
	}

	if inner >= 200 && inner < 300 && NormalizeAudioReply(reply) == "BEEP" {
		return AudioStepEvaluation{
			StepStatus: codexcontract.AudioStatusOK,
			Reply:      reply,
			HTTPStatus: inner,
		}
	}

	return AudioStepEvaluation{
		StepStatus: codexcontract.AudioStatusDegraded,
		Reply:      reply,
		HTTPStatus: inner,
		ErrorCode:  "audio_reply_mismatch",
		ErrorMsg:   "expected BEEP reply for dual-tone audio probe",
	}
}

// IsActiveProbeAnomalous 判断单次主动探针是否检出降智异常（top_p 偏离或音频降级）。
func IsActiveProbeAnomalous(run codexcontract.ProbeRunRecord) bool {
	if run.TextTopPOk != nil && !*run.TextTopPOk {
		return true
	}
	if run.TextStepStatus == TextStepStatusTopPAnomalous {
		return true
	}
	if run.AudioCapable && run.AudioStepStatus == codexcontract.AudioStatusDegraded {
		return true
	}
	return false
}

// IsActiveProbeHealthy 判断单次主动探针是否完全健康（满足恢复门槛）。
func IsActiveProbeHealthy(run codexcontract.ProbeRunRecord) bool {
	if run.TextTopPOk == nil || !*run.TextTopPOk {
		return false
	}
	if run.AudioCapable {
		return run.AudioStepStatus == codexcontract.AudioStatusOK
	}
	return run.AudioStepStatus == codexcontract.AudioStatusSkipped ||
		run.AudioStepStatus == codexcontract.AudioStatusUnsupported ||
		run.AudioStepStatus == codexcontract.AudioStatusOK ||
		run.AudioStepStatus == ""
}

// IsActiveProbeTransportError 判断单次主动探针是否因传输/鉴权/限流失败而非质量信号。
func IsActiveProbeTransportError(run codexcontract.ProbeRunRecord) bool {
	if IsActiveProbeAnomalous(run) {
		return false
	}
	if run.TextStepStatus == TextStepStatusTransportOrAuth || run.TextStepStatus == TextStepStatusYielded {
		return true
	}
	if run.AudioCapable && run.AudioStepStatus == codexcontract.AudioStatusTransportOrAuthErr {
		return true
	}
	return false
}

// QualityGateOutcome 描述解耦 HTTP 失败率后的质量确认门禁判定结果。
type QualityGateOutcome struct {
	Verdict           string
	Reason            string
	ConfirmedDegraded bool
	Recovered         bool
}

// EvaluateQualityGate 执行解耦 25% HTTP 错误率的质量确认门禁（v2.2 第 6.2 节）：
//   - 条件 (a)：3h 窗口内存在可比对被动 top_p 异常（且晚于最近一次健康探针）+ 本次独立主动探针检出异常 -> confirmed_degraded；
//   - 条件 (b)：3h 窗口内存在与本次 run_id 不同的连续前一次独立主动探针异常 + 本次异常 -> confirmed_degraded；
//   - 恢复条件：本次主动探针返回 top_p == 1.0 且（非音频模型或 audio == ok），且无更新的被动异常 -> normal + Recovered=true；
//   - 传输/鉴权/429/5xx 错误 -> transport_or_auth_error，永不触发降智或误撤租约。
func EvaluateQualityGate(
	nowMS int64,
	currentRun codexcontract.ProbeRunRecord,
	priorRuns []codexcontract.ProbeRunRecord,
	recentObs []codexcontract.ResponseObservationRecord,
) QualityGateOutcome {
	windowStartMS := nowMS - ConfirmationWindowMS

	// 按时间戳降序整理 3h 窗口内的历史已完成质量探针（排除当前 run_id 与未完成/跳过记录）。
	filteredRuns := make([]codexcontract.ProbeRunRecord, 0, len(priorRuns))
	for _, r := range priorRuns {
		if r.RunID == "" || r.RunID == currentRun.RunID {
			continue
		}
		if r.Status == RunStatusRunning || r.Status == RunStatusSkipped {
			continue
		}
		if !sameTarget(currentRun.TargetKind, currentRun.TargetID, r.TargetKind, r.TargetID) {
			continue
		}
		if currentRun.BindingRev != "" && r.BindingRev != "" && currentRun.BindingRev != r.BindingRev {
			continue
		}
		ts := runEffectiveTimestampMS(r)
		if ts < windowStartMS || ts > nowMS {
			continue
		}
		filteredRuns = append(filteredRuns, r)
	}
	sort.Slice(filteredRuns, func(i, j int) bool {
		return runEffectiveTimestampMS(filteredRuns[i]) > runEffectiveTimestampMS(filteredRuns[j])
	})

	// 定位最近一次质量明确的探针（跳过 transport_or_auth_error / unknown）以及最近一次健康探针时间。
	var lastQualityRun *codexcontract.ProbeRunRecord
	var lastHealthyAtMS int64
	for i := range filteredRuns {
		r := &filteredRuns[i]
		if IsActiveProbeAnomalous(*r) || IsActiveProbeHealthy(*r) {
			if lastQualityRun == nil {
				lastQualityRun = r
			}
		}
		if IsActiveProbeHealthy(*r) && lastHealthyAtMS == 0 {
			lastHealthyAtMS = runEffectiveTimestampMS(*r)
		}
	}

	// 情况 1：本次主动探针检出降智异常（top_p != 1.0 或 audio_degraded）。
	if IsActiveProbeAnomalous(currentRun) {
		// 条件 (a)：3h 内（且晚于最近健康探针）存在可比对被动 top_p 异常。
		for _, obs := range recentObs {
			if obs.ObservedAtMS < windowStartMS || obs.ObservedAtMS > nowMS {
				continue
			}
			if lastHealthyAtMS > 0 && obs.ObservedAtMS <= lastHealthyAtMS {
				continue
			}
			if !observationMatchesTarget(obs, currentRun.TargetKind, currentRun.TargetID) {
				continue
			}
			if IsPassiveComparableAnomaly(obs) {
				return QualityGateOutcome{
					Verdict:           codexcontract.ProbeVerdictConfirmedDegraded,
					Reason:            "passive_anomaly_confirmed_by_active_probe",
					ConfirmedDegraded: true,
				}
			}
		}

		// 条件 (b)：3h 窗口内与本次 run_id 不同的前一次连续主动探针同样检出异常。
		if lastQualityRun != nil && lastQualityRun.RunID != currentRun.RunID && IsActiveProbeAnomalous(*lastQualityRun) {
			return QualityGateOutcome{
				Verdict:           codexcontract.ProbeVerdictConfirmedDegraded,
				Reason:            "two_consecutive_active_probe_anomalies_within_3h",
				ConfirmedDegraded: true,
			}
		}

		return QualityGateOutcome{
			Verdict: codexcontract.ProbeVerdictSuspected,
			Reason:  singleAnomalyReason(currentRun),
		}
	}

	// 情况 2：本次主动探针完全健康（top_p == 1.0 且音频 ok/skipped）。
	if IsActiveProbeHealthy(currentRun) {
		probeStartMS := currentRun.StartedAtMS
		if probeStartMS <= 0 {
			probeStartMS = nowMS
		}
		for _, obs := range recentObs {
			if obs.ObservedAtMS > probeStartMS &&
				observationMatchesTarget(obs, currentRun.TargetKind, currentRun.TargetID) &&
				IsPassiveComparableAnomaly(obs) {
				return QualityGateOutcome{
					Verdict: codexcontract.ProbeVerdictSuspected,
					Reason:  "newer_passive_anomaly_observed_after_probe",
				}
			}
		}
		return QualityGateOutcome{
			Verdict:   codexcontract.ProbeVerdictNormal,
			Reason:    "active_probe_healthy",
			Recovered: true,
		}
	}

	// 情况 3：传输/鉴权/429/5xx 错误。
	if IsActiveProbeTransportError(currentRun) {
		return QualityGateOutcome{
			Verdict: codexcontract.ProbeVerdictTransportOrAuthError,
			Reason:  "transport_or_auth_error",
		}
	}

	return QualityGateOutcome{
		Verdict: codexcontract.ProbeVerdictUnknown,
		Reason:  "inconclusive_probe_result",
	}
}

// ComputeTargetDegradationSummary 聚合单个目标在 3h 窗口内的被动观测、主动探针与租约槽位状态，生成面板徽章摘要。
func ComputeTargetDegradationSummary(
	nowMS int64,
	targetKind, targetID, bindingRev, displayName, model string,
	runs []codexcontract.ProbeRunRecord,
	observations []codexcontract.ResponseObservationRecord,
	activeLease *extquota.LeaseSlotRecord,
) codexcontract.TargetDegradationSummary {
	windowStartMS := nowMS - ConfirmationWindowMS

	sortedRuns := append([]codexcontract.ProbeRunRecord(nil), runs...)
	sort.Slice(sortedRuns, func(i, j int) bool {
		return runEffectiveTimestampMS(sortedRuns[i]) > runEffectiveTimestampMS(sortedRuns[j])
	})

	sortedObs := append([]codexcontract.ResponseObservationRecord(nil), observations...)
	sort.Slice(sortedObs, func(i, j int) bool {
		return sortedObs[i].ObservedAtMS > sortedObs[j].ObservedAtMS
	})

	summary := codexcontract.TargetDegradationSummary{
		TargetKind:  targetKind,
		TargetID:    targetID,
		BindingRev:  bindingRev,
		DisplayName: displayName,
		Model:       model,
		Badge:       codexcontract.DegradationBadgeUnknown,
	}

	// 统计 3h 窗口内不同 run_id 的主动异常次数。
	seenAnomalousRuns := make(map[string]bool)
	var latestCompletedRun *codexcontract.ProbeRunRecord
	var latestQualityRun *codexcontract.ProbeRunRecord
	for i := range sortedRuns {
		r := &sortedRuns[i]
		hydrateSuppressedReason(r)
		if r.Status == RunStatusRunning || r.Status == RunStatusSkipped {
			continue
		}
		if latestCompletedRun == nil {
			latestCompletedRun = r
		}
		if latestQualityRun == nil && (r.Verdict == codexcontract.ProbeVerdictConfirmedDegraded ||
			r.Verdict == codexcontract.ProbeVerdictSuspected ||
			r.Verdict == codexcontract.ProbeVerdictNormal) {
			latestQualityRun = r
		}
		ts := runEffectiveTimestampMS(*r)
		if ts >= windowStartMS && ts <= nowMS && IsActiveProbeAnomalous(*r) {
			seenAnomalousRuns[r.RunID] = true
		}
	}
	summary.ActiveAnomalyCount3H = len(seenAnomalousRuns)

	// 统计 3h 窗口内的可比对被动异常数并获取最新被动观测。
	var latestObs *codexcontract.ResponseObservationRecord
	var latestPassiveAnomalyMS int64
	for i := range sortedObs {
		o := &sortedObs[i]
		if latestObs == nil {
			latestObs = o
		}
		if o.ObservedAtMS >= windowStartMS && o.ObservedAtMS <= nowMS && IsPassiveComparableAnomaly(*o) {
			summary.PassiveAnomalyCount++
			if o.ObservedAtMS > latestPassiveAnomalyMS {
				latestPassiveAnomalyMS = o.ObservedAtMS
			}
		}
	}

	// 回填元数据（优先取最新时间戳来源）。
	var runTS, obsTS int64
	if latestCompletedRun != nil {
		runTS = runEffectiveTimestampMS(*latestCompletedRun)
		summary.LatestRunID = latestCompletedRun.RunID
		summary.LastProbedAtMS = runTS
		summary.LatestTopP = latestCompletedRun.TextTopP
		summary.LatestAudioStatus = latestCompletedRun.AudioStepStatus
		summary.ServiceTier = latestCompletedRun.ServiceTier
		summary.SafetyBufferingEnabled = latestCompletedRun.SafetyBufferingEnabled
		summary.SafetyBufferingFastModel = latestCompletedRun.SafetyBufferingFastModel
		summary.CFRayPop = latestCompletedRun.CFRayPop
		summary.ActiveAction = latestCompletedRun.ActionTaken
		summary.SuppressedReason = latestCompletedRun.SuppressedReason
		if summary.Model == "" {
			summary.Model = latestCompletedRun.Model
		}
		if summary.DisplayName == "" {
			summary.DisplayName = latestCompletedRun.DisplayName
		}
		if summary.BindingRev == "" {
			summary.BindingRev = latestCompletedRun.BindingRev
		}
	}
	if latestObs != nil {
		obsTS = latestObs.ObservedAtMS
		summary.LastObservedAtMS = obsTS
		if summary.Model == "" {
			summary.Model = firstNonEmpty(latestObs.Model, latestObs.ResponseModel)
		}
		if obsTS >= runTS {
			if latestObs.ResponseTopP != nil {
				summary.LatestTopP = latestObs.ResponseTopP
			}
			if latestObs.ServiceTier != "" {
				summary.ServiceTier = latestObs.ServiceTier
			}
			if latestObs.SafetyBufferingEnabled != nil {
				summary.SafetyBufferingEnabled = latestObs.SafetyBufferingEnabled
			}
			if latestObs.SafetyBufferingFastModel != "" {
				summary.SafetyBufferingFastModel = latestObs.SafetyBufferingFastModel
			}
			if latestObs.CFRayPop != "" {
				summary.CFRayPop = latestObs.CFRayPop
			}
		}
	}

	// 计算最终徽章状态。
	if latestQualityRun != nil {
		qTS := runEffectiveTimestampMS(*latestQualityRun)
		switch latestQualityRun.Verdict {
		case codexcontract.ProbeVerdictConfirmedDegraded:
			summary.Badge = codexcontract.DegradationBadgeConfirmed
			summary.BadgeReason = singleAnomalyReason(*latestQualityRun)
		case codexcontract.ProbeVerdictNormal:
			if latestPassiveAnomalyMS > qTS {
				summary.Badge = codexcontract.DegradationBadgeSuspected
				summary.BadgeReason = "passive_top_p_anomaly"
			} else {
				summary.Badge = codexcontract.DegradationBadgeNormal
				summary.BadgeReason = "active_probe_healthy"
			}
		case codexcontract.ProbeVerdictSuspected:
			summary.Badge = codexcontract.DegradationBadgeSuspected
			summary.BadgeReason = singleAnomalyReason(*latestQualityRun)
		}
	} else if summary.PassiveAnomalyCount > 0 {
		summary.Badge = codexcontract.DegradationBadgeSuspected
		summary.BadgeReason = "passive_top_p_anomaly"
	} else if latestObs != nil {
		src := strings.ToLower(strings.TrimSpace(latestObs.RequestTopPSource))
		if src != "" && src != cpaext.TopPSourceDefault {
			summary.Badge = codexcontract.DegradationBadgeNormal
			summary.BadgeReason = "custom_request_top_p"
		} else if latestObs.TopPComparable && IsTopPOk(latestObs.ResponseTopP) {
			summary.Badge = codexcontract.DegradationBadgeNormal
			summary.BadgeReason = "passive_top_p_normal"
		}
	}

	// 若 Wave 1 Lease Slot 仓储报告当前存在活跃的 codex_degradation 租约或 R06 抑制，优先同步至摘要。
	if activeLease != nil && activeLease.DesiredState == extquota.LeaseStateActive &&
		(activeLease.LeaseExpiresAtMS == 0 || activeLease.LeaseExpiresAtMS > nowMS) {
		if activeLease.Suppressed {
			summary.ActiveAction = ActionTakenSuppressedNoAlt
			summary.SuppressedReason = firstNonEmpty(activeLease.SuppressedReason, "no_healthy_alternative")
		} else {
			if activeLease.Action == providerquota.AutoActionCooldown {
				summary.ActiveAction = ActionTakenCooldownSwitch
			} else {
				summary.ActiveAction = firstNonEmpty(activeLease.Action, ActionTakenDeprioritize)
			}
			summary.SuppressedReason = ""
		}
	}

	return summary
}

func singleAnomalyReason(run codexcontract.ProbeRunRecord) string {
	topPBad := (run.TextTopPOk != nil && !*run.TextTopPOk) || run.TextStepStatus == TextStepStatusTopPAnomalous
	audioBad := run.AudioCapable && run.AudioStepStatus == codexcontract.AudioStatusDegraded
	switch {
	case topPBad && audioBad:
		return "top_p_and_audio_degraded"
	case topPBad:
		return "top_p_anomalous"
	case audioBad:
		return "audio_degraded"
	default:
		return "quality_degraded"
	}
}

func isTransportOrAuthHTTPStatus(code int) bool {
	return code == 401 || code == 403 || code == 408 || code == 429 || code >= 500
}

func isTransportOrAuthError(errCode, errMsg string) bool {
	codeTrimmed := strings.ToLower(strings.TrimSpace(errCode))
	msgTrimmed := strings.ToLower(strings.TrimSpace(errMsg))
	if codeTrimmed == "eof" || msgTrimmed == "eof" {
		return true
	}
	combined := codeTrimmed + " " + msgTrimmed
	for _, kw := range []string{
		"timeout", "deadline exceeded", "connection refused", "connection reset",
		"unexpected eof", "unauthorized", "forbidden", "rate_limit", "rate limit",
		"usage_limit_reached", "too many requests", "service unavailable",
		"bad gateway", "gateway timeout", "overloaded",
	} {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}

func isAudioModalityRejectionError(errCode, errMsg string) bool {
	combined := strings.ToLower(errCode + " " + errMsg)
	for _, kw := range []string{
		"input_audio", "audio_not_supported", "invalid_audio",
		"unsupported_media_type", "unsupported_content_type",
		"audio modality", "does not support audio", "audio is not supported",
		"modality not supported",
	} {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}

func modelMatchesNameOrAlias(model, name, alias string) bool {
	m := normalizeModelName(model)
	if m == "" {
		return false
	}
	if n := normalizeModelName(name); n != "" && strings.EqualFold(m, n) {
		return true
	}
	if a := normalizeModelName(alias); a != "" && strings.EqualFold(m, a) {
		return true
	}
	return false
}

func modelMatchesCatalogEntry(model, catalogEntry string) bool {
	entry := strings.TrimSpace(catalogEntry)
	if entry == "" {
		return false
	}
	rawModel := strings.TrimSpace(model)
	if strings.EqualFold(rawModel, entry) {
		return true
	}
	baseModel := normalizeModelName(rawModel)
	baseEntry := normalizeModelName(entry)
	return baseModel != "" && baseEntry != "" && strings.EqualFold(baseModel, baseEntry)
}

func normalizeModelName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// 去除可选的分组前缀（@group/<id>/model 或 group:<id>/model）。
	if strings.HasPrefix(s, "@group/") {
		rest := strings.TrimPrefix(s, "@group/")
		if idx := strings.Index(rest, "/"); idx >= 0 {
			s = rest[idx+1:]
		}
	} else if strings.HasPrefix(s, "group:") {
		rest := strings.TrimPrefix(s, "group:")
		if idx := strings.Index(rest, "/"); idx >= 0 {
			s = rest[idx+1:]
		}
	}
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	// 去除末尾思考等级括号后缀（例如 gpt-6.3-astra(low) -> gpt-6.3-astra）。
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, ")") {
		if openIdx := strings.LastIndex(s, "("); openIdx > 0 {
			s = strings.TrimSpace(s[:openIdx])
		}
	}
	return s
}

func sameTarget(kindA, idA, kindB, idB string) bool {
	if strings.TrimSpace(idA) != strings.TrimSpace(idB) {
		return false
	}
	ka := strings.ToLower(strings.TrimSpace(kindA))
	kb := strings.ToLower(strings.TrimSpace(kindB))
	if ka == "" || kb == "" {
		return true
	}
	return ka == kb
}

func observationMatchesTarget(obs codexcontract.ResponseObservationRecord, targetKind, targetID string) bool {
	tid := strings.TrimSpace(targetID)
	if tid == "" {
		return false
	}
	if strings.TrimSpace(obs.TargetID) == tid {
		if obs.TargetKind == "" || targetKind == "" || strings.EqualFold(obs.TargetKind, targetKind) {
			return true
		}
	}
	if strings.EqualFold(targetKind, "auth") && strings.TrimSpace(obs.AuthID) == tid {
		return true
	}
	return false
}

func runEffectiveTimestampMS(r codexcontract.ProbeRunRecord) int64 {
	if r.FinishedAtMS > 0 {
		return r.FinishedAtMS
	}
	if r.StartedAtMS > 0 {
		return r.StartedAtMS
	}
	return r.UpdatedAtMS
}

func parseCFRayPop(cfRay string) string {
	trimmed := strings.TrimSpace(cfRay)
	if idx := strings.LastIndex(trimmed, "-"); idx >= 0 && idx < len(trimmed)-1 {
		return strings.TrimSpace(trimmed[idx+1:])
	}
	return ""
}

func hydrateSuppressedReason(run *codexcontract.ProbeRunRecord) {
	if run == nil || run.SuppressedReason != "" || run.DetailJSON == "" {
		return
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(run.DetailJSON), &detail); err != nil {
		return
	}
	if reason, ok := detail["suppressed_reason"].(string); ok && strings.TrimSpace(reason) != "" {
		run.SuppressedReason = strings.TrimSpace(reason)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
