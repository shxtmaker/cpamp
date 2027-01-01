package extrouting

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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
				Capabilities:      []string{cpaext.CapGroupRoutingV1, cpaext.CapGroupBindingGuardV1},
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
		ETag:                    `"etag-1"`,
		ExpectedAppliedRev:      svc.SafeUint64Ptr(1),
		ExpectedServerID:        "srv-http",
		ExpectedBootID:          "boot-http",
		ExpectedConnectionEpoch: svc.SafeUint64Ptr(1),
		ProviderGroups:          auth.policy.ProviderGroups,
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
		ETag:                    `"etag-1"`,
		ExpectedAppliedRev:      svc.SafeUint64Ptr(1),
		ExpectedServerID:        "srv-http",
		ExpectedBootID:          "boot-http",
		ExpectedConnectionEpoch: svc.SafeUint64Ptr(1),
		PreviewID:               prevResp.PreviewID,
		ProviderGroups:          auth.policy.ProviderGroups,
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
		ETag:                    `"etag-1"`,
		ExpectedAppliedRev:      svc.SafeUint64Ptr(2),
		ExpectedServerID:        "srv-http",
		ExpectedBootID:          "boot-http",
		ExpectedConnectionEpoch: svc.SafeUint64Ptr(1),
		ProviderGroups:          auth.policy.ProviderGroups,
		GroupRouting:            auth.policy.GroupRouting,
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
		ETag:                    `"etag-1"`,
		ExpectedAppliedRev:      svc.SafeUint64Ptr(1),
		ExpectedServerID:        "srv-http",
		ExpectedBootID:          "boot-http",
		ExpectedConnectionEpoch: svc.SafeUint64Ptr(1),
		ProviderGroups:          auth.policy.ProviderGroups,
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

func TestHTTPHandlerPreviewRequired428ContractAndRecovery(t *testing.T) {
	middleware.ReleaseProcessTrialHold()
	t.Cleanup(middleware.ReleaseProcessTrialHold)

	// Load the shared F07 contract fixture to assert wire parity.
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve current test file path")
	}
	fixturePath := filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "..", "..", "..", "tests", "fixtures", "group-policy-preview-vectors.json")
	rawFixture, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read shared preview fixture %s: %v", fixturePath, err)
	}
	var fixture struct {
		Contract struct {
			Status          int    `json:"status"`
			Error           string `json:"error"`
			Code            string `json:"code"`
			PreviewRequired bool   `json:"preview_required"`
		} `json:"http_428_preview_required_contract"`
	}
	if err := json.Unmarshal(rawFixture, &fixture); err != nil {
		t.Fatalf("unmarshal shared fixture: %v", err)
	}

	auth := newStubAuthority()
	// Start disabled with unbound-policy=deny (F07 exact scenario).
	auth.policy.GroupRouting.Enabled = false
	auth.policy.GroupRouting.UnboundPolicy = "deny"

	now := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	routingSvc := svc.New(auth, svc.Options{
		Clock:      func() time.Time { return now },
		PreviewTTL: 2 * time.Minute,
	})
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

	nextRouting := auth.policy.GroupRouting
	nextRouting.Enabled = true

	// 1. PUT without preview_id on disabled+deny -> enabled+deny returns HTTP 428
	// with structured preview_required: true and code preview_confirmation_required.
	directBody, _ := json.Marshal(svc.GroupPolicySaveRequest{
		ETag:                    `"etag-1"`,
		ExpectedAppliedRev:      svc.SafeUint64Ptr(1),
		ExpectedServerID:        "srv-http",
		ExpectedBootID:          "boot-http",
		ExpectedConnectionEpoch: svc.SafeUint64Ptr(1),
		ProviderGroups:          auth.policy.ProviderGroups,
		GroupRouting:            nextRouting,
	})
	rec428 := serve(http.MethodPut, "routing/group-policy", "tab-f07", `"etag-1"`, string(directBody))
	if rec428.Code != fixture.Contract.Status {
		t.Fatalf("PUT without preview_id status = %d %s, want %d", rec428.Code, rec428.Body.String(), fixture.Contract.Status)
	}
	var errPayload map[string]any
	if err := json.Unmarshal(rec428.Body.Bytes(), &errPayload); err != nil {
		t.Fatalf("decode 428 body: %v", err)
	}
	if errPayload["error"] != fixture.Contract.Error ||
		errPayload["code"] != fixture.Contract.Code ||
		errPayload["preview_required"] != fixture.Contract.PreviewRequired {
		t.Fatalf("428 body = %#v, want error=%q code=%q preview_required=%v",
			errPayload, fixture.Contract.Error, fixture.Contract.Code, fixture.Contract.PreviewRequired)
	}

	// 2. Missing If-Match returns HTTP 428 precondition_required WITHOUT preview_required: true.
	missingIfMatch := serve(http.MethodPut, "routing/group-policy", "tab-f07", "", `{"provider-groups":[],"group-routing":{"enabled":false}}`)
	if missingIfMatch.Code != http.StatusPreconditionRequired {
		t.Fatalf("missing If-Match status = %d, want 428", missingIfMatch.Code)
	}
	var missingPayload map[string]any
	if err := json.Unmarshal(missingIfMatch.Body.Bytes(), &missingPayload); err != nil {
		t.Fatalf("decode missing If-Match body: %v", err)
	}
	if missingPayload["code"] != "precondition_required" {
		t.Fatalf("missing If-Match code = %v, want precondition_required", missingPayload["code"])
	}
	if _, hasPreviewFlag := missingPayload["preview_required"]; hasPreviewFlag {
		t.Fatalf("missing If-Match 428 must not set preview_required, got %#v", missingPayload)
	}

	// 3. Web catches 428, calls POST /routing/preview -> receives preview_required: true + preview_id.
	prevBody, _ := json.Marshal(svc.RoutingPreviewRequest{
		ETag:                    `"etag-1"`,
		ExpectedAppliedRev:      svc.SafeUint64Ptr(1),
		ExpectedServerID:        "srv-http",
		ExpectedBootID:          "boot-http",
		ExpectedConnectionEpoch: svc.SafeUint64Ptr(1),
		ProviderGroups:          auth.policy.ProviderGroups,
		GroupRouting:            nextRouting,
	})
	prevRec := serve(http.MethodPost, "routing/preview", "tab-f07", "", string(prevBody))
	if prevRec.Code != http.StatusOK {
		t.Fatalf("POST routing/preview = %d %s", prevRec.Code, prevRec.Body.String())
	}
	var prevResp svc.RoutingPreviewResponse
	if err := json.Unmarshal(prevRec.Body.Bytes(), &prevResp); err != nil || !prevResp.Valid || !prevResp.PreviewRequired || prevResp.PreviewID == "" {
		t.Fatalf("unexpected preview response: %+v err=%v", prevResp, err)
	}

	// 4. Advance virtual clock past PreviewTTL -> expired preview_id returns 409 with preview_required: true.
	now = now.Add(3 * time.Minute)
	expiredSaveBody, _ := json.Marshal(svc.GroupPolicySaveRequest{
		ETag:                    `"etag-1"`,
		ExpectedAppliedRev:      svc.SafeUint64Ptr(1),
		ExpectedServerID:        "srv-http",
		ExpectedBootID:          "boot-http",
		ExpectedConnectionEpoch: svc.SafeUint64Ptr(1),
		PreviewID:               prevResp.PreviewID,
		ProviderGroups:          auth.policy.ProviderGroups,
		GroupRouting:            nextRouting,
	})
	expRec := serve(http.MethodPut, "routing/group-policy", "tab-f07", `"etag-1"`, string(expiredSaveBody))
	if expRec.Code != http.StatusConflict {
		t.Fatalf("expired preview PUT = %d %s, want 409", expRec.Code, expRec.Body.String())
	}
	var expPayload map[string]any
	if err := json.Unmarshal(expRec.Body.Bytes(), &expPayload); err != nil {
		t.Fatalf("decode expired preview body: %v", err)
	}
	if expPayload["code"] != "preview_expired" || expPayload["preview_required"] != true {
		t.Fatalf("expired preview body = %#v, want code=preview_expired preview_required=true", expPayload)
	}

	// 5. Re-preview and retry PUT with fresh preview_id succeeds with 200.
	prevRec2 := serve(http.MethodPost, "routing/preview", "tab-f07", "", string(prevBody))
	if prevRec2.Code != http.StatusOK {
		t.Fatalf("second POST routing/preview = %d %s", prevRec2.Code, prevRec2.Body.String())
	}
	var prevResp2 svc.RoutingPreviewResponse
	if err := json.Unmarshal(prevRec2.Body.Bytes(), &prevResp2); err != nil || prevResp2.PreviewID == "" {
		t.Fatalf("unexpected second preview response: %+v err=%v", prevResp2, err)
	}
	okBody, _ := json.Marshal(svc.GroupPolicySaveRequest{
		ETag:                    `"etag-1"`,
		ExpectedAppliedRev:      svc.SafeUint64Ptr(1),
		ExpectedServerID:        "srv-http",
		ExpectedBootID:          "boot-http",
		ExpectedConnectionEpoch: svc.SafeUint64Ptr(1),
		PreviewID:               prevResp2.PreviewID,
		ProviderGroups:          auth.policy.ProviderGroups,
		GroupRouting:            nextRouting,
	})
	okRec := serve(http.MethodPut, "routing/group-policy", "tab-f07", `"etag-1"`, string(okBody))
	if okRec.Code != http.StatusOK || okRec.Header().Get("ETag") != `"etag-2"` {
		t.Fatalf("confirmed PUT = %d etag=%q body=%s", okRec.Code, okRec.Header().Get("ETag"), okRec.Body.String())
	}
}

func TestHTTPHandlerStage5PreconditionsSafeIntAntiSpoofAndGuardHeader(t *testing.T) {
	middleware.ReleaseProcessTrialHold()
	t.Cleanup(middleware.ReleaseProcessTrialHold)

	var (
		mu          sync.Mutex
		lastPUTHdrs http.Header
	)

	// Wrap a real httptest CPA server with cpaext.Authority to verify full header sanitization + X-CPA-Guard: 1.
	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-CPA-SERVER-ID", "srv-http-s5")
		w.Header().Set("X-CPA-Boot-ID", "boot-http-s5")
		switch {
		case r.URL.Path == cpaext.CapabilitiesPath:
			_ = json.NewEncoder(w).Encode(cpaext.CapabilitiesDTO{
				ServerID:          "srv-http-s5",
				IdentityPersisted: true,
				BootID:            "boot-http-s5",
				ContractVersion:   "v1",
				AppliedRev:        4,
				Capabilities:      []string{cpaext.CapGroupRoutingV1, cpaext.CapGroupBindingGuardV1},
			})
		case r.URL.Path == "/v8/management/routing/targets":
			_ = json.NewEncoder(w).Encode(cpaext.RoutingTargetsDTO{
				ServerID: "srv-http-s5", BootID: "boot-http-s5", AppliedRev: 4,
				Targets: []cpaext.RoutingTargetDTO{
					{TargetID: "p1", TargetKind: "provider", Provider: "openai", DisplayName: "P1", StaticID: "p1", BindingRev: "rev-p1", Available: true},
				},
			})
		case r.URL.Path == "/v8/management/routing/group-policy" && r.Method == http.MethodGet:
			w.Header().Set("ETag", `"etag-4"`)
			_ = json.NewEncoder(w).Encode(cpaext.GroupPolicyDTO{
				ServerID: "srv-http-s5", BootID: "boot-http-s5", AppliedRev: 4, ETag: `"etag-4"`,
				ProviderGroups: []cpaext.ProviderGroupDTO{{ID: "primary", Enabled: true, Strategy: "round-robin", Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1", Weight: 1}}}},
				GroupRouting:   cpaext.GroupRoutingDTO{Enabled: true, MaxAttempts: 3, DefaultGroup: "primary", UnboundPolicy: "default"},
			})
		case r.URL.Path == "/v8/management/routing/group-policy" && r.Method == http.MethodPut:
			mu.Lock()
			lastPUTHdrs = r.Header.Clone()
			mu.Unlock()
			w.Header().Set("ETag", `"etag-5"`)
			_ = json.NewEncoder(w).Encode(cpaext.GroupPolicyDTO{
				ServerID: "srv-http-s5", BootID: "boot-http-s5", AppliedRev: 5, ETag: `"etag-5"`,
				ProviderGroups: []cpaext.ProviderGroupDTO{{ID: "primary", Enabled: true, Strategy: "round-robin", Members: []cpaext.GroupMemberDTO{{Kind: "provider", ID: "p1", Weight: 1}}}},
				GroupRouting:   cpaext.GroupRoutingDTO{Enabled: true, MaxAttempts: 3, DefaultGroup: "primary", UnboundPolicy: "default"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cpaSrv.Close()

	bigEpoch := cpaext.MaxJSSafeInteger + 1 // 9007199254740992
	realAuth := cpaext.NewStaticManagedAuthority("inst-s5", "conn-s5", cpaSrv.URL, "secret", bigEpoch, cpaSrv.Client()).
		WithWritePolicy(cpaext.GuardedWritePolicy(cpaext.ActionGroupWrite))
	routingSvc := svc.New(realAuth, svc.Options{})
	router := &extmount.Router{RoutingHandler: NewHandler(routingSvc)}

	// 1. GET group-policy exposes lossless connection_epoch_str and omits unsafe numeric connection_epoch.
	getReq := httptest.NewRequest(http.MethodGet, "/control/api/v2/extensions/routing/group-policy", nil)
	getRec := httptest.NewRecorder()
	router.ServeSubpath(getRec, getReq, "routing/group-policy", true)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET group-policy = %d %s", getRec.Code, getRec.Body.String())
	}
	var getMap map[string]any
	if err := json.Unmarshal(getRec.Body.Bytes(), &getMap); err != nil {
		t.Fatalf("decode GET group-policy: %v", err)
	}
	if _, hasNumeric := getMap["connection_epoch"]; hasNumeric {
		t.Fatalf("unsafe epoch > MAX_SAFE_INTEGER must omit numeric connection_epoch, got %v", getMap["connection_epoch"])
	}
	if getMap["connection_epoch_str"] != "9007199254740992" {
		t.Fatalf("connection_epoch_str = %v, want 9007199254740992", getMap["connection_epoch_str"])
	}

	// 2. Raw JSON integer > Number.MAX_SAFE_INTEGER is rejected with 400 unsafe_integer_precondition.
	unsafeBody := `{"etag":"\"etag-4\"","expected_applied_rev":4,"expected_server_id":"srv-http-s5","expected_boot_id":"boot-http-s5","expected_connection_epoch":9007199254740992,"provider-groups":[],"group-routing":{"enabled":false}}`
	unsafeReq := httptest.NewRequest(http.MethodPut, "/control/api/v2/extensions/routing/group-policy", strings.NewReader(unsafeBody))
	unsafeReq.Header.Set("If-Match", `"etag-4"`)
	unsafeRec := httptest.NewRecorder()
	router.ServeSubpath(unsafeRec, unsafeReq, "routing/group-policy", true)
	if unsafeRec.Code != http.StatusBadRequest || !strings.Contains(unsafeRec.Body.String(), `"unsafe_integer_precondition"`) {
		t.Fatalf("unsafe raw int PUT = %d %s, want 400 unsafe_integer_precondition", unsafeRec.Code, unsafeRec.Body.String())
	}

	// 3. Legacy Web missing preconditions receives 428 client_precondition_required with refresh_required=true.
	legacyBody := `{"etag":"\"etag-4\"","provider-groups":[],"group-routing":{"enabled":false}}`
	legacyReq := httptest.NewRequest(http.MethodPut, "/control/api/v2/extensions/routing/group-policy", strings.NewReader(legacyBody))
	legacyReq.Header.Set("If-Match", `"etag-4"`)
	legacyRec := httptest.NewRecorder()
	router.ServeSubpath(legacyRec, legacyReq, "routing/group-policy", true)
	if legacyRec.Code != http.StatusPreconditionRequired {
		t.Fatalf("legacy PUT = %d %s, want 428", legacyRec.Code, legacyRec.Body.String())
	}
	var legacyPayload map[string]any
	_ = json.Unmarshal(legacyRec.Body.Bytes(), &legacyPayload)
	if legacyPayload["code"] != "client_precondition_required" || legacyPayload["refresh_required"] != true {
		t.Fatalf("legacy 428 payload = %#v, want code=client_precondition_required refresh_required=true", legacyPayload)
	}

	// 4. Repeated If-Match headers are rejected with 412 weak_etag_rejected.
	multiReq := httptest.NewRequest(http.MethodPut, "/control/api/v2/extensions/routing/group-policy", strings.NewReader(legacyBody))
	multiReq.Header.Add("If-Match", `"etag-4"`)
	multiReq.Header.Add("If-Match", `"etag-5"`)
	multiRec := httptest.NewRecorder()
	router.ServeSubpath(multiRec, multiReq, "routing/group-policy", true)
	if multiRec.Code != http.StatusPreconditionFailed {
		t.Fatalf("repeated If-Match = %d %s, want 412", multiRec.Code, multiRec.Body.String())
	}

	// 5. Valid PUT with lossless decimal string epoch + browser-spoofed identity/guard headers:
	// Manager MUST ignore spoofed browser headers and send verified X-CPA-SERVER-ID, X-CPA-Boot-ID, and X-CPA-Guard: 1.
	validBody := `{"etag":"\"etag-4\"","expected_applied_rev":"4","expected_server_id":"srv-http-s5","expected_boot_id":"boot-http-s5","expected_connection_epoch":"9007199254740992","provider-groups":[{"id":"primary","enabled":true,"strategy":"round-robin","members":[{"kind":"provider","id":"p1","weight":1}]}],"group-routing":{"enabled":true,"max-attempts":3,"default-group":"primary","unbound-policy":"default"},"provider_bindings":[{"kind":"provider","static_id":"p1","name":"P1","expected_binding_rev":"rev-p1"}]}`
	okReq := httptest.NewRequest(http.MethodPut, "/control/api/v2/extensions/routing/group-policy", strings.NewReader(validBody))
	okReq.Header.Set("If-Match", `"etag-4"`)
	okReq.Header.Set(cpaext.HeaderClientSession, "tab-s5")
	okReq.Header.Set("X-CPA-SERVER-ID", "spoofed-server-id")
	okReq.Header.Set("X-CPA-Boot-ID", "spoofed-boot-id")
	okReq.Header.Set("X-CPA-Guard", "0")
	okRec := httptest.NewRecorder()
	router.ServeSubpath(okRec, okReq, "routing/group-policy", true)
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid decimal-epoch PUT = %d %s, want 200", okRec.Code, okRec.Body.String())
	}

	mu.Lock()
	gotHdrs := lastPUTHdrs
	mu.Unlock()
	if gotHdrs.Get("X-CPA-SERVER-ID") != "srv-http-s5" ||
		gotHdrs.Get("X-CPA-Boot-ID") != "boot-http-s5" ||
		gotHdrs.Get(cpaext.HeaderGuard) != cpaext.HeaderGuardStrict {
		t.Fatalf("outbound CPA headers = srv=%q boot=%q guard=%q, want srv-http-s5/boot-http-s5/1",
			gotHdrs.Get("X-CPA-SERVER-ID"), gotHdrs.Get("X-CPA-Boot-ID"), gotHdrs.Get(cpaext.HeaderGuard))
	}
}
