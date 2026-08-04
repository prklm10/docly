// Package httpserver builds the chi router and standard middleware chain
// for the API.
package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/jackc/pgx/v5/pgxpool"

	"backend/internal/config"
	"backend/internal/documents"
	"backend/internal/embeddings"
	"backend/internal/extraction"
	"backend/internal/httpserver/respond"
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

	// CORS: allow exactly the configured frontend origin (config.CORSOrigin)
	// — never a wildcard, per the plan's requirement that the API only
	// serve the one deployed frontend origin. Only the methods/headers this
	// API actually uses are allowed.
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   []string{cfg.CORSOrigin},
		AllowedMethods:   []string{http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodOptions},
		AllowedHeaders:   []string{"Content-Type"},
		AllowCredentials: false,
		MaxAge:           300,
	}))

	r.Get("/healthz", healthCheckHandler)

	extractionClient := extraction.NewGeminiClient(cfg.GeminiAPIKey, cfg.GeminiExtractionModels, nil)
	embeddingsClient := embeddings.NewGeminiClient(cfg.GeminiAPIKey, cfg.GeminiEmbeddingModel, nil)
	chunkStore := embeddings.NewStore(pool)
	documentsHandler := documents.NewHandler(pool, extractionClient, embeddingsClient)

	r.Post("/documents", documentsHandler.Upload)
	r.Get("/documents", documentsHandler.List)
	r.Route("/documents/{id}", func(r chi.Router) {
		r.Get("/fields", documentsHandler.GetFields)
		r.Patch("/fields", documentsHandler.PatchFields)
		r.Post("/retry", documentsHandler.Retry)
	})

	qaLLMClient := qa.NewGeminiClient(cfg.GeminiAPIKey, cfg.GeminiSynthesisModels, nil)
	qaHandler := qa.NewHandler(embeddingsClient, chunkStore, qaLLMClient)

	r.Post("/query", qaHandler.Query)

	// Unmatched routes and disallowed methods should get the same
	// {"error": "..."} JSON shape as every other API response, not chi's
	// default plain-text/empty body.
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		respond.WriteJSONError(w, http.StatusNotFound, fmt.Errorf("not found"))
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		respond.WriteJSONError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
	})

	return r
}

func healthCheckHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
