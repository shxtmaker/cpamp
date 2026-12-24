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
