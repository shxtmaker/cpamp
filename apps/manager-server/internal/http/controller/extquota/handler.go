// Package extquota 提供 /api/v2/extensions/{capabilities,quotas/*,leases*} 的 HTTP 控制器，
// 暴露 http.Handler 供 extmount.Router.QuotaHandler 直接挂载。
package extquota

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	repoext "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/extquota"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/providerquota"
)

const maxControllerBodyBytes = 1 << 20

// ExtensionCapabilitiesResponse 严格对齐 apps/web/src/types/extensions.ts 的扁平顶层 JSON 契约，
// 同时暴露 CPA 原始 capabilities 与 Manager 计算后的 allowed_actions、只读原因、最后确认时间与未决对账计数。
type ExtensionCapabilitiesResponse struct {
	Status                string                                      `json:"status,omitempty"`
	Mode                  cpaext.GatewayMode                          `json:"mode,omitempty"`
	WriteMode             cpaext.WriteMode                            `json:"write_mode,omitempty"`
	Supported             bool                                        `json:"supported"`
	Writable              bool                                        `json:"writable"`
	ReadOnlyReason        string                                      `json:"read_only_reason,omitempty"`
	ReadOnlyReasons       []string                                    `json:"read_only_reasons,omitempty"`
	ServerID              string                                      `json:"server_id,omitempty"`
	IdentityPersisted     bool                                        `json:"identity_persisted,omitempty"`
	BootID                string                                      `json:"boot_id,omitempty"`
	ConnectionEpoch       *uint64                                     `json:"connection_epoch,omitempty"`
	ConnectionEpochStr    string                                      `json:"connection_epoch_str,omitempty"`
	ContractVersion       string                                      `json:"contract_version,omitempty"`
	AppliedRev            uint64                                      `json:"applied_rev,omitempty"`
	AppliedRevStr         string                                      `json:"applied_rev_str,omitempty"`
	Capabilities          []string                                    `json:"capabilities"`
	AllowedActions        []string                                    `json:"allowed_actions"`
	LastConfirmedAtMS     int64                                       `json:"last_confirmed_at_ms,omitempty"`
	PendingReconcileCount int                                         `json:"pending_reconcile_count"`
	OAuthChannels         map[string]cpaext.OAuthChannelCapabilityDTO `json:"oauth_channels,omitempty"`
}

// QuotaQueryRequest 对应 POST /api/v2/extensions/quotas/query 请求体。
type QuotaQueryRequest struct {
	Targets []struct {
		TargetKind string `json:"target_kind"`
		TargetID   string `json:"target_id"`
	} `json:"targets"`
}

// QuotaQueryResponse 对应 GET/POST /api/v2/extensions/quotas/query 响应体。
type QuotaQueryResponse struct {
	Status   string                                `json:"status"`
	ServerID string                                `json:"server_id,omitempty"`
	Items    []providerquota.ProviderQuotaSnapshot `json:"items"`
}

// QuotaRefreshRequest 对应 POST /api/v2/extensions/quotas/refresh 请求体。
type QuotaRefreshRequest struct {
	TargetKind string `json:"target_kind,omitempty"`
	TargetID   string `json:"target_id,omitempty"`
	BindingRev string `json:"binding_rev,omitempty"`
	Source     string `json:"source,omitempty"`
	ScopeKey   string `json:"scope_key,omitempty"`
	Targets    []struct {
		TargetKind string `json:"target_kind"`
		TargetID   string `json:"target_id"`
		BindingRev string `json:"binding_rev,omitempty"`
		Source     string `json:"source,omitempty"`
		ScopeKey   string `json:"scope_key,omitempty"`
	} `json:"targets,omitempty"`
}

// QuotaSecretUpsertRequest corresponds to PUT/POST /api/v2/extensions/quotas/secrets.
type QuotaSecretUpsertRequest struct {
	SecretRefID string `json:"secret_ref_id,omitempty"`
	TargetID    string `json:"target_id"`
	Source      string `json:"source"`
	Secret      string `json:"secret,omitempty"`
	Value       string `json:"value,omitempty"`
	Staged      bool   `json:"staged,omitempty"`
}

// QuotaSecretDeleteRequest 对应 DELETE /api/v2/extensions/quotas/secrets 可选请求体。
type QuotaSecretDeleteRequest struct {
	SecretRefID string `json:"secret_ref_id,omitempty"`
	TargetID    string `json:"target_id,omitempty"`
	Source      string `json:"source,omitempty"`
}

// LeasesListResponse 对应 GET /api/v2/extensions/leases 响应体。
type LeasesListResponse struct {
	Status          string                          `json:"status"`
	ServerID        string                          `json:"server_id,omitempty"`
	ReconcileStatus string                          `json:"reconcile_status,omitempty"`
	Slots           []cpaext.RuntimeOverrideSlotDTO `json:"slots"`
}

// Handler 实现 /api/v2/extensions/{capabilities,quotas/*,leases*} 全部 HTTP 路由。
type Handler struct {
	authority cpaext.GatewayExtensionAuthority
	repo      *repoext.Repository
	service   *providerquota.Service
}

// NewHandler 创建扩展额度与租约 HTTP 控制器（可直接赋值给 extmount.Router.QuotaHandler）。
func NewHandler(authority cpaext.GatewayExtensionAuthority, repo *repoext.Repository, service *providerquota.Service) *Handler {
	return &Handler{
		authority: authority,
		repo:      repo,
		service:   service,
	}
}

// ServeHTTP 实现 http.Handler 接口。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	subpath := resolveSubpath(r)
	switch subpath {
	case "capabilities":
		h.handleCapabilities(w, r)
	case "quotas/query":
		h.handleQuotasQuery(w, r)
	case "quotas/config":
		h.handleQuotasConfig(w, r)
	case "quotas/refresh":
		h.handleQuotasRefresh(w, r)
	case "quotas/secrets":
		h.handleQuotasSecrets(w, r)
	case "leases":
		h.handleLeasesList(w, r)
	case "leases/fence":
		h.handleLeasesFence(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown extension quota route: "+subpath)
	}
}

// GET /api/v2/extensions/capabilities
func (h *Handler) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}

	writeMode := cpaext.WriteModeObserve
	var lastConfirmedAtMS int64
	if h.authority != nil {
		if pa, ok := h.authority.(interface{ WritePolicy() cpaext.WritePolicy }); ok {
			writeMode = pa.WritePolicy().Normalized().Mode
		}
		if ca, ok := h.authority.(interface{ LastConfirmedAtMS() int64 }); ok {
			lastConfirmedAtMS = ca.LastConfirmedAtMS()
		}
	}

	countPending := func(serverID string) int {
		if h.repo == nil {
			return 0
		}
		cnt, err := h.repo.CountPendingReconcile(r.Context(), serverID)
		if err != nil {
			cnt = 0
		}
		if fCnt, fErr := h.repo.CountPendingFenceOps(r.Context(), serverID); fErr == nil {
			cnt += fCnt
		}
		return cnt
	}

	// 60s Trial Hold 写冻结表未建时优雅返回 HTTP 200 + status="trial_hold_uninitialized"。
	if h.repo != nil {
		ready, err := h.repo.SchemaReady(r.Context())
		if err == nil && !ready {
			reasons := []string{cpaext.TrialHoldUninitializedStatus}
			if writeMode != cpaext.WriteModeGuarded {
				reasons = append(reasons, cpaext.ReasonWriteModeObserve)
			}
			writeJSON(w, http.StatusOK, ExtensionCapabilitiesResponse{
				Status:                cpaext.TrialHoldUninitializedStatus,
				Mode:                  cpaext.ModeUnknown,
				WriteMode:             writeMode,
				Supported:             false,
				Writable:              false,
				ReadOnlyReason:        cpaext.TrialHoldUninitializedStatus,
				ReadOnlyReasons:       reasons,
				Capabilities:          []string{},
				AllowedActions:        []string{},
				LastConfirmedAtMS:     lastConfirmedAtMS,
				PendingReconcileCount: 0,
			})
			return
		}
	}

	if h.authority == nil {
		reasons := []string{cpaext.ReasonAuthorityUnconfigured}
		if writeMode != cpaext.WriteModeGuarded {
			reasons = append(reasons, cpaext.ReasonWriteModeObserve)
		}
		writeJSON(w, http.StatusOK, ExtensionCapabilitiesResponse{
			Status:                "unsupported",
			Mode:                  cpaext.ModeUnknown,
			WriteMode:             writeMode,
			Supported:             false,
			Writable:              false,
			ReadOnlyReason:        cpaext.ReasonAuthorityUnconfigured,
			ReadOnlyReasons:       reasons,
			Capabilities:          []string{},
			AllowedActions:        []string{},
			LastConfirmedAtMS:     0,
			PendingReconcileCount: countPending(""),
		})
		return
	}

	snap, err := h.authority.Snapshot(r.Context())
	if err != nil {
		if errors.Is(err, cpaext.ErrAuthorityNotConfigured) {
			reasons := []string{cpaext.ReasonAuthorityUnconfigured}
			if writeMode != cpaext.WriteModeGuarded {
				reasons = append(reasons, cpaext.ReasonWriteModeObserve)
			}
			writeJSON(w, http.StatusOK, ExtensionCapabilitiesResponse{
				Status:                "unsupported",
				Mode:                  snap.Mode,
				WriteMode:             writeMode,
				Supported:             false,
				Writable:              false,
				ReadOnlyReason:        cpaext.ReasonAuthorityUnconfigured,
				ReadOnlyReasons:       reasons,
				Capabilities:          []string{},
				AllowedActions:        []string{},
				LastConfirmedAtMS:     lastConfirmedAtMS,
				PendingReconcileCount: countPending(""),
			})
			return
		}
		writeError(w, http.StatusBadGateway, "gateway_authority_error", cpaext.StaticErrorHint(http.StatusBadGateway, "gateway_authority_error"))
		return
	}

	status := "ok"
	if snap.ReadOnlyReason == cpaext.TrialHoldUninitializedStatus {
		status = cpaext.TrialHoldUninitializedStatus
	} else if !snap.Supported {
		status = "unsupported"
	}

	caps := snap.Capabilities.Capabilities
	if caps == nil {
		caps = []string{}
	}
	allowedActions := snap.AllowedActions
	if allowedActions == nil {
		allowedActions = []string{}
	}
	if snap.WriteMode != "" {
		writeMode = snap.WriteMode
	}
	if snap.LastConfirmedAtMS > 0 {
		lastConfirmedAtMS = snap.LastConfirmedAtMS
	}
	reasons := snap.ReadOnlyReasons
	if len(reasons) == 0 && snap.ReadOnlyReason != "" {
		reasons = []string{snap.ReadOnlyReason}
	}

	epochPtr, epochStr := cpaext.FormatJSSafeUint64(snap.ConnectionEpoch)
	appliedRevStr := ""
	if snap.Supported {
		appliedRevStr = strconv.FormatUint(snap.Capabilities.AppliedRev, 10)
	}

	// Output flat top-level fields matching apps/web/src/types/extensions.ts,
	// distinguishing raw CPA capabilities from Manager-computed allowed_actions
	// and exposing connection_epoch losslessly (including 0 and > MAX_SAFE_INTEGER).
	writeJSON(w, http.StatusOK, ExtensionCapabilitiesResponse{
		Status:                status,
		Mode:                  snap.Mode,
		WriteMode:             writeMode,
		Supported:             snap.Supported,
		Writable:              snap.Writable,
		ReadOnlyReason:        snap.ReadOnlyReason,
		ReadOnlyReasons:       reasons,
		ServerID:              snap.ServerID,
		IdentityPersisted:     snap.IdentityPersisted,
		BootID:                snap.BootID,
		ConnectionEpoch:       epochPtr,
		ConnectionEpochStr:    epochStr,
		ContractVersion:       snap.Capabilities.ContractVersion,
		AppliedRev:            snap.Capabilities.AppliedRev,
		AppliedRevStr:         appliedRevStr,
		Capabilities:          caps,
		AllowedActions:        allowedActions,
		LastConfirmedAtMS:     lastConfirmedAtMS,
		PendingReconcileCount: countPending(snap.ServerID),
		OAuthChannels:         snap.Capabilities.OAuthChannels,
	})
}

// GET / POST /api/v2/extensions/quotas/query
func (h *Handler) handleQuotasQuery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if h.service == nil {
		writeJSON(w, http.StatusOK, QuotaQueryResponse{
			Status: cpaext.TrialHoldUninitializedStatus,
			Items:  []providerquota.ProviderQuotaSnapshot{},
		})
		return
	}

	var filters []repoext.TargetFilter
	if r.Method == http.MethodPost {
		if r.Body != nil {
			var req QuotaQueryRequest
			if err := decodeOptionalJSON(r.Body, &req); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
				return
			}
			for _, t := range req.Targets {
				if strings.TrimSpace(t.TargetID) != "" {
					filters = append(filters, repoext.TargetFilter{
						TargetKind: strings.TrimSpace(t.TargetKind),
						TargetID:   strings.TrimSpace(t.TargetID),
					})
				}
			}
		}
	} else {
		q := r.URL.Query()
		if tid := strings.TrimSpace(q.Get("target_id")); tid != "" {
			filters = append(filters, repoext.TargetFilter{
				TargetKind: strings.TrimSpace(q.Get("target_kind")),
				TargetID:   tid,
			})
		}
	}

	serverID, items, err := h.service.QuerySnapshots(r.Context(), filters)
	if errors.Is(err, repoext.ErrTrialHoldUninitialized) {
		writeJSON(w, http.StatusOK, QuotaQueryResponse{
			Status: cpaext.TrialHoldUninitializedStatus,
			Items:  []providerquota.ProviderQuotaSnapshot{},
		})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "quota_query_failed", "failed to query quota snapshots")
		return
	}
	if items == nil {
		items = []providerquota.ProviderQuotaSnapshot{}
	}
	writeJSON(w, http.StatusOK, QuotaQueryResponse{
		Status:   "ok",
		ServerID: serverID,
		Items:    items,
	})
}

// GET / PUT / POST /api/v2/extensions/quotas/config
func (h *Handler) handleQuotasConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if h.service == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"items":  []providerquota.ProviderQuotaConfig{},
			})
			return
		}
		q := r.URL.Query()
		targetKind := strings.TrimSpace(q.Get("target_kind"))
		targetID := strings.TrimSpace(q.Get("target_id"))
		var (
			items []providerquota.ProviderQuotaConfig
			err   error
		)
		if targetKind != "" || targetID != "" {
			items, err = h.service.ListConfigsForTarget(r.Context(), targetKind, targetID)
		} else {
			items, err = h.service.ListConfigs(r.Context())
		}
		if errors.Is(err, repoext.ErrTrialHoldUninitialized) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"items":  []providerquota.ProviderQuotaConfig{},
			})
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "quota_config_read_failed", "failed to read quota configuration")
			return
		}
		if items == nil {
			items = []providerquota.ProviderQuotaConfig{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
			"items":  items,
		})

	case http.MethodPut, http.MethodPost:
		if rejectIfWriteFrozen(w) {
			return
		}
		if h.service == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "quota service is not initialized")
			return
		}
		var cfg providerquota.ProviderQuotaConfig
		if err := decodeStrictJSON(r.Body, &cfg); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
			return
		}
		saveRes, err := h.service.SaveConfigDetailed(r.Context(), cfg, clientSession(r))
		if err != nil {
			if errors.Is(err, repoext.ErrWriteFrozen) {
				writeTrialHold503(w)
				return
			}
			if errors.Is(err, providerquota.ErrInvalidConfig) || errors.Is(err, providerquota.ErrUnsupportedSource) {
				writeError(w, http.StatusUnprocessableEntity, "invalid_quota_config", err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "quota_config_save_failed", "failed to save quota configuration")
			return
		}
		resp := map[string]any{
			"status":        "ok",
			"config":        saveRes.Config,
			"fence_pending": saveRes.FencePending,
		}
		if saveRes.Fence != nil {
			resp["fence"] = saveRes.Fence
		}
		if len(saveRes.DisabledConfigs) > 0 {
			resp["disabled_configs"] = saveRes.DisabledConfigs
		}
		writeJSON(w, http.StatusOK, resp)

	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

// POST /api/v2/extensions/quotas/refresh
func (h *Handler) handleQuotasRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if rejectIfWriteFrozen(w) {
		return
	}
	if h.service == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "quota service is not initialized")
		return
	}
	var req QuotaRefreshRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
		return
	}
	session := clientSession(r)

	if len(req.Targets) > 0 {
		items := make([]providerquota.ProviderQuotaSnapshot, 0, len(req.Targets))
		for _, t := range req.Targets {
			snap, err := h.service.RefreshTarget(r.Context(), providerquota.RefreshRequest{
				TargetKind:   t.TargetKind,
				TargetID:     t.TargetID,
				BindingRev:   t.BindingRev,
				Source:       t.Source,
				ScopeKey:     t.ScopeKey,
				ActorSession: session,
			})
			if err != nil {
				if writeRefreshError(w, err) {
					return
				}
				writeError(w, http.StatusInternalServerError, "quota_refresh_failed", "failed to refresh quota target")
				return
			}
			items = append(items, snap)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
			"items":  items,
		})
		return
	}

	snap, err := h.service.RefreshTarget(r.Context(), providerquota.RefreshRequest{
		TargetKind:   req.TargetKind,
		TargetID:     req.TargetID,
		BindingRev:   req.BindingRev,
		Source:       req.Source,
		ScopeKey:     req.ScopeKey,
		ActorSession: session,
	})
	if err != nil {
		if writeRefreshError(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "quota_refresh_failed", "failed to refresh quota target")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"item":   snap,
	})
}

// GET / PUT / POST / DELETE /api/v2/extensions/quotas/secrets
// 严格仅回显 has_secret + secret_updated_at_ms，绝不输出任何明文凭据。
func (h *Handler) handleQuotasSecrets(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if h.service == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"items":  []providerquota.SecretMetadata{},
			})
			return
		}
		items, err := h.service.ListSecrets(r.Context())
		if errors.Is(err, repoext.ErrTrialHoldUninitialized) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": cpaext.TrialHoldUninitializedStatus,
				"items":  []providerquota.SecretMetadata{},
			})
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "quota_secrets_read_failed", "failed to list quota secrets")
			return
		}
		if items == nil {
			items = []providerquota.SecretMetadata{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
			"items":  items,
		})

	case http.MethodPut, http.MethodPost:
		if rejectIfWriteFrozen(w) {
			return
		}
		if h.service == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "quota service is not initialized")
			return
		}
		var req QuotaSecretUpsertRequest
		if err := decodeStrictJSON(r.Body, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
			return
		}
		plaintext := strings.TrimSpace(req.Secret)
		if plaintext == "" {
			plaintext = strings.TrimSpace(req.Value)
		}
		if plaintext == "" || strings.TrimSpace(req.Source) == "" {
			writeError(w, http.StatusUnprocessableEntity, "invalid_secret_request", "source and non-empty secret are required")
			return
		}
		meta, err := h.service.SaveSecretWithOptions(r.Context(), req.TargetID, req.Source, req.SecretRefID, plaintext, req.Staged, clientSession(r))
		if err != nil {
			if errors.Is(err, repoext.ErrWriteFrozen) {
				writeTrialHold503(w)
				return
			}
			writeError(w, http.StatusInternalServerError, "quota_secret_save_failed", "failed to save encrypted secret")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":               "ok",
			"secret_ref_id":        meta.SecretRefID,
			"target_id":            meta.TargetID,
			"source":               meta.Source,
			"has_secret":           meta.HasSecret,
			"secret_updated_at_ms": meta.SecretUpdatedAtMS,
		})

	case http.MethodDelete:
		if rejectIfWriteFrozen(w) {
			return
		}
		if h.service == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "quota service is not initialized")
			return
		}
		var req QuotaSecretDeleteRequest
		if r.Body != nil {
			_ = decodeOptionalJSON(r.Body, &req)
		}
		q := r.URL.Query()
		if req.SecretRefID == "" {
			req.SecretRefID = strings.TrimSpace(q.Get("secret_ref_id"))
		}
		if req.TargetID == "" {
			req.TargetID = strings.TrimSpace(q.Get("target_id"))
		}
		if req.Source == "" {
			req.Source = strings.TrimSpace(q.Get("source"))
		}
		if err := h.service.DeleteSecret(r.Context(), req.SecretRefID, req.TargetID, req.Source, clientSession(r)); err != nil {
			if errors.Is(err, repoext.ErrWriteFrozen) {
				writeTrialHold503(w)
				return
			}
			if errors.Is(err, providerquota.ErrInvalidConfig) {
				writeError(w, http.StatusUnprocessableEntity, "invalid_secret_delete", err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "quota_secret_delete_failed", "failed to delete quota secret")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})

	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

// GET /api/v2/extensions/leases
func (h *Handler) handleLeasesList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if h.service == nil {
		writeJSON(w, http.StatusOK, LeasesListResponse{
			Status: cpaext.TrialHoldUninitializedStatus,
			Slots:  []cpaext.RuntimeOverrideSlotDTO{},
		})
		return
	}
	serverID, reconcileStatus, slots, err := h.service.ListLeases(r.Context())
	if errors.Is(err, repoext.ErrTrialHoldUninitialized) {
		writeJSON(w, http.StatusOK, LeasesListResponse{
			Status: cpaext.TrialHoldUninitializedStatus,
			Slots:  []cpaext.RuntimeOverrideSlotDTO{},
		})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "leases_read_failed", "failed to read runtime lease slots")
		return
	}
	if slots == nil {
		slots = []cpaext.RuntimeOverrideSlotDTO{}
	}
	writeJSON(w, http.StatusOK, LeasesListResponse{
		Status:          "ok",
		ServerID:        serverID,
		ReconcileStatus: reconcileStatus,
		Slots:           slots,
	})
}

// POST /api/v2/extensions/leases/fence
func (h *Handler) handleLeasesFence(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if rejectIfWriteFrozen(w) {
		return
	}
	if h.service == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "quota service is not initialized")
		return
	}
	var req providerquota.FenceRequest
	if r.Body != nil {
		if err := decodeOptionalJSON(r.Body, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON payload")
			return
		}
	}
	res, err := h.service.FenceLeases(r.Context(), req, clientSession(r))
	if err != nil {
		if errors.Is(err, repoext.ErrWriteFrozen) {
			writeTrialHold503(w)
			return
		}
		writeError(w, http.StatusInternalServerError, "lease_fence_failed", "failed to fence runtime leases")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func writeRefreshError(w http.ResponseWriter, err error) bool {
	var throttled *providerquota.RefreshThrottledError
	if errors.As(err, &throttled) {
		w.Header().Set("Retry-After", strconv.Itoa(throttled.RetryAfterSeconds))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "refresh_throttled",
			"message":             throttled.Error(),
			"retry_after_seconds": throttled.RetryAfterSeconds,
		})
		return true
	}
	var backoff *providerquota.BackoffActiveError
	if errors.As(err, &backoff) {
		w.Header().Set("Retry-After", strconv.Itoa(backoff.RetryAfterSeconds))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":               "source_backoff_active",
			"message":             backoff.Error(),
			"retry_after_seconds": backoff.RetryAfterSeconds,
		})
		return true
	}
	if errors.Is(err, repoext.ErrTrialHoldUninitialized) || errors.Is(err, repoext.ErrWriteFrozen) {
		writeTrialHold503(w)
		return true
	}
	if errors.Is(err, providerquota.ErrInvalidConfig) || errors.Is(err, providerquota.ErrUnsupportedSource) {
		writeError(w, http.StatusUnprocessableEntity, "invalid_refresh_request", err.Error())
		return true
	}
	if errors.Is(err, cpaext.ErrGenerationMismatch) {
		writeError(w, http.StatusConflict, "generation_mismatch", err.Error())
		return true
	}
	return false
}

func resolveSubpath(r *http.Request) string {
	if sub := extmount.SubpathFromContext(r.Context()); sub != "" {
		return sub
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

func rejectIfWriteFrozen(w http.ResponseWriter) bool {
	if middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive() {
		writeTrialHold503(w)
		return true
	}
	return false
}

func writeTrialHold503(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, middleware.TrialHoldErrorCode, middleware.TrialHoldErrorMessage)
}

func decodeStrictJSON(body io.Reader, dst any) error {
	if body == nil {
		return errors.New("empty request body")
	}
	dec := json.NewDecoder(io.LimitReader(body, maxControllerBodyBytes))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func decodeOptionalJSON(body io.Reader, dst any) error {
	if body == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(body, maxControllerBodyBytes))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	return json.Unmarshal(data, dst)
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
