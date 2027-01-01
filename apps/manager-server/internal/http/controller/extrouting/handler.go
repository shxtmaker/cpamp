// Package extrouting implements the HTTP handler mounted at
// extmount.Router.RoutingHandler for /api/v2/extensions/routing/{targets,group-policy,preview}.
package extrouting

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	svc "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/extrouting"
)

const maxRoutingRequestBodyBytes int64 = 1 << 20 // 1 MiB

// Handler serves /api/v2/extensions/routing/* requests. It implements
// http.Handler so Coordinator can wire it directly into extmount.Router.RoutingHandler.
type Handler struct {
	service *svc.Service
}

// NewHandler constructs a routing extension HTTP handler.
func NewHandler(service *svc.Service) *Handler {
	return &Handler{service: service}
}

// ServeHTTP dispatches routing/targets, routing/group-policy, and routing/preview.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if h == nil || h.service == nil {
		writeError(w, http.StatusServiceUnavailable, "routing_service_unavailable", "routing extension service is not configured", nil)
		return
	}

	subpath := resolveSubpath(r)
	clientSession := resolveClientSession(r)

	switch subpath {
	case "routing/targets":
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			h.handleGetTargets(w, r)
		default:
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil)
		}
	case "routing/group-policy":
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			h.handleGetGroupPolicy(w, r)
		case http.MethodPut:
			h.handlePutGroupPolicy(w, r, clientSession)
		default:
			w.Header().Set("Allow", "GET, HEAD, PUT")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil)
		}
	case "routing/preview":
		switch r.Method {
		case http.MethodPost:
			h.handlePreview(w, r, clientSession)
		default:
			w.Header().Set("Allow", "POST")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil)
		}
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown routing extension endpoint", nil)
	}
}

func (h *Handler) handleGetTargets(w http.ResponseWriter, r *http.Request) {
	res, err := h.service.GetTargets(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleGetGroupPolicy(w http.ResponseWriter, r *http.Request) {
	res, err := h.service.GetGroupPolicy(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if res.ETag != "" {
		w.Header().Set("ETag", res.ETag)
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handlePutGroupPolicy(w http.ResponseWriter, r *http.Request, clientSession string) {
	var req svc.GroupPolicySaveRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	ifMatchHeader := strings.Join(r.Header.Values("If-Match"), ", ")
	res, err := h.service.SaveGroupPolicy(r.Context(), clientSession, ifMatchHeader, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if res.ETag != "" {
		w.Header().Set("ETag", res.ETag)
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handlePreview(w http.ResponseWriter, r *http.Request, clientSession string) {
	var req svc.RoutingPreviewRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	ifMatchHeader := strings.Join(r.Header.Values("If-Match"), ", ")
	res, err := h.service.PreviewWithIfMatch(r.Context(), clientSession, ifMatchHeader, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func resolveSubpath(r *http.Request) string {
	if sub := extmount.SubpathFromContext(r.Context()); sub != "" {
		return strings.Trim(sub, "/")
	}
	path := strings.Trim(r.URL.Path, "/")
	if idx := strings.Index(path, "extensions/"); idx >= 0 {
		return strings.Trim(path[idx+len("extensions/"):], "/")
	}
	return path
}

func resolveClientSession(r *http.Request) string {
	if sess := extmount.ClientSessionFromContext(r.Context()); sess != "" {
		return sess
	}
	return strings.TrimSpace(r.Header.Get(cpaext.HeaderClientSession))
}

var errBodyTooLarge = errors.New("request body exceeds maximum allowed size")

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	bodyReader := r.Body
	if bodyReader == nil {
		return errors.New("request body is required")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, bodyReader, maxRoutingRequestBodyBytes))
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

func writeDecodeError(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "request_body_too_large", err.Error(), nil)
		return
	}
	if errors.Is(err, svc.ErrUnsafeIntegerPrecondition) {
		writeError(w, http.StatusBadRequest, "unsafe_integer_precondition", err.Error(), nil)
		return
	}
	if errors.Is(err, svc.ErrInvalidPrecondition) {
		writeError(w, http.StatusBadRequest, "invalid_precondition", err.Error(), nil)
		return
	}
	writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), nil)
}

func writeServiceError(w http.ResponseWriter, err error) {
	var se *svc.ServiceError
	if errors.As(err, &se) {
		status := se.HTTPStatus
		if status <= 0 {
			status = http.StatusInternalServerError
		}
		payload := map[string]any{
			"error":   se.Code,
			"code":    se.Code,
			"message": se.Error(),
		}
		if se.PreviewRequired {
			payload["preview_required"] = true
		}
		if se.RefreshRequired {
			payload["refresh_required"] = true
		}
		if len(se.MissingPreconditions) > 0 {
			payload["missing_preconditions"] = se.MissingPreconditions
		}
		if se.Reason != "" {
			payload["reason"] = se.Reason
		}
		if se.CurrentAppliedRev != nil {
			payload["current_applied_rev"] = *se.CurrentAppliedRev
		}
		if se.CurrentBindingRev != "" {
			payload["current_binding_rev"] = se.CurrentBindingRev
		}
		if len(se.Errors) > 0 {
			payload["errors"] = se.Errors
		}
		writeJSON(w, status, payload)
		return
	}
	writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
}

func writeError(w http.ResponseWriter, status int, code, message string, details []string) {
	writeErrorWithOptions(w, status, code, message, details, false)
}

func writeErrorWithOptions(w http.ResponseWriter, status int, code, message string, details []string, previewRequired bool) {
	payload := map[string]any{
		"error":   code,
		"code":    code,
		"message": message,
	}
	if previewRequired {
		payload["preview_required"] = true
	}
	if len(details) > 0 {
		payload["errors"] = details
	}
	writeJSON(w, status, payload)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
