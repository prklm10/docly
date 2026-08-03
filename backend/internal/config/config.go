// Package config loads and validates the application's runtime configuration
// from environment variables. It intentionally does nothing beyond loading
// and presence-validation for values that later units will consume (Gemini
// API key, CORS origin) — U1's scope is limited to standing up the config
// surface, not using those values yet.
package config

import (
	"fmt"
	"os"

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

	// GeminiExtractionModel is the Gemini model used for LLM structured
	// field extraction (wired into extraction.NewGeminiClient). Optional:
	// defaults to extraction.DefaultModel if GEMINI_EXTRACTION_MODEL is
	// unset. Kept as an independently-overridable env var (rather than
	// baked into the binary) because Gemini model names churn frequently —
	// preview models get retired — and an operator should be able to swap
	// the model via env var without a code change or redeploy-from-source.
	GeminiExtractionModel string

	// GeminiEmbeddingModel is the Gemini model used for chunk/query
	// embeddings (wired into embeddings.NewGeminiClient). Optional:
	// defaults to embeddings.DefaultModel if GEMINI_EMBEDDING_MODEL is
	// unset. See GeminiExtractionModel's doc comment for why this is a
	// separate, independently-overridable env var.
	GeminiEmbeddingModel string

	// GeminiSynthesisModel is the Gemini model used for Q&A grounding
	// checks and answer synthesis (wired into qa.NewGeminiClient).
	// Optional: defaults to qa.DefaultSynthesisModel if
	// GEMINI_SYNTHESIS_MODEL is unset. See GeminiExtractionModel's doc
	// comment for why this is a separate, independently-overridable env
	// var.
	GeminiSynthesisModel string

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
		DatabaseURL:           os.Getenv("DATABASE_URL"),
		Port:                  os.Getenv("PORT"),
		GeminiAPIKey:          os.Getenv("GEMINI_API_KEY"),
		GeminiExtractionModel: os.Getenv("GEMINI_EXTRACTION_MODEL"),
		GeminiEmbeddingModel:  os.Getenv("GEMINI_EMBEDDING_MODEL"),
		GeminiSynthesisModel:  os.Getenv("GEMINI_SYNTHESIS_MODEL"),
		CORSOrigin:            os.Getenv("CORS_ORIGIN"),
	}

	if cfg.Port == "" {
		cfg.Port = "8080"
	}

	if cfg.GeminiExtractionModel == "" {
		cfg.GeminiExtractionModel = extraction.DefaultModel
	}

	if cfg.GeminiEmbeddingModel == "" {
		cfg.GeminiEmbeddingModel = embeddings.DefaultModel
	}

	if cfg.GeminiSynthesisModel == "" {
		cfg.GeminiSynthesisModel = qa.DefaultSynthesisModel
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
