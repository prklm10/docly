// Package config loads and validates the application's runtime configuration
// from environment variables. It intentionally does nothing beyond loading
// and presence-validation for values that later units will consume (OpenAI
// API key, CORS origin) — U1's scope is limited to standing up the config
// surface, not using those values yet.
package config

import (
	"fmt"
	"os"
)

// Config holds all environment-derived configuration for the API process.
type Config struct {
	// DatabaseURL is the Postgres connection string (e.g. a Supabase pooled
	// connection string). Required.
	DatabaseURL string

	// Port is the TCP port the HTTP server listens on. Defaults to "8080"
	// if PORT is not set.
	Port string

	// OpenAIAPIKey is the API key used for LLM structured extraction (U3,
	// wired into httpserver.NewRouter's extraction.OpenAIClient), and for
	// embeddings and Q&A synthesis in later units (U4/U6).
	OpenAIAPIKey string

	// CORSOrigin is the single allowed frontend origin for CORS in later
	// units (U9's deployed frontend). Loaded and validated for presence
	// here; not wired into any middleware until that origin exists.
	// TODO(U7/U9): wire this into CORS middleware in httpserver once the
	// frontend origin exists — see httpserver/router.go for the TODO there.
	CORSOrigin string
}

// Load reads configuration from environment variables and validates that
// required values are present. It returns a wrapped error naming the first
// missing/invalid variable it finds, rather than failing silently or
// defaulting required values.
func Load() (*Config, error) {
	cfg := &Config{
		DatabaseURL:  os.Getenv("DATABASE_URL"),
		Port:         os.Getenv("PORT"),
		OpenAIAPIKey: os.Getenv("OPENAI_API_KEY"),
		CORSOrigin:   os.Getenv("CORS_ORIGIN"),
	}

	if cfg.Port == "" {
		cfg.Port = "8080"
	}

	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("config: DATABASE_URL environment variable is required but not set")
	}

	if cfg.OpenAIAPIKey == "" {
		return nil, fmt.Errorf("config: OPENAI_API_KEY environment variable is required but not set")
	}

	if cfg.CORSOrigin == "" {
		return nil, fmt.Errorf("config: CORS_ORIGIN environment variable is required but not set")
	}

	return cfg, nil
}
