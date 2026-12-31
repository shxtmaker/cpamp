// Package extoauth implements the HTTP controller mounted at
// extmount.Router.OAuthHandler for /api/v2/extensions/oauth/*, strictly proxying
// Wave 3 controlled OAuth sessions and offline imports to CLIProxyAPI /v8/management/extensions/oauth/*
// with X-CPAMP-Client-Session and X-CPAMP-Connection-Epoch binding (never falling back to /v0).
package extoauth

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

const (
	maxOAuthRequestBodyBytes int64 = 512 << 10 // 512 KiB
	cpaOAuthSessionsPath           = "/v8/management/extensions/oauth/sessions"
	cpaOAuthImportPath             = "/v8/management/extensions/oauth/import"
)

// Handler serves /api/v2/extensions/oauth/* requests through GatewayExtensionAuthority.
type Handler struct {
	authority cpaext.GatewayExtensionAuthority
}

// NewHandler constructs a Wave 3 controlled OAuth proxy handler.
func NewHandler(authority cpaext.GatewayExtensionAuthority) *Handler {
	return &Handler{authority: authority}
}

// ServeHTTP dispatches /api/v2/extensions/oauth/{channels,sessions,sessions/:id,sessions/:id/callback,import}.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if h == nil || h.authority == nil {
		writeError(w, http.StatusServiceUnavailable, "oauth_extension_unavailable", "controlled OAuth extension service is not configured")
		return
	}

	subpath := resolveSubpath(r)
	switch {
	case subpath == "oauth/channels":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		h.handleGetChannels(w, r)

	case subpath == "oauth/sessions":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		h.proxyControlledCall(w, r, http.MethodPost, cpaOAuthSessionsPath, true, true)

	case subpath == "oauth/import":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		h.proxyControlledCall(w, r, http.MethodPost, cpaOAuthImportPath, true, true)

	case strings.HasPrefix(subpath, "oauth/sessions/"):
		rest := strings.TrimPrefix(subpath, "oauth/sessions/")
		parts := strings.Split(rest, "/")
		if len(parts) == 1 && isSafeSessionIDSegment(parts[0]) {
			targetPath := cpaOAuthSessionsPath + "/" + url.PathEscape(parts[0])
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				h.proxyControlledCall(w, r, http.MethodGet, targetPath, false, false)
			case http.MethodDelete:
				h.proxyControlledCall(w, r, http.MethodDelete, targetPath, true, false)
			default:
				w.Header().Set("Allow", "GET, HEAD, DELETE")
				writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			}
			return
		}
		if len(parts) == 2 && parts[1] == "callback" && isSafeSessionIDSegment(parts[0]) {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
				return
			}
			targetPath := cpaOAuthSessionsPath + "/" + url.PathEscape(parts[0]) + "/callback"
			h.proxyControlledCall(w, r, http.MethodPost, targetPath, true, true)
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "unknown OAuth extension endpoint")

	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown OAuth extension endpoint")
	}
}

func (h *Handler) handleGetChannels(w http.ResponseWriter, r *http.Request) {
	snap, err := h.authority.Snapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "authority_snapshot_failed", "failed to inspect gateway OAuth capabilities")
		return
	}
	supported := snap.Supported && snap.Capabilities.HasCapability(cpaext.CapOAuthExtensionsV1)
	status := "ok"
	if !supported {
		status = "unsupported"
	}
	channels := snap.Capabilities.OAuthChannels
	if channels == nil {
		channels = map[string]cpaext.OAuthChannelCapabilityDTO{}
	}
	writeJSON(w, http.StatusOK, cpaext.OAuthExtensionChannelsResponseDTO{
		Status:          status,
		Supported:       supported,
		Writable:        snap.Writable && supported,
		ReadOnlyReason:  snap.ReadOnlyReason,
		ServerID:        snap.ServerID,
		BootID:          snap.BootID,
		ConnectionEpoch: snap.ConnectionEpoch,
		Channels:        channels,
	})
}

func (h *Handler) proxyControlledCall(
	w http.ResponseWriter,
	r *http.Request,
	method string,
	cpaPath string,
	requireWrite bool,
	hasBody bool,
) {
	clientSession := resolveClientSession(r)
	if clientSession == "" {
		writeError(w, http.StatusBadRequest, "missing_client_session", "X-CPAMP-Client-Session header is required")
		return
	}
	if len(clientSession) > 128 || strings.ContainsAny(clientSession, "\r\n\x00") {
		writeError(w, http.StatusBadRequest, "invalid_client_session", "X-CPAMP-Client-Session header is invalid")
		return
	}

	if requireWrite {
		allowed, reason := h.authority.WriteAllowed(r.Context())
		if !allowed {
			code := reason
			if code == "" {
				code = "extension_write_disabled"
			}
			writeError(w, http.StatusConflict, code, "controlled OAuth write operations are disabled in current gateway state")
			return
		}
	}

	snap, errSnap := h.authority.Snapshot(r.Context())
	if errSnap != nil {
		writeError(w, http.StatusBadGateway, "authority_snapshot_failed", "failed to resolve gateway authority")
		return
	}
	if !snap.Supported || !snap.Capabilities.HasCapability(cpaext.CapOAuthExtensionsV1) {
		writeError(w, http.StatusNotImplemented, "oauth_extensions_unsupported", "connected CLIProxyAPI does not support /v8/management/extensions/oauth/* (v0 fallback is forbidden)")
		return
	}

	var body []byte
	if hasBody {
		raw, errRead := readBoundedBody(w, r)
		if errRead != nil {
			if errors.Is(errRead, errBodyTooLarge) {
				writeError(w, http.StatusRequestEntityTooLarge, "request_body_too_large", errRead.Error())
				return
			}
			writeError(w, http.StatusBadRequest, "invalid_body", "request body is required")
			return
		}
		if !json.Valid(raw) {
			writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
			return
		}
		body = raw
	}

	headers := make(http.Header)
	headers.Set(cpaext.HeaderClientSession, clientSession)
	if snap.ConnectionEpoch > 0 {
		headers.Set(cpaext.HeaderConnectionEpoch, strconv.FormatUint(snap.ConnectionEpoch, 10))
	}
	if hasBody {
		headers.Set("Content-Type", "application/json; charset=utf-8")
	}
	if requireWrite {
		// 强制附加来自已核验权威快照的实例标识头，禁止浏览器请求头覆盖。
		headers = cpaext.SanitizeWriteHeaders(headers, snap.ServerID, snap.BootID)
	}

	resp, errDo := h.authority.Do(r.Context(), cpaext.ManagementRequest{
		Method:  method,
		Path:    cpaPath,
		Headers: headers,
		Body:    body,
	})
	if errDo != nil {
		var statusErr *cpaext.ManagementStatusError
		if errors.As(errDo, &statusErr) && statusErr.StatusCode >= 400 && statusErr.StatusCode < 600 {
			if len(statusErr.Body) > 0 && json.Valid([]byte(statusErr.Body)) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(statusErr.StatusCode)
				_, _ = w.Write([]byte(statusErr.Body))
				return
			}
			writeError(w, statusErr.StatusCode, "cpa_oauth_error", "CPA controlled OAuth endpoint rejected request")
			return
		}
		writeError(w, http.StatusBadGateway, "cpa_oauth_proxy_failed", "failed to reach CPA controlled OAuth endpoint")
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	statusCode := resp.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	w.WriteHeader(statusCode)
	if len(resp.Body) > 0 {
		_, _ = w.Write(resp.Body)
	}
}

var errBodyTooLarge = errors.New("request body exceeds maximum allowed size")

func readBoundedBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r == nil || r.Body == nil {
		return nil, errors.New("missing body")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxOAuthRequestBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, errBodyTooLarge
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, errors.New("empty body")
	}
	return raw, nil
}

func isSafeSessionIDSegment(seg string) bool {
	if seg == "" || len(seg) > 128 || seg == "." || seg == ".." {
		return false
	}
	for _, r := range seg {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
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

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{
		"error":   code,
		"code":    code,
		"message": message,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
