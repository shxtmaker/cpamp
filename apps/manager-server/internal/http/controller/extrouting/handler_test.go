package extrouting

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/extmount"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/http/middleware"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/cpaext"
	svc "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/service/extrouting"
)

type stubAuthority struct {
	mu       sync.Mutex
	snap     cpaext.AuthoritySnapshot
	targets  []cpaext.RoutingTargetDTO
	policy   cpaext.GroupPolicyDTO
	putDelay chan struct{}
}

func newStubAuthority() *stubAuthority {
	return &stubAuthority{
		snap: cpaext.AuthoritySnapshot{
			Mode:              cpaext.ModeManaged,
			InstallationID:    "inst-http",
			ConnectionID:      "conn-http",
			ConnectionEpoch:   1,
			ServerID:          "srv-http",
			IdentityPersisted: true,
			BootID:            "boot-http",
			Supported:         true,
			Writable:          true,
			Capabilities: cpaext.CapabilitiesDTO{
				ServerID:          "srv-http",
				IdentityPersisted: true,
				BootID:            "boot-http",
				ContractVersion:   "v1",
				AppliedRev:        1,
				Capabilities:      []string{cpaext.CapGroupRoutingV1},
			},
		},
		targets: []cpaext.RoutingTargetDTO{
			{TargetID: "p1", TargetKind: "provider", Provider: "openai", DisplayName: "P1", StaticID: "p1", BindingRev: "b1", Available: true},
		},
		policy: cpaext.GroupPolicyDTO{
			ServerID:   "srv-http",
			BootID:     "boot-http",
			AppliedRev: 1,
			ETag:       `"etag-1"`,
			ProviderGroups: []cpaext.ProviderGroupDTO{
				{ID: "primary", Enabled: true, Strategy: "round-robin", Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1", Weight: 1}}},
			},
			GroupRouting: cpaext.GroupRoutingDTO{
				Enabled:       true,
				MaxAttempts:   3,
				DefaultGroup:  "primary",
				UnboundPolicy: "default",
			},
		},
	}
}

func (a *stubAuthority) Snapshot(_ context.Context) (cpaext.AuthoritySnapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snap, nil
}

func (a *stubAuthority) Capabilities(_ context.Context) (cpaext.CapabilitiesDTO, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snap.Capabilities, a.snap.Supported, nil
}

func (a *stubAuthority) WriteAllowed(_ context.Context) (bool, string) { return true, "" }

func (a *stubAuthority) Do(_ context.Context, req cpaext.ManagementRequest) (cpaext.ManagementResponse, error) {
	a.mu.Lock()
	delay := a.putDelay
	a.mu.Unlock()
	if req.Method == http.MethodPut && delay != nil {
		<-delay
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	headers := http.Header{}
	headers.Set("X-CPA-SERVER-ID", a.snap.ServerID)
	headers.Set("X-CPA-Boot-ID", a.snap.BootID)

	switch {
	case req.Method == http.MethodGet && req.Path == "/v8/management/routing/targets":
		raw, _ := json.Marshal(cpaext.RoutingTargetsDTO{
			ServerID:   a.snap.ServerID,
			BootID:     a.snap.BootID,
			AppliedRev: a.policy.AppliedRev,
			Targets:    a.targets,
		})
		return cpaext.ManagementResponse{StatusCode: http.StatusOK, Headers: headers, Body: raw, ServerID: a.snap.ServerID, ConnectionEpoch: a.snap.ConnectionEpoch}, nil
	case req.Method == http.MethodGet && req.Path == "/v8/management/routing/group-policy":
		headers.Set("ETag", a.policy.ETag)
		raw, _ := json.Marshal(a.policy)
		return cpaext.ManagementResponse{StatusCode: http.StatusOK, Headers: headers, Body: raw, ServerID: a.snap.ServerID, ConnectionEpoch: a.snap.ConnectionEpoch}, nil
	case req.Method == http.MethodPut && req.Path == "/v8/management/routing/group-policy":
		if strings.Trim(req.Headers.Get("If-Match"), `"`) != strings.Trim(a.policy.ETag, `"`) {
			return cpaext.ManagementResponse{StatusCode: http.StatusPreconditionFailed, Headers: headers, Body: []byte(`{"error":"precondition_failed"}`), ServerID: a.snap.ServerID, ConnectionEpoch: a.snap.ConnectionEpoch}, nil
		}
		var body cpaext.GroupPolicyPutRequestDTO
		_ = json.Unmarshal(req.Body, &body)
		a.policy.AppliedRev++
		a.policy.ETag = fmt.Sprintf(`"etag-%d"`, a.policy.AppliedRev)
		a.policy.ProviderGroups = body.ProviderGroups
		a.policy.GroupRouting = body.GroupRouting
		headers.Set("ETag", a.policy.ETag)
		raw, _ := json.Marshal(a.policy)
		return cpaext.ManagementResponse{StatusCode: http.StatusOK, Headers: headers, Body: raw, ServerID: a.snap.ServerID, ConnectionEpoch: a.snap.ConnectionEpoch}, nil
	default:
		return cpaext.ManagementResponse{StatusCode: http.StatusNotFound, Headers: headers}, nil
	}
}

func TestHTTPHandlerMountedInExtmountRouter(t *testing.T) {
	middleware.ReleaseProcessTrialHold()
	t.Cleanup(middleware.ReleaseProcessTrialHold)

	auth := newStubAuthority()
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	routingSvc := svc.New(auth, svc.Options{Clock: func() time.Time { return now }})
	router := &extmount.Router{RoutingHandler: NewHandler(routingSvc)}

	serve := func(method, subpath, session, ifMatch, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/control/api/v2/extensions/"+subpath, strings.NewReader(body))
		if session != "" {
			req.Header.Set(cpaext.HeaderClientSession, session)
		}
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		rec := httptest.NewRecorder()
		router.ServeSubpath(rec, req, subpath, true)
		return rec
	}

	// 1. GET targets and GET group-policy return 200 with ETag.
	targetsRec := serve(http.MethodGet, "routing/targets", "", "", "")
	if targetsRec.Code != http.StatusOK {
		t.Fatalf("GET routing/targets = %d %s", targetsRec.Code, targetsRec.Body.String())
	}
	var targetsResp svc.RoutingTargetsResponse
	if err := json.Unmarshal(targetsRec.Body.Bytes(), &targetsResp); err != nil || targetsResp.Status != svc.StatusOK || len(targetsResp.Targets) != 1 {
		t.Fatalf("unexpected targets response: %+v err=%v", targetsResp, err)
	}

	policyRec := serve(http.MethodGet, "routing/group-policy", "", "", "")
	if policyRec.Code != http.StatusOK || policyRec.Header().Get("ETag") != `"etag-1"` {
		t.Fatalf("GET routing/group-policy = %d etag=%q body=%s", policyRec.Code, policyRec.Header().Get("ETag"), policyRec.Body.String())
	}

	// 2. Weak or wildcard ETag rejected with 412; missing ETag rejected with 428.
	weakRec := serve(http.MethodPut, "routing/group-policy", "tab-1", `W/"etag-1"`, `{"provider-groups":[],"group-routing":{"enabled":false}}`)
	if weakRec.Code != http.StatusPreconditionFailed {
		t.Fatalf("weak If-Match = %d %s, want 412", weakRec.Code, weakRec.Body.String())
	}
	wildcardRec := serve(http.MethodPut, "routing/group-policy", "tab-1", `*`, `{"provider-groups":[],"group-routing":{"enabled":false}}`)
	if wildcardRec.Code != http.StatusPreconditionFailed {
		t.Fatalf("wildcard If-Match = %d %s, want 412", wildcardRec.Code, wildcardRec.Body.String())
	}
	missingETagRec := serve(http.MethodPut, "routing/group-policy", "tab-1", "", `{"provider-groups":[],"group-routing":{"enabled":false}}`)
	if missingETagRec.Code != http.StatusPreconditionRequired {
		t.Fatalf("missing If-Match = %d %s, want 428", missingETagRec.Code, missingETagRec.Body.String())
	}

	// 3. Preview default -> deny, then save with preview_id and matching session.
	previewBody, _ := json.Marshal(svc.RoutingPreviewRequest{
		ProviderGroups: auth.policy.ProviderGroups,
		GroupRouting: cpaext.GroupRoutingDTO{
			Enabled:       true,
			MaxAttempts:   3,
			DefaultGroup:  "primary",
			UnboundPolicy: "deny",
		},
		SampleModel: "gpt-5",
	})
	prevRec := serve(http.MethodPost, "routing/preview", "tab-1", "", string(previewBody))
	if prevRec.Code != http.StatusOK {
		t.Fatalf("POST routing/preview = %d %s", prevRec.Code, prevRec.Body.String())
	}
	var prevResp svc.RoutingPreviewResponse
	if err := json.Unmarshal(prevRec.Body.Bytes(), &prevResp); err != nil || !prevResp.Valid || prevResp.PreviewID == "" {
		t.Fatalf("unexpected preview response: %+v err=%v", prevResp, err)
	}

	// Wrong session must receive 409 Conflict.
	saveBody, _ := json.Marshal(svc.GroupPolicySaveRequest{
		ETag:           `"etag-1"`,
		PreviewID:      prevResp.PreviewID,
		ProviderGroups: auth.policy.ProviderGroups,
		GroupRouting: cpaext.GroupRoutingDTO{
			Enabled:       true,
			MaxAttempts:   3,
			DefaultGroup:  "primary",
			UnboundPolicy: "deny",
		},
	})
	wrongSessRec := serve(http.MethodPut, "routing/group-policy", "tab-other", `"etag-1"`, string(saveBody))
	if wrongSessRec.Code != http.StatusConflict {
		t.Fatalf("wrong session PUT = %d %s, want 409", wrongSessRec.Code, wrongSessRec.Body.String())
	}

	// Correct session succeeds with 200 and updated ETag.
	okSaveRec := serve(http.MethodPut, "routing/group-policy", "tab-1", `"etag-1"`, string(saveBody))
	if okSaveRec.Code != http.StatusOK || okSaveRec.Header().Get("ETag") != `"etag-2"` {
		t.Fatalf("valid PUT = %d etag=%q body=%s", okSaveRec.Code, okSaveRec.Header().Get("ETag"), okSaveRec.Body.String())
	}

	// 4. Stale ETag receives 412 Precondition Failed.
	staleBody, _ := json.Marshal(svc.GroupPolicySaveRequest{
		ETag:           `"etag-1"`,
		ProviderGroups: auth.policy.ProviderGroups,
		GroupRouting:   auth.policy.GroupRouting,
	})
	staleRec := serve(http.MethodPut, "routing/group-policy", "tab-1", `"etag-1"`, string(staleBody))
	if staleRec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale ETag PUT = %d %s, want 412", staleRec.Code, staleRec.Body.String())
	}

	// 5. Method/path/body guards.
	if rec := serve(http.MethodDelete, "routing/targets", "", "", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE routing/targets = %d, want 405", rec.Code)
	}
	if rec := serve(http.MethodGet, "routing/unknown", "", "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET routing/unknown = %d, want 404", rec.Code)
	}
	if rec := serve(http.MethodPost, "routing/preview", "tab-1", "", `{"group-routing":{}}{"extra":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON = %d, want 400", rec.Code)
	}
	oversized := bytes.Repeat([]byte("a"), int(maxRoutingRequestBodyBytes)+128)
	reqBig := httptest.NewRequest(http.MethodPost, "/control/api/v2/extensions/routing/preview", bytes.NewReader(oversized))
	recBig := httptest.NewRecorder()
	router.ServeSubpath(recBig, reqBig, "routing/preview", true)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", recBig.Code)
	}
}

func TestHTTPHandlerTrialHoldUninitializedAndWriteFreeze(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "http_trial.sqlite")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })

	auth := newStubAuthority()
	routingSvc := svc.New(auth, svc.Options{DB: rawDB})
	router := &extmount.Router{RoutingHandler: NewHandler(routingSvc)}

	middleware.EngageProcessTrialHold()
	middleware.EngageProcessStartupWriteFreeze()
	t.Cleanup(middleware.ReleaseProcessTrialHold)

	// Unmigrated DB + Trial Hold: GET targets/policy return 200 trial_hold_uninitialized.
	for _, sub := range []string{"routing/targets", "routing/group-policy"} {
		req := httptest.NewRequest(http.MethodGet, "/control/api/v2/extensions/"+sub, nil)
		rec := httptest.NewRecorder()
		router.ServeSubpath(rec, req, sub, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s during Trial Hold = %d %s, want 200", sub, rec.Code, rec.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload["status"] != svc.StatusTrialHoldUninitialized {
			t.Fatalf("GET %s payload = %s, want status=%s", sub, rec.Body.String(), svc.StatusTrialHoldUninitialized)
		}
	}

	// Read-only POST routing/preview still returns 200 without writing SQLite.
	prevBody, _ := json.Marshal(svc.RoutingPreviewRequest{
		ProviderGroups: auth.policy.ProviderGroups,
		GroupRouting:   auth.policy.GroupRouting,
	})
	prevReq := httptest.NewRequest(http.MethodPost, "/control/api/v2/extensions/routing/preview", bytes.NewReader(prevBody))
	prevRec := httptest.NewRecorder()
	router.ServeSubpath(prevRec, prevReq, "routing/preview", true)
	if prevRec.Code != http.StatusOK {
		t.Fatalf("POST routing/preview during Trial Hold = %d %s, want 200", prevRec.Code, prevRec.Body.String())
	}

	// Mutating PUT routing/group-policy returns 503 during Trial Hold.
	putReq := httptest.NewRequest(http.MethodPut, "/control/api/v2/extensions/routing/group-policy", strings.NewReader(`{"etag":"\"etag-1\"","provider-groups":[],"group-routing":{"enabled":false}}`))
	putReq.Header.Set("If-Match", `"etag-1"`)
	putRec := httptest.NewRecorder()
	router.ServeSubpath(putRec, putReq, "routing/group-policy", true)
	if putRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT routing/group-policy during Trial Hold = %d %s, want 503", putRec.Code, putRec.Body.String())
	}

	// Release Trial Hold and migrate -> live reads and writes succeed.
	middleware.ReleaseProcessTrialHold()
	if err := sqlite.MigrateExtCPAWave1(rawDB); err != nil {
		t.Fatalf("MigrateExtCPAWave1: %v", err)
	}
	getAfter := httptest.NewRequest(http.MethodGet, "/control/api/v2/extensions/routing/targets", nil)
	getAfterRec := httptest.NewRecorder()
	router.ServeSubpath(getAfterRec, getAfter, "routing/targets", true)
	if getAfterRec.Code != http.StatusOK || !strings.Contains(getAfterRec.Body.String(), `"status":"ok"`) {
		t.Fatalf("GET routing/targets after Trial Hold release = %d %s", getAfterRec.Code, getAfterRec.Body.String())
	}
}

func TestHTTPHandlerConcurrentSameETagReturns412(t *testing.T) {
	middleware.ReleaseProcessTrialHold()
	t.Cleanup(middleware.ReleaseProcessTrialHold)

	auth := newStubAuthority()
	gate := make(chan struct{})
	auth.putDelay = gate
	routingSvc := svc.New(auth, svc.Options{})
	router := &extmount.Router{RoutingHandler: NewHandler(routingSvc)}

	bodyBytes, _ := json.Marshal(svc.GroupPolicySaveRequest{
		ETag:           `"etag-1"`,
		ProviderGroups: auth.policy.ProviderGroups,
		GroupRouting: cpaext.GroupRoutingDTO{
			Enabled:       true,
			MaxAttempts:   4,
			DefaultGroup:  "primary",
			UnboundPolicy: "default",
		},
	})

	codes := make(chan int, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			ready.Done()
			req := httptest.NewRequest(http.MethodPut, "/control/api/v2/extensions/routing/group-policy", bytes.NewReader(bodyBytes))
			req.Header.Set("If-Match", `"etag-1"`)
			req.Header.Set(cpaext.HeaderClientSession, "tab-concurrent")
			rec := httptest.NewRecorder()
			router.ServeSubpath(rec, req, "routing/group-policy", true)
			codes <- rec.Code
		}()
	}
	ready.Wait()
	close(gate)

	got200, got412 := 0, 0
	for i := 0; i < 2; i++ {
		switch code := <-codes; code {
		case http.StatusOK:
			got200++
		case http.StatusPreconditionFailed:
			got412++
		default:
			t.Fatalf("unexpected HTTP status in concurrent PUT: %d", code)
		}
	}
	if got200 != 1 || got412 != 1 {
		t.Fatalf("concurrent HTTP same-ETag PUT got 200=%d 412=%d, want 1 and 1", got200, got412)
	}
}
