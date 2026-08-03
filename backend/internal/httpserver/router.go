// Package httpserver builds the chi router and standard middleware chain
// for the API.
package httpserver

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"

	"backend/internal/documents"
)

// NewRouter builds the chi router with standard middleware, the
// health-check route, and the document upload endpoint. Route registration
// for extraction/qa endpoints happens in later units.
func NewRouter(pool *pgxpool.Pool) *chi.Mux {
	r := chi.NewRouter()

	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	// TODO(U7/U9): add CORS middleware here once the deployed frontend
	// origin exists (config.CORSOrigin). Do not default to a wildcard
	// origin — the plan requires an explicit allowed origin, never "*".

	r.Get("/healthz", healthCheckHandler)

	documentsHandler := documents.NewHandler(pool)
	r.Post("/documents", documentsHandler.Upload)

	return r
}

func healthCheckHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
