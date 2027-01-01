package extoauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
)

type stubAuthority struct {
	snap       cpaext.AuthoritySnapshot
	writable   bool
	readReason string
	lastReq    cpaext.ManagementRequest
	resp       cpaext.ManagementResponse
	doErr      error
}

func (s *stubAuthority) Snapshot(context.Context) (cpaext.AuthoritySnapshot, error) {
	return s.snap, nil
}
func (s *stubAuthority) Capabilities(context.Context) (cpaext.CapabilitiesDTO, bool, error) {
	return s.snap.Capabilities, s.snap.Supported, nil
}
func (s *stubAuthority) Do(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
	s.lastReq = req
	if s.doErr != nil {
		return cpaext.ManagementResponse{}, s.doErr
	}
	return s.resp, nil
}
func (s *stubAuthority) WriteAllowed(context.Context) (bool, string) {
	return s.writable, s.readReason
}

func TestHandler_ProxyBindsClientSessionAndConnectionEpochWithoutV0Fallback(t *testing.T) {
	auth := &stubAuthority{
		writable: true,
		snap: cpaext.AuthoritySnapshot{
			Mode:              cpaext.ModeExternal,
			ConnectionEpoch:   42,
			ServerID:          "srv-1",
			IdentityPersisted: true,
			BootID:            "boot-1",
			Supported:         true,
			Writable:          true,
			Capabilities: cpaext.CapabilitiesDTO{
				Capabilities: []string{cpaext.CapOAuthExtensionsV1},
				OAuthChannels: map[string]cpaext.OAuthChannelCapabilityDTO{
					cpaext.ChannelQoderCN: {
						Login:     cpaext.CapStateVerified,
						Import:    cpaext.CapStateVerified,
						Refresh:   cpaext.CapStateVerified,
						Models:    cpaext.CapStateVerified,
						Inference: cpaext.CapStateVerified,
						Streaming: cpaext.CapStateVerified,
						Quota:     cpaext.CapStateVerified,
						Groupable: cpaext.CapStateVerified,
						Region:    "cn",
					},
				},
			},
		},
		resp: cpaext.ManagementResponse{
			StatusCode: http.StatusCreated,
			Body:       []byte(`{"session_id":"s-1","provider":"qoder-cn","status":"pending"}`),
		},
	}

	router := &extmount.Router{OAuthHandler: NewHandler(auth)}

	// 1. GET /oauth/channels returns capability matrix.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v2/extensions/oauth/channels", nil)
	router.ServeSubpath(w, req, "oauth/channels", true)
	if w.Code != http.StatusOK {
		t.Fatalf("channels status = %d, body = %s", w.Code, w.Body.String())
	}
	var chResp cpaext.OAuthExtensionChannelsResponseDTO
	if err := json.Unmarshal(w.Body.Bytes(), &chResp); err != nil {
		t.Fatalf("unmarshal channels: %v", err)
	}
	if !chResp.Supported || chResp.Channels[cpaext.ChannelQoderCN].Login != cpaext.CapStateVerified {
		t.Fatalf("unexpected channels response: %+v", chResp)
	}

	// 2. Missing X-CPAMP-Client-Session -> 400.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v2/extensions/oauth/sessions", strings.NewReader(`{"provider":"qoder-cn"}`))
	router.ServeSubpath(w, req, "oauth/sessions", true)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing session status = %d, want 400", w.Code)
	}

	// 3. Valid POST /oauth/sessions forwards X-CPAMP-Client-Session & X-CPAMP-Connection-Epoch to /v8/management/extensions/oauth/sessions.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v2/extensions/oauth/sessions", strings.NewReader(`{"provider":"qoder-cn"}`))
	req.Header.Set(cpaext.HeaderClientSession, "tab-session-abc")
	router.ServeSubpath(w, req, "oauth/sessions", true)
	if w.Code != http.StatusCreated {
		t.Fatalf("create session status = %d, body = %s", w.Code, w.Body.String())
	}
	if auth.lastReq.Path != "/v8/management/extensions/oauth/sessions" {
		t.Fatalf("proxied path = %q, want /v8/management/extensions/oauth/sessions", auth.lastReq.Path)
	}
	if auth.lastReq.Headers.Get(cpaext.HeaderClientSession) != "tab-session-abc" {
		t.Fatalf("forwarded client session = %q", auth.lastReq.Headers.Get(cpaext.HeaderClientSession))
	}
	if auth.lastReq.Headers.Get(cpaext.HeaderConnectionEpoch) != "42" {
		t.Fatalf("forwarded connection epoch = %q, want 42", auth.lastReq.Headers.Get(cpaext.HeaderConnectionEpoch))
	}

	// 4. Unextended official CPA without oauth_extensions_v1 returns 501 (no /v0 fallback).
	auth.snap.Capabilities.Capabilities = []string{}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v2/extensions/oauth/import", strings.NewReader(`{"provider":"qoder-cn","mode":"pat","token":"x"}`))
	req.Header.Set(cpaext.HeaderClientSession, "tab-session-abc")
	router.ServeSubpath(w, req, "oauth/import", true)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("unsupported CPA status = %d, want 501", w.Code)
	}
}

func TestStage6_V28_SanitizesUpstreamErrorSecretsAndPreservesDeviceChallenge(t *testing.T) {
	const (
		markerAuthCode = "SYNTH_AUTH_CODE_7711"
		markerCookie   = "SYNTH_COOKIE_SESSION_8822"
		markerProxy    = "SYNTH_PROXY_PASS_9933"
		markerPAT      = "pat_SYNTH_TOKEN_4455"
		markerNested   = "SYNTH_NESTED_SECRET_6677"
	)

	allMarkers := []string{
		markerAuthCode,
		markerCookie,
		markerProxy,
		markerPAT,
		markerNested,
		"SYNTH_",
	}

	t.Run("non-2xx CPA error bodies and ManagementStatusError redact all synthetic markers", func(t *testing.T) {
		errorCases := []struct {
			name         string
			subpath      string
			method       string
			reqBody      string
			cpaStatus    int
			cpaBody      string
			cpaReqID     string
			viaStatusErr bool
			wantCode     string
		}{
			{
				name:      "callback_auth_code_and_cookie_in_400",
				subpath:   "oauth/sessions/sess-1/callback",
				method:    http.MethodPost,
				reqBody:   `{"callback_url":"http://localhost/cb?code=x"}`,
				cpaStatus: http.StatusBadRequest,
				cpaBody:   `{"error":"invalid_grant","message":"code=` + markerAuthCode + ` Cookie: sid=` + markerCookie + `"}`,
				cpaReqID:  "req-v28-oauth-1",
				wantCode:  "invalid_grant",
			},
			{
				name:      "import_proxy_creds_and_pat_in_502",
				subpath:   "oauth/import",
				method:    http.MethodPost,
				reqBody:   `{"provider":"qoder-cn","mode":"pat","token":"x"}`,
				cpaStatus: http.StatusBadGateway,
				cpaBody:   `{"error":"` + markerPAT + `","message":"dial http://u:` + markerProxy + `@proxy.internal:3128 failed"}`,
				cpaReqID:  "req-v28-oauth-2",
				wantCode:  "cpa_oauth_error",
			},
			{
				name:      "nested_json_upstream_error_in_500",
				subpath:   "oauth/sessions",
				method:    http.MethodPost,
				reqBody:   `{"provider":"qoder-cn","flow":"device"}`,
				cpaStatus: http.StatusInternalServerError,
				cpaBody:   `{"error":{"code":"upstream_failed","message":"nested=` + markerNested + ` Cookie: a=` + markerCookie + `"}}`,
				cpaReqID:  "req-v28-oauth-3",
				wantCode:  "upstream_failed",
			},
			{
				name:         "outer_401_management_status_error",
				subpath:      "oauth/sessions",
				method:       http.MethodPost,
				reqBody:      `{"provider":"qoder-cn","flow":"device"}`,
				cpaStatus:    http.StatusUnauthorized,
				cpaBody:      `{"error":"unauthorized","message":"Bearer ` + markerPAT + ` proxy=http://u:` + markerProxy + `@h"}`,
				cpaReqID:     "req-v28-oauth-4",
				viaStatusErr: true,
				wantCode:     "unauthorized",
			},
		}

		for _, tc := range errorCases {
			t.Run(tc.name, func(t *testing.T) {
				hdr := http.Header{}
				hdr.Set("X-Request-ID", tc.cpaReqID)
				auth := &stubAuthority{
					writable: true,
					snap: cpaext.AuthoritySnapshot{
						Mode:              cpaext.ModeManaged,
						ConnectionEpoch:   3,
						ServerID:          "srv-v28-oauth",
						IdentityPersisted: true,
						BootID:            "boot-v28-oauth",
						Supported:         true,
						Writable:          true,
						Capabilities: cpaext.CapabilitiesDTO{
							Capabilities: []string{cpaext.CapOAuthExtensionsV1},
						},
					},
				}
				if tc.viaStatusErr {
					auth.doErr = cpaext.NewManagementStatusError("/v8/management/extensions/oauth/sessions", tc.cpaStatus, http.StatusText(tc.cpaStatus), hdr, []byte(tc.cpaBody))
				} else {
					auth.resp = cpaext.ManagementResponse{
						StatusCode: tc.cpaStatus,
						Headers:    hdr,
						Body:       []byte(tc.cpaBody),
					}
				}

				router := &extmount.Router{OAuthHandler: NewHandler(auth)}
				req := httptest.NewRequest(tc.method, "/api/v2/extensions/"+tc.subpath, strings.NewReader(tc.reqBody))
				req.Header.Set(cpaext.HeaderClientSession, "tab-v28")
				rec := httptest.NewRecorder()
				router.ServeSubpath(rec, req, tc.subpath, true)

				if rec.Code != tc.cpaStatus {
					t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.cpaStatus, rec.Body.String())
				}
				rawOut := rec.Body.String()
				for _, m := range allMarkers {
					if strings.Contains(rawOut, m) {
						t.Fatalf("HTTP error response leaked synthetic marker %q: %s", m, rawOut)
					}
				}
				var parsed map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
					t.Fatalf("decode sanitized error JSON: %v", err)
				}
				if parsed["code"] != tc.wantCode || parsed["request_id"] != tc.cpaReqID {
					t.Fatalf("sanitized projection = %#v, want code=%q request_id=%q", parsed, tc.wantCode, tc.cpaReqID)
				}
			})
		}
	})

	t.Run("2xx device authorization challenge preserves required challenge fields", func(t *testing.T) {
		challengeBody := `{
			"session_id": "sess-dev-1",
			"provider": "qwencode",
			"flow": "device",
			"status": "pending",
			"user_code": "ABCD-EFGH",
			"verification_uri": "https://example.invalid/device",
			"verification_uri_complete": "https://example.invalid/device?user_code=ABCD-EFGH",
			"poll_interval_sec": 5,
			"expires_at_ms": 1798768900000
		}`
		auth := &stubAuthority{
			writable: true,
			snap: cpaext.AuthoritySnapshot{
				Mode:              cpaext.ModeManaged,
				ConnectionEpoch:   3,
				ServerID:          "srv-v28-oauth",
				IdentityPersisted: true,
				BootID:            "boot-v28-oauth",
				Supported:         true,
				Writable:          true,
				Capabilities: cpaext.CapabilitiesDTO{
					Capabilities: []string{cpaext.CapOAuthExtensionsV1},
				},
			},
			resp: cpaext.ManagementResponse{
				StatusCode: http.StatusCreated,
				Body:       []byte(challengeBody),
			},
		}

		router := &extmount.Router{OAuthHandler: NewHandler(auth)}
		req := httptest.NewRequest(http.MethodPost, "/api/v2/extensions/oauth/sessions", strings.NewReader(`{"provider":"qwencode","flow":"device"}`))
		req.Header.Set(cpaext.HeaderClientSession, "tab-dev")
		rec := httptest.NewRecorder()
		router.ServeSubpath(rec, req, "oauth/sessions", true)

		if rec.Code != http.StatusCreated {
			t.Fatalf("device challenge status = %d, want 201; body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode device challenge: %v", err)
		}
		if out["session_id"] != "sess-dev-1" ||
			out["user_code"] != "ABCD-EFGH" ||
			out["verification_uri"] != "https://example.invalid/device" ||
			out["verification_uri_complete"] != "https://example.invalid/device?user_code=ABCD-EFGH" {
			t.Fatalf("device challenge fields lost: %#v", out)
		}
	})
}
