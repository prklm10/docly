// Package config loads and validates the application's runtime configuration
// from environment variables. It intentionally does nothing beyond loading
// and presence-validation for values that later units will consume (Gemini
// API key, CORS origin) — U1's scope is limited to standing up the config
// surface, not using those values yet.
package config

import (
	"fmt"
	"os"
	"strings"

	"backend/internal/embeddings"
	"backend/internal/extraction"
	"backend/internal/qa"
)

// Config holds all environment-derived configuration for the API process.
type Config struct {
	// DatabaseURL is the Postgres connection string (e.g. a Supabase pooled
	// connection string). Required.
	DatabaseURL string

	// Port is the TCP port the HTTP server listens on. Defaults to "8080"
	// if PORT is not set.
	Port string

	// GeminiAPIKey is the API key used for LLM structured extraction (U3,
	// wired into httpserver.NewRouter's extraction.GeminiClient), and for
	// embeddings and Q&A synthesis in later units (U4/U6).
	GeminiAPIKey string

	// GeminiExtractionModels is the priority-ordered list of Gemini models
	// used for LLM structured field extraction (wired into
	// extraction.NewGeminiClient as a fallback chain — see
	// gemini.FallbackClient). A rate limit on one model falls back to the
	// next, since each model name is a separate quota bucket. Optional:
	// defaults to extraction.DefaultModels if GEMINI_EXTRACTION_MODEL is
	// unset. Populated by parsing GEMINI_EXTRACTION_MODEL as a
	// comma-separated list (see Load), so an operator can swap the entire
	// fallback chain via one env var without a code change or
	// redeploy-from-source — Gemini model names churn frequently (preview
	// models get retired).
	GeminiExtractionModels []string

	// GeminiEmbeddingModel is the Gemini model used for chunk/query
	// embeddings (wired into embeddings.NewGeminiClient). Optional:
	// defaults to embeddings.DefaultModel if GEMINI_EMBEDDING_MODEL is
	// unset. See GeminiExtractionModels's doc comment for why this is a
	// separate, independently-overridable env var.
	GeminiEmbeddingModel string

	// GeminiSynthesisModels is the priority-ordered list of Gemini models
	// used for Q&A grounding checks and answer synthesis (wired into
	// qa.NewGeminiClient as a fallback chain — see gemini.FallbackClient).
	// Optional: defaults to qa.DefaultSynthesisModels if
	// GEMINI_SYNTHESIS_MODEL is unset. Populated the same way as
	// GeminiExtractionModels — see its doc comment.
	GeminiSynthesisModels []string

	// CORSOrigin is the single allowed frontend origin for CORS, wired into
	// the CORS middleware in httpserver.NewRouter (U8). Must be an explicit
	// origin (e.g. the deployed frontend's URL) — never a wildcard.
	CORSOrigin string
}

// Load reads configuration from environment variables and validates that
// required values are present. It returns a wrapped error naming the first
// missing/invalid variable it finds, rather than failing silently or
// defaulting required values.
func Load() (*Config, error) {
	cfg := &Config{
		DatabaseURL:            os.Getenv("DATABASE_URL"),
		Port:                   os.Getenv("PORT"),
		GeminiAPIKey:           os.Getenv("GEMINI_API_KEY"),
		GeminiExtractionModels: parseModelList(os.Getenv("GEMINI_EXTRACTION_MODEL")),
		GeminiEmbeddingModel:   os.Getenv("GEMINI_EMBEDDING_MODEL"),
		GeminiSynthesisModels:  parseModelList(os.Getenv("GEMINI_SYNTHESIS_MODEL")),
		CORSOrigin:             os.Getenv("CORS_ORIGIN"),
	}

	if cfg.Port == "" {
		cfg.Port = "8080"
	}

	if len(cfg.GeminiExtractionModels) == 0 {
		cfg.GeminiExtractionModels = extraction.DefaultModels
	}

	if cfg.GeminiEmbeddingModel == "" {
		cfg.GeminiEmbeddingModel = embeddings.DefaultModel
	}

	if len(cfg.GeminiSynthesisModels) == 0 {
		cfg.GeminiSynthesisModels = qa.DefaultSynthesisModels
	}

	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("config: DATABASE_URL environment variable is required but not set")
	}

	if cfg.GeminiAPIKey == "" {
		return nil, fmt.Errorf("config: GEMINI_API_KEY environment variable is required but not set")
	}

	if cfg.CORSOrigin == "" {
		return nil, fmt.Errorf("config: CORS_ORIGIN environment variable is required but not set")
	}

	return cfg, nil
}

// parseModelList splits a comma-separated GEMINI_EXTRACTION_MODEL /
// GEMINI_SYNTHESIS_MODEL env var value into a priority-ordered model list,
// trimming whitespace from each entry and dropping empty entries (so
// stray/trailing commas or surrounding spaces don't produce a blank model
// name in the fallback chain). This lets an operator override the whole
// fallback chain via a single env var, e.g.
// "gemini-3.5-flash-lite, gemini-2.5-flash-lite", without a rebuild. An
// empty/unset input returns nil, which Load's callers then replace with the
// package default (extraction.DefaultModels / qa.DefaultSynthesisModels).
func parseModelList(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	models := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		models = append(models, p)
	}
	return models
}
