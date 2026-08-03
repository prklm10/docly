// Package httpserver builds the chi router and standard middleware chain
// for the API.
package httpserver

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"

	"backend/internal/config"
	"backend/internal/documents"
	"backend/internal/embeddings"
	"backend/internal/extraction"
	"backend/internal/qa"
)

// NewRouter builds the chi router with standard middleware, the
// health-check route, the document endpoints (upload; the review/correct
// fields + retry endpoints added in U3; and the list/filter endpoint added
// in U5), and the Q&A endpoint (U6).
func NewRouter(pool *pgxpool.Pool, cfg *config.Config) *chi.Mux {
	r := chi.NewRouter()

	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	// TODO(U7/U9): add CORS middleware here once the deployed frontend
	// origin exists (config.CORSOrigin). Do not default to a wildcard
	// origin — the plan requires an explicit allowed origin, never "*".

	r.Get("/healthz", healthCheckHandler)

	extractionClient := extraction.NewOpenAIClient(cfg.OpenAIAPIKey)
	embeddingsClient := embeddings.NewOpenAIClient(cfg.OpenAIAPIKey)
	chunkStore := embeddings.NewStore(pool)
	documentsHandler := documents.NewHandler(pool, extractionClient, embeddingsClient)

	r.Post("/documents", documentsHandler.Upload)
	r.Get("/documents", documentsHandler.List)
	r.Route("/documents/{id}", func(r chi.Router) {
		r.Get("/fields", documentsHandler.GetFields)
		r.Patch("/fields", documentsHandler.PatchFields)
		r.Post("/retry", documentsHandler.Retry)
	})

	qaLLMClient := qa.NewOpenAIClient(cfg.OpenAIAPIKey)
	qaHandler := qa.NewHandler(embeddingsClient, chunkStore, qaLLMClient)

	r.Post("/query", qaHandler.Query)

	return r
}

func healthCheckHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
