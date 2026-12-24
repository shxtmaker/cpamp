package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTrialHoldAllowsReadOnlyExtensionPostsAndBlocksMutations(t *testing.T) {
	gate := NewTrialHoldGate(true, "")

	called := 0
	handler := gate.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	}))

	// Read-only POST query/preview endpoints must pass through so ext repositories
	// can return HTTP 200 status="trial_hold_uninitialized".
	for _, path := range []string{
		"/cpamp/api/v2/extensions/quotas/query",
		"/cpamp/api/v2/extensions/routing/preview",
	} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s during trial hold = %d, want 200", path, rec.Code)
		}
	}
	if called != 2 {
		t.Fatalf("expected 2 passthrough calls, got %d", called)
	}

	// Mutating POSTs must still be blocked with 503 during Trial Hold.
	for _, path := range []string{
		"/cpamp/api/v2/extensions/quotas/refresh",
		"/cpamp/api/v2/extensions/quotas/config",
		"/cpamp/api/v2/extensions/leases/fence",
	} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("mutating POST %s during trial hold = %d, want 503", path, rec.Code)
		}
	}
}
