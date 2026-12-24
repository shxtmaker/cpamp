// Package extmount provides the canonical /api/v2/extensions/* sub-router
// shared by both fresh.go and upgrade_canonical.go entrypoints.
package extmount

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

type clientSessionKey struct{}
type subpathKey struct{}

// WithClientSession attaches the caller's browser-tab session ID to ctx.
func WithClientSession(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, clientSessionKey{}, strings.TrimSpace(sessionID))
}

// ClientSessionFromContext returns the caller's X-CPAMP-Client-Session value.
func ClientSessionFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(clientSessionKey{}).(string)
	return v
}

// WithSubpath attaches the canonical path suffix after "extensions/".
func WithSubpath(ctx context.Context, subpath string) context.Context {
	return context.WithValue(ctx, subpathKey{}, strings.Trim(subpath, "/"))
}

// SubpathFromContext returns the canonical subpath after "extensions/".
func SubpathFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(subpathKey{}).(string)
	return v
}

// Router dispatches <controlPrefix>/api/v2/extensions/* to modular Wave 1+
// controllers while enforcing Trial Hold / startup write-freeze guards.
type Router struct {
	QuotaHandler   http.Handler
	RoutingHandler http.Handler
	CodexHandler   http.Handler
	OAuthHandler   http.Handler
}

// ServeSubpath dispatches a request already authenticated by fresh.go or
// upgrade_canonical.go. subpath is the normalized path after "extensions/".
func (rt *Router) ServeSubpath(w http.ResponseWriter, r *http.Request, subpath string, productComplete bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	clean := strings.Trim(subpath, "/")
	if !productComplete {
		writeErrorJSON(w, http.StatusPreconditionRequired, "installation_incomplete", "installation must complete before accessing extension endpoints")
		return
	}

	readOnly := isReadOnlyExtensionRequest(r.Method, clean)
	if !readOnly && (middleware.IsProcessTrialHoldActive() || middleware.IsProcessStartupWriteFreezeActive()) {
		writeErrorJSON(w, http.StatusServiceUnavailable, middleware.TrialHoldErrorCode, middleware.TrialHoldErrorMessage)
		return
	}

	ctx := WithClientSession(r.Context(), r.Header.Get(cpaext.HeaderClientSession))
	ctx = WithSubpath(ctx, clean)
	req := r.WithContext(ctx)

	switch {
	case clean == "capabilities" ||
		clean == "quotas" || strings.HasPrefix(clean, "quotas/") ||
		clean == "leases" || strings.HasPrefix(clean, "leases/"):
		if rt != nil && rt.QuotaHandler != nil {
			rt.QuotaHandler.ServeHTTP(w, req)
			return
		}
		writeNotImplemented(w, clean)
	case clean == "routing" || strings.HasPrefix(clean, "routing/"):
		if rt != nil && rt.RoutingHandler != nil {
			rt.RoutingHandler.ServeHTTP(w, req)
			return
		}
		writeNotImplemented(w, clean)
	case clean == "codex" || strings.HasPrefix(clean, "codex/"):
		if rt != nil && rt.CodexHandler != nil {
			rt.CodexHandler.ServeHTTP(w, req)
			return
		}
		writeNotImplemented(w, clean)
	case clean == "oauth" || strings.HasPrefix(clean, "oauth/"):
		if rt != nil && rt.OAuthHandler != nil {
			rt.OAuthHandler.ServeHTTP(w, req)
			return
		}
		writeNotImplemented(w, clean)
	default:
		http.NotFound(w, r)
	}
}

func isReadOnlyExtensionRequest(method, subpath string) bool {
	if method == http.MethodGet || method == http.MethodHead {
		return true
	}
	if method == http.MethodPost {
		return subpath == "quotas/query" ||
			subpath == "routing/preview" ||
			subpath == "codex/activation/preview" ||
			subpath == "codex/probe/preview"
	}
	return false
}

func writeNotImplemented(w http.ResponseWriter, subpath string) {
	writeErrorJSON(w, http.StatusNotImplemented, "extension_handler_not_mounted", "extension route is not mounted: "+subpath)
}

func writeErrorJSON(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":   code,
		"message": message,
	})
}
