// Package httpserver builds the chi router and standard middleware chain
// for the API.
package httpserver

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// NewRouter builds the chi router with standard middleware and the
// health-check route. Route registration for documents/extraction/qa
// endpoints happens in later units; this is intentionally just the
// skeleton plus /healthz.
func NewRouter() *chi.Mux {
	r := chi.NewRouter()

	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	// TODO(U7/U9): add CORS middleware here once the deployed frontend
	// origin exists (config.CORSOrigin). Do not default to a wildcard
	// origin — the plan requires an explicit allowed origin, never "*".

	r.Get("/healthz", healthCheckHandler)

	return r
}

func healthCheckHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
