// Package extcodex 实现 /api/v2/extensions/codex/* 统一 HTTP 控制器，
// 暴露 http.Handler 供 extmount.Router.CodexHandler 直接挂载。
package extcodex

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexcontract"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/codexprobe"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

const (
	maxCodexRequestBodyBytes int64 = 1 << 20 // 1 MiB
	defaultListLimit               = 50
	maxListLimit                   = 500
)

// Handler 统一处理全部 /api/v2/extensions/codex/* 子路由请求，
// 仅依赖 codexcontract.ActivationService、codexcontract.ProbeService 与 cpaext.GatewayExtensionAuthority。
type Handler struct {
	authority  cpaext.GatewayExtensionAuthority
	activation codexcontract.ActivationService
	probe      codexcontract.ProbeService
}

// NewHandler 构造 Wave 2 Codex 激活与降智检测 HTTP 控制器（可直接赋值给 extmount.Router.CodexHandler）。
func NewHandler(
	authority cpaext.GatewayExtensionAuthority,
	activation codexcontract.ActivationService,
	probe codexcontract.ProbeService,
) *Handler {
	return &Handler{
		authority:  authority,
		activation: activation,
		probe:      probe,
	}
}

// ServeHTTP 实现 http.Handler，按 extmount.SubpathFromContext 分发全部 17 个 Codex 扩展接口。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	subpath := resolveSubpath(r)
	switch {
	case subpath == "codex/activation/settings":
		h.handleActivationSettings(w, r)
	case subpath == "codex/activation/preview":
		h.handleActivationPreview(w, r)
	case subpath == "codex/activation/policies":
		h.handleActivationPoliciesList(w, r)
	case strings.HasPrefix(subpath, "codex/activation/policies/"):
		rawID := strings.TrimPrefix(subpath, "codex/activation/policies/")
		if rawID == "" || strings.Contains(rawID, "/") {
			writeError(w, http.StatusNotFound, "not_found", "unknown codex activation policy route")
			return
		}
		accountID := rawID
		if decoded, err := url.PathUnescape(rawID); err == nil {
			accountID = decoded
		}
		if strings.TrimSpace(accountID) == "" {
			writeError(w, http.StatusBadRequest, "invalid_account_id", "invalid account_id path parameter")
			return
		}
		h.handleActivationPolicyPut(w, r, strings.TrimSpace(accountID))
	case subpath == "codex/activation/logs":
		h.handleActivationLogs(w, r)
	case subpath == "codex/activation/trigger":
		h.handleActivationTrigger(w, r)
	case subpath == "codex/probe/settings":
		h.handleProbeSettings(w, r)
	case subpath == "codex/probe/preview":
		h.handleProbePreview(w, r)
	case subpath == "codex/probe/run":
		h.handleProbeRun(w, r)
	case subpath == "codex/probe/batch":
		h.handleProbeBatch(w, r)
	case subpath == "codex/probe/runs":
		h.handleProbeRunsList(w, r)
	case strings.HasPrefix(subpath, "codex/probe/runs/"):
		rawID := strings.TrimPrefix(subpath, "codex/probe/runs/")
		if rawID == "" || strings.Contains(rawID, "/") {
			writeError(w, http.StatusNotFound, "not_found", "unknown codex probe run route")
			return
		}
		runID := rawID
		if decoded, err := url.PathUnescape(rawID); err == nil {
			runID = decoded
		}
		if strings.TrimSpace(runID) == "" {
			writeError(w, http.StatusBadRequest, "invalid_run_id", "invalid run_id path parameter")
			return
		}
		h.handleProbeRunGet(w, r, strings.TrimSpace(runID))
	case subpath == "codex/probe/targets":
		h.handleProbeTargets(w, r)
	case subpath == "codex/observations":
		h.handleObservations(w, r)
	case subpath == "codex/coverage":
		h.handleCoverage(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown extension codex route: "+subpath)
	}
}

// GET / PUT /api/v2/extensions/codex/activation/settings
func (h *Handler) handleActivationSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if h == nil || h.activation == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"status":   cpaext.TrialHoldUninitializedStatus,
				"settings": defaultActivationSettings(),
			})
			return
		}
		status, settings, err := h.activation.GetSettings(r.Context())
		if err != nil {
			if isTrialHoldError(err) {
				writeJSON(w, http.StatusOK, map[string]any{
					"status":   cpaext.TrialHoldUninitializedStatus,
					"settings": defaultActivationSettings(),
				})
				return
			}
			writeServiceError(w, err)
			return
		}
		if settings.AllowedPlanTypes == nil {
			settings.AllowedPlanTypes = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":   normalizeReadStatus(status),
			"settings": settings,
		})

	case http.MethodPut:
		if !h.ensureWriteAllowed(w, r) {
			return
		}
		if h == nil || h.activation == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "codex activation service is not initialized")
			return
		}
		var req codexcontract.ActivationSettings
		if err := decodeStrictJSON(w, r, &req); err != nil {
			writeDecodeError(w, err)
			return
		}
		saved, err := h.activation.SaveSettings(r.Context(), req, clientSession(r))
		if err != nil {
			writeServiceError(w, err)
			return
		}
		if saved.AllowedPlanTypes == nil {
			saved.AllowedPlanTypes = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":   "ok",
			"settings": saved,
		})

	default:
		w.Header().Set("Allow", "GET, HEAD, PUT")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

// POST /api/v2/extensions/codex/activation/preview
func (h *Handler) handleActivationPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	var req codexcontract.ActivationSchedulePreviewRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	if h == nil || h.activation == nil {
		writeJSON(w, http.StatusOK, codexcontract.ActivationSchedulePreviewResponse{
			Valid:            false,
			Warnings:         []string{cpaext.TrialHoldUninitializedStatus},
			NextFireTimesMS:  []int64{},
			NextFireTimesISO: []string{},
		})
		return
	}
	res, err := h.activation.PreviewSchedule(r.Context(), req)
	if err != nil {
		if isTrialHoldError(err) {
			writeJSON(w, http.StatusOK, codexcontract.ActivationSchedulePreviewResponse{
				Valid:            false,
				Warnings:         []string{cpaext.TrialHoldUninitializedStatus},
				NextFireTimesMS:  []int64{},
				NextFireTimesISO: []string{},
			})
			return
		}
		writeServiceError(w, err)
		return
	}
	if res.NextFireTimesMS == nil {
		res.NextFireTimesMS = []int64{}
	}
	if res.NextFireTimesISO == nil {
		res.NextFireTimesISO = []string{}
	}
	writeJSON(w, http.StatusOK, res)
}

// GET /api/v2/extensions/codex/activation/policies
func (h *Handler) handleActivationPoliciesList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if h == nil || h.activation == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": cpaext.TrialHoldUninitializedStatus,
			"items":  []codexcontract.AccountPolicy{},
		})
		return
	}
	status, items, err := h.activation.ListAccountPolicies(r.Context())
	if err != nil {
		if isTrialHoldError(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"items":  []codexcontract.AccountPolicy{},
			})
			return
		}
		writeServiceError(w, err)
		return
	}
	if items == nil {
		items = []codexcontract.AccountPolicy{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": normalizeReadStatus(status),
		"items":  items,
	})
}

// PUT /api/v2/extensions/codex/activation/policies/:accountId
func (h *Handler) handleActivationPolicyPut(w http.ResponseWriter, r *http.Request, accountID string) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", "PUT")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if !h.ensureWriteAllowed(w, r) {
		return
	}
	if h == nil || h.activation == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "codex activation service is not initialized")
		return
	}
	var req codexcontract.AccountPolicy
	if err := decodeStrictJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(req.AccountID) == "" {
		req.AccountID = accountID
	} else if strings.TrimSpace(req.AccountID) != accountID {
		writeError(w, http.StatusBadRequest, "account_id_mismatch", "account_id in request body does not match path parameter")
		return
	}
	saved, err := h.activation.SaveAccountPolicy(r.Context(), req, clientSession(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"item":   saved,
	})
}

// GET /api/v2/extensions/codex/activation/logs?account_id=&limit=
func (h *Handler) handleActivationLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	limit, err := parseLimitParam(r, defaultListLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	if h == nil || h.activation == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": cpaext.TrialHoldUninitializedStatus,
			"items":  []codexcontract.ActivationLog{},
		})
		return
	}
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	status, items, err := h.activation.ListLogs(r.Context(), accountID, limit)
	if err != nil {
		if isTrialHoldError(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"items":  []codexcontract.ActivationLog{},
			})
			return
		}
		writeServiceError(w, err)
		return
	}
	if items == nil {
		items = []codexcontract.ActivationLog{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": normalizeReadStatus(status),
		"items":  items,
	})
}

// POST /api/v2/extensions/codex/activation/trigger
func (h *Handler) handleActivationTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if !h.ensureWriteAllowed(w, r) {
		return
	}
	if h == nil || h.activation == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "codex activation service is not initialized")
		return
	}
	var req codexcontract.ActivationTriggerRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	res, err := h.activation.TriggerManual(r.Context(), req, clientSession(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if res.Status == "" {
		res.Status = "ok"
	}
	if res.Results == nil {
		res.Results = []codexcontract.ActivationLog{}
	}
	writeJSON(w, http.StatusOK, res)
}

// GET / PUT /api/v2/extensions/codex/probe/settings
func (h *Handler) handleProbeSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if h == nil || h.probe == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"policy": codexprobe.DefaultProbePolicy(""),
			})
			return
		}
		status, policy, err := h.probe.GetPolicy(r.Context())
		if err != nil {
			if isTrialHoldError(err) {
				writeJSON(w, http.StatusOK, map[string]any{
					"status": cpaext.TrialHoldUninitializedStatus,
					"policy": codexprobe.DefaultProbePolicy(""),
				})
				return
			}
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": normalizeReadStatus(status),
			"policy": policy,
		})

	case http.MethodPut:
		if !h.ensureWriteAllowed(w, r) {
			return
		}
		if h == nil || h.probe == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "codex probe service is not initialized")
			return
		}
		var req codexcontract.ProbePolicyConfig
		if err := decodeStrictJSON(w, r, &req); err != nil {
			writeDecodeError(w, err)
			return
		}
		saved, err := h.probe.SavePolicy(r.Context(), req, clientSession(r))
		if err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
			"policy": saved,
		})

	default:
		w.Header().Set("Allow", "GET, HEAD, PUT")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

// POST /api/v2/extensions/codex/probe/preview
func (h *Handler) handleProbePreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	var req codexcontract.ProbeBudgetPreviewRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	if h == nil || h.probe == nil {
		targets := make([]codexcontract.ProbeBudgetPreviewTarget, 0, len(req.Targets))
		for _, t := range req.Targets {
			targets = append(targets, codexcontract.ProbeBudgetPreviewTarget{
				TargetKind:    t.TargetKind,
				TargetID:      t.TargetID,
				Model:         t.Model,
				CanRun:        false,
				BlockedReason: cpaext.TrialHoldUninitializedStatus,
			})
		}
		writeJSON(w, http.StatusOK, codexcontract.ProbeBudgetPreviewResponse{
			BlockedCount: len(targets),
			Targets:      targets,
		})
		return
	}
	res, err := h.probe.PreviewBudget(r.Context(), req)
	if err != nil {
		if isTrialHoldError(err) {
			writeJSON(w, http.StatusOK, codexcontract.ProbeBudgetPreviewResponse{
				BlockedCount: len(req.Targets),
				Targets:      []codexcontract.ProbeBudgetPreviewTarget{},
			})
			return
		}
		writeServiceError(w, err)
		return
	}
	if res.Targets == nil {
		res.Targets = []codexcontract.ProbeBudgetPreviewTarget{}
	}
	writeJSON(w, http.StatusOK, res)
}

// POST /api/v2/extensions/codex/probe/run
func (h *Handler) handleProbeRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if !h.ensureWriteAllowed(w, r) {
		return
	}
	if h == nil || h.probe == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "codex probe service is not initialized")
		return
	}
	var req codexcontract.ProbeTriggerRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	item, err := h.probe.RunSingleProbe(r.Context(), req, clientSession(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"item":   item,
	})
}

// POST /api/v2/extensions/codex/probe/batch
func (h *Handler) handleProbeBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if !h.ensureWriteAllowed(w, r) {
		return
	}
	if h == nil || h.probe == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "codex probe service is not initialized")
		return
	}
	var req codexcontract.ProbeBatchTriggerRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	items, err := h.probe.RunBatchProbe(r.Context(), req, clientSession(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if items == nil {
		items = []codexcontract.ProbeRunRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"items":  items,
	})
}

// GET /api/v2/extensions/codex/probe/runs?target_id=&limit=
func (h *Handler) handleProbeRunsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	limit, err := parseLimitParam(r, defaultListLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	if h == nil || h.probe == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": cpaext.TrialHoldUninitializedStatus,
			"items":  []codexcontract.ProbeRunRecord{},
		})
		return
	}
	targetID := strings.TrimSpace(r.URL.Query().Get("target_id"))
	status, items, err := h.probe.ListRuns(r.Context(), targetID, limit)
	if err != nil {
		if isTrialHoldError(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"items":  []codexcontract.ProbeRunRecord{},
			})
			return
		}
		writeServiceError(w, err)
		return
	}
	if items == nil {
		items = []codexcontract.ProbeRunRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": normalizeReadStatus(status),
		"items":  items,
	})
}

// GET /api/v2/extensions/codex/probe/runs/:runId
func (h *Handler) handleProbeRunGet(w http.ResponseWriter, r *http.Request, runID string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if h == nil || h.probe == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": cpaext.TrialHoldUninitializedStatus,
			"item":   nil,
		})
		return
	}
	status, item, err := h.probe.GetRun(r.Context(), runID)
	if err != nil {
		if isTrialHoldError(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"item":   nil,
			})
			return
		}
		writeServiceError(w, err)
		return
	}
	normStatus := normalizeReadStatus(status)
	if normStatus == cpaext.TrialHoldUninitializedStatus {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": cpaext.TrialHoldUninitializedStatus,
			"item":   nil,
		})
		return
	}
	if item == nil {
		writeError(w, http.StatusNotFound, "not_found", "probe run not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": normStatus,
		"item":   item,
	})
}

// GET /api/v2/extensions/codex/probe/targets
func (h *Handler) handleProbeTargets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if h == nil || h.probe == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": cpaext.TrialHoldUninitializedStatus,
			"items":  []codexcontract.TargetDegradationSummary{},
		})
		return
	}
	status, items, err := h.probe.ListTargetSummaries(r.Context())
	if err != nil {
		if isTrialHoldError(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"items":  []codexcontract.TargetDegradationSummary{},
			})
			return
		}
		writeServiceError(w, err)
		return
	}
	if items == nil {
		items = []codexcontract.TargetDegradationSummary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": normalizeReadStatus(status),
		"items":  items,
	})
}

// GET /api/v2/extensions/codex/observations?target_id=&limit=
func (h *Handler) handleObservations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	limit, err := parseLimitParam(r, defaultListLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	if h == nil || h.probe == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": cpaext.TrialHoldUninitializedStatus,
			"items":  []codexcontract.ResponseObservationRecord{},
		})
		return
	}
	targetID := strings.TrimSpace(r.URL.Query().Get("target_id"))
	status, items, err := h.probe.ListObservations(r.Context(), targetID, limit)
	if err != nil {
		if isTrialHoldError(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"items":  []codexcontract.ResponseObservationRecord{},
			})
			return
		}
		writeServiceError(w, err)
		return
	}
	if items == nil {
		items = []codexcontract.ResponseObservationRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": normalizeReadStatus(status),
		"items":  items,
	})
}

// GET /api/v2/extensions/codex/coverage?limit=
func (h *Handler) handleCoverage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	limit, err := parseLimitParam(r, defaultListLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	if h == nil || h.probe == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": cpaext.TrialHoldUninitializedStatus,
			"items":  []codexcontract.CoverageWindowRecord{},
		})
		return
	}
	status, items, err := h.probe.ListCoverageWindows(r.Context(), limit)
	if err != nil {
		if isTrialHoldError(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"items":  []codexcontract.CoverageWindowRecord{},
			})
			return
		}
		writeServiceError(w, err)
		return
	}
	if items == nil {
		items = []codexcontract.CoverageWindowRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": normalizeReadStatus(status),
		"items":  items,
	})
}

func (h *Handler) ensureWriteAllowed(w http.ResponseWriter, r *http.Request) bool {
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		writeTrialHold503(w)
		return false
	}
	if h != nil && h.authority != nil {
		allowed, reason := h.authority.WriteAllowed(r.Context())
		if !allowed {
			writeNotAllowedReason(w, reason)
			return false
		}
	}
	return true
}

func writeNotAllowedReason(w http.ResponseWriter, reason string) {
	trimmed := strings.TrimSpace(reason)
	switch trimmed {
	case cpaext.TrialHoldUninitializedStatus, cpaext.ReasonTrialHoldActive:
		writeTrialHold503(w)
	case cpaext.ReasonInstallationIncomplete:
		writeError(w, http.StatusPreconditionRequired, cpaext.ReasonInstallationIncomplete, "installation must complete before mutating codex extensions")
	case cpaext.ReasonIdentityNotPersisted, cpaext.ReasonServerIDMismatch:
		writeError(w, http.StatusConflict, trimmed, "gateway server identity validation failed: "+trimmed)
	case cpaext.ReasonExtensionsUnsupported:
		writeError(w, http.StatusNotImplemented, trimmed, "connected CPA gateway does not support v8 extensions")
	default:
		if trimmed == "" {
			trimmed = "gateway extension writes are currently disabled"
		}
		writeError(w, http.StatusForbidden, "read_only", trimmed)
	}
}

func writeServiceError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	if errors.Is(err, codexprobe.ErrWriteFrozen) || errors.Is(err, codexprobe.ErrTrialHoldUninitialized) {
		writeTrialHold503(w)
		return
	}
	var wna *codexprobe.WriteNotAllowedError
	if errors.As(err, &wna) {
		writeNotAllowedReason(w, wna.Reason)
		return
	}
	if errors.Is(err, codexprobe.ErrBudgetExhausted) {
		writeError(w, http.StatusTooManyRequests, "budget_exhausted", err.Error())
		return
	}
	if errors.Is(err, codexprobe.ErrInvalidRequest) {
		writeError(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	if errors.Is(err, codexprobe.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if errors.Is(err, cpaext.ErrGenerationMismatch) || errors.Is(err, cpaext.ErrIdentityNotPersisted) {
		writeError(w, http.StatusConflict, "generation_mismatch", err.Error())
		return
	}
	if errors.Is(err, cpaext.ErrAuthorityNotConfigured) {
		writeError(w, http.StatusServiceUnavailable, cpaext.ReasonAuthorityUnconfigured, err.Error())
		return
	}

	var statusErr interface{ HTTPStatus() int }
	if errors.As(err, &statusErr) && statusErr.HTTPStatus() > 0 {
		writeError(w, statusErr.HTTPStatus(), "codex_service_error", err.Error())
		return
	}

	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "trial_hold") || strings.Contains(lower, "write_frozen") || strings.Contains(lower, "write freeze"):
		writeTrialHold503(w)
	case strings.Contains(lower, "budget") || strings.Contains(lower, "throttled"):
		writeError(w, http.StatusTooManyRequests, "budget_exhausted", err.Error())
	case strings.Contains(lower, "not found"):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case strings.Contains(lower, "conflict"):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case strings.Contains(lower, "invalid") || strings.Contains(lower, "required") || strings.Contains(lower, "must be") || strings.Contains(lower, "unsupported"):
		writeError(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
	}
}

func isTrialHoldError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, codexprobe.ErrTrialHoldUninitialized) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), cpaext.TrialHoldUninitializedStatus)
}

func defaultActivationSettings() codexcontract.ActivationSettings {
	return codexcontract.ActivationSettings{
		EmergencyStop:             false,
		Enabled:                   false,
		AllowedPlanTypes:          []string{"plus"},
		DefaultScheduleMode:       codexcontract.ScheduleModeResetFollow,
		DefaultScheduleConfig:     codexcontract.ScheduleConfig{PostResetDelayS: 30},
		DefaultDailyBudget:        2,
		WeeklyUsageCeilingPercent: 95,
		QuietHours:                codexcontract.QuietHoursConfig{},
		Model:                     codexprobe.DefaultProbeModel,
		ReasoningEffort:           "low",
		PostResetDelaySec:         30,
	}
}

func normalizeReadStatus(status string) string {
	trimmed := strings.TrimSpace(status)
	if trimmed == "" {
		return "ok"
	}
	return trimmed
}

func resolveSubpath(r *http.Request) string {
	if sub := extmount.SubpathFromContext(r.Context()); sub != "" {
		return strings.Trim(sub, "/")
	}
	p := strings.Trim(r.URL.Path, "/")
	const marker = "extensions/"
	if idx := strings.Index(p, marker); idx >= 0 {
		return strings.Trim(p[idx+len(marker):], "/")
	}
	return p
}

func clientSession(r *http.Request) string {
	if sess := extmount.ClientSessionFromContext(r.Context()); sess != "" {
		return sess
	}
	return strings.TrimSpace(r.Header.Get(cpaext.HeaderClientSession))
}

func parseLimitParam(r *http.Request, fallback int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return fallback, nil
	}
	val, err := strconv.Atoi(raw)
	if err != nil || val <= 0 {
		return 0, errors.New("limit must be a positive integer")
	}
	if val > maxListLimit {
		val = maxListLimit
	}
	return val, nil
}

var errBodyTooLarge = errors.New("request body exceeds maximum allowed size")

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("request body is required")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCodexRequestBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errBodyTooLarge
		}
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("request body is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCodexRequestBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errBodyTooLarge
		}
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func writeDecodeError(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "request_body_too_large", err.Error())
		return
	}
	writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
}

func writeTrialHold503(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, middleware.TrialHoldErrorCode, middleware.TrialHoldErrorMessage)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{
		"error":   code,
		"message": message,
	})
}
