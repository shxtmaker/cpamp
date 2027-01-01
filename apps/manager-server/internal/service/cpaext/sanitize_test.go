package cpaext

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSanitize_SyntheticMarkersNeverLeak(t *testing.T) {
	const (
		markerAuthCode = "code=SYNTH_OAUTH_CODE_9f8e7d"
		markerCookie   = "session_id=SYNTH_COOKIE_abcdef123456"
		markerProxy    = "http://synth_user:SYNTH_PROXY_PASS@127.0.0.1:8888"
		markerPAT      = "ghp_SYNTHETICPATTOKEN1234567890"
		markerSK       = "sk-SYNTHETICKEY999888777"
		markerNested   = "NESTED_SECRET_STACK_TRACE_XYZ"
	)

	cases := []struct {
		name   string
		status int
		hdr    http.Header
		body   string
		wantCd string
	}{
		{
			name:   "oauth_auth_code_in_error_message",
			status: http.StatusBadRequest,
			hdr:    http.Header{"X-Request-Id": {"req-oauth-1"}},
			body:   `{"error":"invalid_grant","message":"callback failed: ` + markerAuthCode + `"}`,
			wantCd: "invalid_grant",
		},
		{
			name:   "cookie_and_proxy_creds_in_raw_body",
			status: http.StatusBadGateway,
			hdr:    http.Header{"X-CPA-Request-ID": {"req-gw-2"}, "Set-Cookie": {markerCookie}},
			body:   `upstream dial failed via ` + markerProxy + ` with Cookie: ` + markerCookie,
			wantCd: "bad_gateway",
		},
		{
			name:   "pat_disguised_as_error_code",
			status: http.StatusUnauthorized,
			hdr:    http.Header{"Retry-After": {"15"}},
			body:   `{"error":"` + markerPAT + `","message":"rejected ` + markerSK + `"}`,
			wantCd: "unauthorized",
		},
		{
			name:   "nested_json_error_preserves_safe_code_only",
			status: http.StatusConflict,
			hdr:    http.Header{},
			body:   `{"request_id":"req-nested-4","error":{"code":"binding_rev_mismatch","message":"` + markerNested + `","details":{"cookie":"` + markerCookie + `","proxy":"` + markerProxy + `","token":"` + markerPAT + `"}}}`,
			wantCd: "binding_rev_mismatch",
		},
		{
			name:   "non_2xx_rate_limit_retryable",
			status: http.StatusTooManyRequests,
			hdr:    http.Header{"Retry-After": {"30"}, "X-Request-ID": {"req-rl-5"}},
			body:   `{"code":"rate_limited","error_description":"` + markerAuthCode + ` ` + markerSK + `"}`,
			wantCd: "rate_limited",
		},
	}

	allMarkers := []string{markerAuthCode, markerCookie, markerProxy, markerPAT, markerSK, markerNested, "SYNTH_OAUTH_CODE", "SYNTH_COOKIE", "SYNTH_PROXY_PASS", "SYNTHETICPATTOKEN", "SYNTHETICKEY"}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proj := ProjectManagementError(tc.status, tc.hdr, []byte(tc.body), "", 1700000000000)
			if proj.Code != tc.wantCd {
				t.Fatalf("code = %q, want %q", proj.Code, tc.wantCd)
			}
			if proj.Status != tc.status {
				t.Fatalf("status = %d, want %d", proj.Status, tc.status)
			}
			rawJSON, _ := json.Marshal(proj.ToMap())
			combined := proj.Summary() + " " + string(rawJSON)
			for _, m := range allMarkers {
				if strings.Contains(combined, m) {
					t.Fatalf("sanitized projection leaked marker %q in: %s", m, combined)
				}
			}

			// Verify ManagementStatusError wraps cleanly without storing raw body.
			mErr := NewManagementStatusError("/v8/management/extensions/test", tc.status, http.StatusText(tc.status), tc.hdr, []byte(tc.body))
			if mErr.Body != "" {
				t.Fatalf("ManagementStatusError.Body must be empty, got %q", mErr.Body)
			}
			for _, m := range allMarkers {
				if strings.Contains(mErr.Error(), m) {
					t.Fatalf("ManagementStatusError.Error() leaked marker %q: %s", m, mErr.Error())
				}
			}
		})
	}
}

func TestSanitizeLegacyErrorText(t *testing.T) {
	rawLegacy := `HTTP 409 conflict: {"error":"slot_revision_conflict","message":"Bearer sk-SECRET123 http://u:p@proxy:8080 Cookie: sid=XYZ code=AUTHCODE"}`
	got := SanitizeLegacyErrorText(rawLegacy)
	if got != "HTTP 409 (slot_revision_conflict)" {
		t.Fatalf("SanitizeLegacyErrorText = %q, want %q", got, "HTTP 409 (slot_revision_conflict)")
	}
	for _, secret := range []string{"sk-SECRET123", "proxy:8080", "sid=XYZ", "AUTHCODE", "Bearer"} {
		if strings.Contains(got, secret) {
			t.Fatalf("legacy sanitizer leaked %q in %q", secret, got)
		}
	}

	if got := SanitizeLegacyErrorText("raw dial tcp http://admin:pass@10.0.0.1:8080 failed"); got != "redacted_legacy_error" {
		t.Fatalf("expected redacted_legacy_error, got %q", got)
	}
	if got := SanitizeLegacyErrorText("startup_cleanup_stale_boot_id"); got != "startup_cleanup_stale_boot_id" {
		t.Fatalf("expected sentinel preserved, got %q", got)
	}
}

func TestParseRetryAfterHeaderWithClock(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := ParseRetryAfterHeaderWithClock(http.Header{"Retry-After": {"45"}}, now); got != 45 {
		t.Fatalf("integer Retry-After = %d, want 45", got)
	}
	future := now.Add(20 * time.Second).Format(http.TimeFormat)
	if got := ParseRetryAfterHeaderWithClock(http.Header{"Retry-After": {future}}, now); got != 20 {
		t.Fatalf("HTTP-date Retry-After = %d, want 20", got)
	}
	if got := ParseRetryAfterHeaderWithClock(http.Header{"Retry-After": {"99999"}}, now); got != 3600 {
		t.Fatalf("capped Retry-After = %d, want 3600", got)
	}
}

func TestRuntimeOverrideSlotDTO_EffectiveStatusTriState(t *testing.T) {
	tr := true
	fa := false
	cases := []struct {
		name string
		slot RuntimeOverrideSlotDTO
		want string
	}{
		{"binding_mismatch_overrides_active", RuntimeOverrideSlotDTO{Active: true, BindingMatched: &fa, Status: "active"}, "binding_mismatch"},
		{"missing_binding_matched_is_unverified", RuntimeOverrideSlotDTO{Active: true, BindingMatched: nil}, "unverified"},
		{"suppressed_overrides_active", RuntimeOverrideSlotDTO{Active: true, Suppressed: true, BindingMatched: &tr}, "suppressed"},
		{"active_when_matched_and_not_suppressed", RuntimeOverrideSlotDTO{Active: true, BindingMatched: &tr}, "active"},
		{"explicit_expired", RuntimeOverrideSlotDTO{Active: false, Status: "expired", BindingMatched: &tr}, "expired"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.slot.EffectiveStatus(); got != tc.want {
				t.Fatalf("EffectiveStatus() = %q, want %q", got, tc.want)
			}
		})
	}
}
