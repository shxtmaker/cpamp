package cpaext

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxSanitizedCodeLen bounds canonical machine error codes echoed to APIs/logs/DB.
	MaxSanitizedCodeLen = 64
	// MaxSanitizedRequestIDLen bounds request IDs extracted from upstream headers or JSON.
	MaxSanitizedRequestIDLen = 96
)

var (
	canonicalErrCodeRE  = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)
	canonicalReqIDRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,95}$`)
	legacyStatusRE      = regexp.MustCompile(`\bHTTP\s+([1-5][0-9]{2})\b`)
	legacyBracketCodeRE = regexp.MustCompile(`\(([a-z][a-z0-9_]{1,63})\)`)
	legacyReqIDRE       = regexp.MustCompile(`\brequest_id=([A-Za-z0-9][A-Za-z0-9._:-]{0,95})`)

	// Forbidden substrings ensure secret-like identifiers are never accepted as error codes or request IDs.
	forbiddenCodeSubstrings = []string{
		"bearer", "cookie", "token", "secret", "password", "passwd", "auth_code",
		"proxy", "ghp_", "pat_", "sk_", "sk-", "eyj",
	}

	// Safe headers checked for correlation IDs (case-insensitive via http.Header.Get).
	requestIDHeaders = []string{
		"X-CPA-Request-ID",
		"X-Request-ID",
		"X-Request-Id",
		"Request-Id",
		"CF-Ray",
	}
)

// SanitizedError is the unified structured error projection shared across
// Authority, OAuth proxy, lease outbox, quota snapshots, and audit logs.
// It strictly omits raw upstream error bodies, credentials, cookies, auth codes,
// proxy credentials, and nested upstream messages.
type SanitizedError struct {
	Status            int    `json:"status,omitempty"`
	Code              string `json:"code"`
	RequestID         string `json:"request_id,omitempty"`
	Retryable         bool   `json:"retryable"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
	ObservedAtMS      int64  `json:"observed_at_ms,omitempty"`
	Hint              string `json:"hint"`
}

// Summary returns a deterministic, secret-free single-line summary suitable for
// DB last_error / audit fields and structured logs.
func (e SanitizedError) Summary() string {
	var b strings.Builder
	if e.Status > 0 {
		fmt.Fprintf(&b, "HTTP %d", e.Status)
		if e.Code != "" {
			fmt.Fprintf(&b, " (%s)", e.Code)
		}
	} else if e.Code != "" {
		b.WriteString(e.Code)
	} else {
		b.WriteString("upstream_error")
	}
	if e.RequestID != "" {
		fmt.Fprintf(&b, " request_id=%s", e.RequestID)
	}
	if e.RetryAfterSeconds > 0 {
		fmt.Fprintf(&b, " retry_after=%ds", e.RetryAfterSeconds)
	}
	return b.String()
}

// ToMap renders the sanitized projection as a JSON-friendly map for HTTP error responses.
func (e SanitizedError) ToMap() map[string]any {
	code := firstNonEmptyString(e.Code, "upstream_error")
	out := map[string]any{
		"error":     code,
		"code":      code,
		"message":   firstNonEmptyString(e.Hint, StaticErrorHint(e.Status, code)),
		"retryable": e.Retryable,
	}
	if e.Status > 0 {
		out["status"] = e.Status
	}
	if e.RequestID != "" {
		out["request_id"] = e.RequestID
	}
	if e.RetryAfterSeconds > 0 {
		out["retry_after_seconds"] = e.RetryAfterSeconds
	}
	if e.ObservedAtMS > 0 {
		out["observed_at_ms"] = e.ObservedAtMS
	}
	if e.Hint != "" {
		out["hint"] = e.Hint
	}
	return out
}

// ProjectManagementError builds a SanitizedError from an upstream HTTP response
// without forwarding or storing the raw response body.
func ProjectManagementError(status int, headers http.Header, body []byte, fallbackCode string, observedAtMS int64) SanitizedError {
	code := ExtractSafeErrorCode(body)
	if code == "" {
		code = normalizeFallbackCode(fallbackCode, status)
	}
	reqID := ExtractSafeRequestID(headers, body)
	retryAfter := parseRetryAfterSeconds(headers)
	retryable := IsRetryableHTTPStatus(status)
	return SanitizedError{
		Status:            status,
		Code:              code,
		RequestID:         reqID,
		Retryable:         retryable,
		RetryAfterSeconds: retryAfter,
		ObservedAtMS:      observedAtMS,
		Hint:              StaticErrorHint(status, code),
	}
}

// IsRetryableHTTPStatus reports whether an HTTP status code is transiently retryable.
func IsRetryableHTTPStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return status >= 500 && status <= 599
	}
}

// ExtractSafeErrorCode extracts a canonical snake_case machine code from a JSON
// body if and only if it passes strict structural and secret-substring checks.
// Free-form messages, nested text, tokens, cookies, URLs, and auth codes are discarded.
func ExtractSafeErrorCode(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || len(trimmed) > 64<<10 || trimmed[0] != '{' {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return ""
	}
	for _, key := range []string{"code", "error_code", "error"} {
		switch v := payload[key].(type) {
		case string:
			if safe := sanitizeCandidateCode(v); safe != "" {
				return safe
			}
		case map[string]any:
			for _, nestedKey := range []string{"code", "error_code", "type"} {
				if ns, ok := v[nestedKey].(string); ok {
					if safe := sanitizeCandidateCode(ns); safe != "" {
						return safe
					}
				}
			}
		}
	}
	return ""
}

// ExtractSafeRequestID extracts a bounded correlation ID from response headers or
// top-level JSON metadata, rejecting secret-like or malformed values.
func ExtractSafeRequestID(headers http.Header, body []byte) string {
	if headers != nil {
		for _, name := range requestIDHeaders {
			if safe := sanitizeCandidateRequestID(headers.Get(name)); safe != "" {
				return safe
			}
		}
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" && len(trimmed) <= 64<<10 && trimmed[0] == '{' {
		var payload map[string]any
		if err := json.Unmarshal([]byte(trimmed), &payload); err == nil {
			for _, key := range []string{"request_id", "trace_id"} {
				if s, ok := payload[key].(string); ok {
					if safe := sanitizeCandidateRequestID(s); safe != "" {
						return safe
					}
				}
			}
		}
	}
	return ""
}

// IsCanonicalErrorCode checks whether s is a safe lowercase snake_case error code.
func IsCanonicalErrorCode(s string) bool {
	return sanitizeCandidateCode(s) != ""
}

func sanitizeCandidateCode(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) < 2 || len(s) > MaxSanitizedCodeLen {
		return ""
	}
	if !canonicalErrCodeRE.MatchString(s) {
		return ""
	}
	for _, bad := range forbiddenCodeSubstrings {
		if strings.Contains(s, bad) {
			return ""
		}
	}
	return s
}

func sanitizeCandidateRequestID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > MaxSanitizedRequestIDLen {
		return ""
	}
	if !canonicalReqIDRE.MatchString(s) {
		return ""
	}
	lower := strings.ToLower(s)
	for _, bad := range forbiddenCodeSubstrings {
		if strings.Contains(lower, bad) {
			return ""
		}
	}
	return s
}

func normalizeFallbackCode(fallback string, status int) string {
	if safe := sanitizeCandidateCode(fallback); safe != "" {
		return safe
	}
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusPreconditionFailed:
		return "precondition_failed"
	case http.StatusUnprocessableEntity:
		return "unprocessable_entity"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "service_unavailable"
	case http.StatusGatewayTimeout:
		return "gateway_timeout"
	case http.StatusBadGateway:
		return "bad_gateway"
	default:
		if status >= 500 && status <= 599 {
			return "upstream_server_error"
		}
		if status >= 400 && status <= 499 {
			return "upstream_client_error"
		}
		return "upstream_error"
	}
}

func parseRetryAfterSeconds(headers http.Header) int {
	if headers == nil {
		return 0
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs < 0 {
			return 0
		}
		if secs > 3600 {
			return 3600
		}
		return secs
	}
	if t, err := http.ParseTime(raw); err == nil {
		diff := int(time.Until(t).Seconds())
		if diff < 0 {
			return 0
		}
		if diff > 3600 {
			return 3600
		}
		return diff
	}
	return 0
}

// ParseRetryAfterHeaderWithClock parses Retry-After (integer seconds or HTTP-date)
// deterministically against nowFn (zero wall-clock dependency for unit tests).
func ParseRetryAfterHeaderWithClock(headers http.Header, now time.Time) int {
	if headers == nil {
		return 0
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs < 0 {
			return 0
		}
		if secs > 3600 {
			return 3600
		}
		return secs
	}
	if t, err := http.ParseTime(raw); err == nil {
		diff := int(t.Sub(now).Seconds())
		if diff < 0 {
			return 0
		}
		if diff > 3600 {
			return 3600
		}
		return diff
	}
	return 0
}

// StaticErrorHint returns a static, non-echoing diagnostic hint for the given
// HTTP status and canonical error code.
func StaticErrorHint(status int, code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "boot_id_mismatch":
		return "Upstream instance restarted; old operation invalidated and reconciliation required."
	case "server_id_mismatch":
		return "Upstream instance identity mismatch; verify connected gateway before retrying."
	case "binding_rev_mismatch":
		return "Target binding revision changed; refresh target catalog before retrying."
	case "writer_epoch_conflict", "writer_fenced", "fenced_epoch":
		return "Writer epoch is fenced or superseded; reconcile remote slots and re-claim writer."
	case "slot_revision_conflict", "expected_revision_mismatch", "revision_conflict", "stale_revision":
		return "Slot revision conflict; reconcile remote slot state before issuing a new command."
	case "operation_id_conflict":
		return "Operation ID was already used with different parameters."
	case "operation_id_required":
		return "Operation ID is required in strict guard mode."
	case "catalog_drift":
		return "Routing catalog drifted before commit; re-evaluate before retrying."
	case "guard_required", "invalid_guard_header":
		return "Strict guard headers are required by the connected gateway."
	case "server_id_required", "boot_id_required":
		return "Required instance identity headers are missing for strict write."
	case "slot_not_found":
		return "Target override slot is not present on the same gateway instance."
	case "route_not_found":
		return "Extension endpoint route is missing on the connected gateway."
	case "deadline_expired":
		return "Lease deadline expired before delivery."
	case "precondition_failed":
		return "ETag or version precondition failed; reload current state and retry."
	case "ambiguous_target":
		return "Target identifier is ambiguous; select a unique target before retrying."
	case "upgrade_trial_verifying", "trial_hold_active":
		return "Extension writes are temporarily paused during write freeze or trial hold."
	case "write_mode_observe":
		return "Extension writes are disabled while CPAMP_EXT_WRITE_MODE is observe."
	case "oauth_extensions_unsupported":
		return "Connected gateway does not support v8 controlled OAuth extensions."
	}

	switch status {
	case http.StatusBadRequest:
		return "Invalid extension request; inspect configuration and create a new operation."
	case http.StatusUnauthorized:
		return "Gateway management credentials were rejected; check connection settings."
	case http.StatusForbidden:
		return "Gateway management access is forbidden; verify client permissions."
	case http.StatusNotFound:
		return "Requested extension resource or route was not found."
	case http.StatusConflict:
		return "Extension state conflict; reconcile current remote state before retrying."
	case http.StatusPreconditionFailed:
		return "Version precondition failed; reload remote state before retrying."
	case http.StatusUnprocessableEntity:
		return "Request parameters failed validation; fix inputs and submit a new operation."
	case http.StatusTooManyRequests:
		return "Upstream rate limit reached; wait for Retry-After before retrying."
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "Upstream gateway is temporarily unavailable; retry with backoff."
	default:
		return "Upstream extension request failed; inspect structured code and request_id."
	}
}

// SanitizeLegacyErrorText filters legacy persisted error strings (e.g. historical
// raw JSON/HTTP bodies stored in SQLite last_error) on the read/migration path so
// secrets, auth codes, cookies, proxy creds, PATs, or nested error payloads are
// never leaked to APIs or logs.
func SanitizeLegacyErrorText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	// Already canonical clean code.
	if safe := sanitizeCandidateCode(trimmed); safe != "" {
		return safe
	}
	// Check if raw already matches our structured projection format without leaking extra body text.
	var status int
	if m := legacyStatusRE.FindStringSubmatch(trimmed); len(m) == 2 {
		if parsed, err := strconv.Atoi(m[1]); err == nil {
			status = parsed
		}
	}
	var code string
	if m := legacyBracketCodeRE.FindStringSubmatch(trimmed); len(m) == 2 {
		code = sanitizeCandidateCode(m[1])
	}
	if code == "" {
		// Try safe extraction only if the legacy text contains an embedded JSON object after colon.
		if idx := strings.IndexByte(trimmed, '{'); idx >= 0 {
			code = ExtractSafeErrorCode([]byte(trimmed[idx:]))
		}
	}
	if code == "" {
		code = normalizeFallbackCode("", status)
	}
	var reqID string
	if m := legacyReqIDRE.FindStringSubmatch(trimmed); len(m) == 2 {
		reqID = sanitizeCandidateRequestID(m[1])
	}
	// If the legacy text contains obvious sensitive markers and no explicit structured status,
	// force the generic redacted placeholder.
	lower := strings.ToLower(trimmed)
	if status == 0 && (strings.Contains(lower, "://") ||
		strings.Contains(lower, "cookie") ||
		strings.Contains(lower, "authorization") ||
		strings.Contains(lower, "bearer") ||
		strings.Contains(lower, "code=") ||
		strings.Contains(lower, "pat_") ||
		strings.Contains(lower, "ghp_") ||
		strings.Contains(lower, "sk-") ||
		strings.Contains(trimmed, "{")) {
		return "redacted_legacy_error"
	}
	if status > 0 {
		out := SanitizedError{Status: status, Code: code, RequestID: reqID}
		return out.Summary()
	}
	// Safe short sentinel errors emitted by Manager itself (e.g. startup cleanup reasons).
	if strings.HasPrefix(lower, "startup_cleanup_") ||
		lower == "boot_id changed on cpa restart" ||
		lower == "invalid put outbox payload" ||
		lower == "legacy or empty binding_rev" ||
		lower == "effective policy deadline expired before dispatch" ||
		lower == "missing effective policy deadline" ||
		lower == "cancelled_by_policy_change" ||
		lower == "deadline_expired" ||
		lower == "redacted_legacy_error" {
		return trimmed
	}
	if reqID != "" {
		return SanitizedError{Code: code, RequestID: reqID}.Summary()
	}
	return "redacted_legacy_error"
}
