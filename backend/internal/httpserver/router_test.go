package httpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/config"
)

// newTestRouter builds a router against a nil pool, exercised only against
// /healthz (which never touches the pool) so these tests can verify the
// CORS middleware without a live Postgres instance.
func newTestRouter(t *testing.T) http.Handler {
	t.Helper()
	cfg := &config.Config{
		DatabaseURL:  "unused",
		Port:         "8080",
		GeminiAPIKey: "unused",
		CORSOrigin:   "https://app.example.com",
	}
	return NewRouter(nil, cfg)
}

// TestCORS_AllowsConfiguredOrigin verifies that a request from the exact
// configured CORSOrigin gets Access-Control-Allow-Origin set to that origin
// -- and only that origin, never a wildcard.
func TestCORS_AllowsConfiguredOrigin(t *testing.T) {
	r := newTestRouter(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("Origin", "https://app.example.com")
	rec := httptest.NewRecorder()

	r.ServeHTTP(rec, req)

	got := rec.Header().Get("Access-Control-Allow-Origin")
	if got != "https://app.example.com" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want exactly the configured origin", got)
	}
	if got == "*" {
		t.Fatalf("Access-Control-Allow-Origin must never be a wildcard")
	}
}

// TestCORS_RejectsArbitraryOrigin verifies that a request from an origin
// other than the configured one does NOT get Access-Control-Allow-Origin
// echoed back for that arbitrary origin. This is the regression test for
// the "never wildcard, never reflect arbitrary origins" requirement.
func TestCORS_RejectsArbitraryOrigin(t *testing.T) {
	r := newTestRouter(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	rec := httptest.NewRecorder()

	r.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want empty for a disallowed origin", got)
	}
}

// TestCORS_PreflightOPTIONS verifies that a CORS preflight request for the
// configured origin is handled correctly: it succeeds and advertises the
// allowed methods/headers this API actually uses.
func TestCORS_PreflightOPTIONS(t *testing.T) {
	r := newTestRouter(t)

	req := httptest.NewRequest(http.MethodOptions, "/documents", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "Content-Type")
	rec := httptest.NewRecorder()

	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 200 or 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("preflight Access-Control-Allow-Origin = %q, want the configured origin", got)
	}
	allowMethods := rec.Header().Get("Access-Control-Allow-Methods")
	if allowMethods == "" {
		t.Fatal("preflight response missing Access-Control-Allow-Methods")
	}
}

// TestHealthCheck_StillWorks is a smoke test that the CORS middleware
// doesn't break normal (non-CORS) requests to existing routes.
func TestHealthCheck_StillWorks(t *testing.T) {
	r := newTestRouter(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()

	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}
