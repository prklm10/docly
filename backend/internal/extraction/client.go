// Package extraction implements LLM-based structured field extraction
// against an uploaded document's raw text, using Gemini's structured output
// (generationConfig.responseSchema) to constrain the model to a
// document-agnostic flat key/value schema — see schema.go.
package extraction

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"backend/internal/gemini"
)

// DefaultModel is the Gemini model used for field extraction. Was
// gemini-3.6-flash (confirmed working via a real API response's
// modelVersion), but switched to gemini-3.1-flash-lite after hitting free-tier
// rate limits in practice: 3.6-flash is the newer, heavier-weight Flash tier
// with the tightest free RPM ceiling of the current model lineup, while the
// "lite" tier exists specifically for higher-throughput/lower-cost use at
// similar RPD -- a better fit for this app's occasional-call volume. Still
// supports structured JSON output. Override via GEMINI_EXTRACTION_MODEL if
// this one also gets rate-limited or is retired.
const DefaultModel = "gemini-3.1-flash-lite"

const defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// Client is the LLM field-extraction dependency the documents pipeline
// needs. It is an interface — not just the concrete GeminiClient below — so
// the upload handler's pipeline and tests can substitute a fake
// implementation rather than making real network calls (no live Gemini API
// key is available in this sandbox; see client_test.go and
// documents/handler_test.go).
type Client interface {
	// ExtractFields sends the document's raw text to the LLM and returns
	// the proposed flat key/value fields. On a model decline, it returns a
	// *RefusalError; on any other API/transport/parse failure, a wrapped
	// error. Callers (the documents handler) treat both the same way: mark
	// the document status=failed with the error and stop the pipeline.
	ExtractFields(ctx context.Context, text string) (*Result, error)
}

// Result is the outcome of a successful field extraction.
type Result struct {
	// Fields is the flat, document-agnostic set of extracted key/value
	// pairs. Never nil — an extraction that found no fields returns a
	// non-nil empty map, which is a valid success, not an error (see
	// schema.go's extractionSystemPrompt and toFields).
	Fields map[string]string
}

// RefusalError is returned when the model declines to comply with the
// extraction request (inferred from Gemini's promptFeedback.blockReason or a
// non-STOP/MAX_TOKENS finishReason — see gemini.RefusalError) instead of
// returning structured output. Per the plan, a decline is handled
// identically to any other extraction error: the document is marked
// status=failed with the reason, and the pipeline stops.
//
// This is a type alias for gemini.RefusalError: the decline-detection logic
// itself lives in the shared backend/internal/gemini package (it's identical
// for every Gemini generateContent caller in this backend), but the alias
// keeps extraction.RefusalError a valid, stable name for existing callers
// (see documents/handler.go and documents/handler_test.go) — this is purely
// an internal implementation change, not a contract change.
type RefusalError = gemini.RefusalError

// GeminiClient calls Gemini's generateContent API with a responseSchema to
// perform field extraction. It implements Client.
type GeminiClient struct {
	llm *gemini.Client
}

var _ Client = (*GeminiClient)(nil)

// NewGeminiClient builds a GeminiClient targeting model against the real
// Gemini API base URL. If httpClient is nil, a client with a timeout
// generous enough for a synchronous pipeline stage that may be extracting
// fields from a large document is used — Gemini's generation latency is
// genuinely variable in practice (documented intermittent 20-30s+
// time-to-first-token, occasionally longer), so this leaves headroom rather
// than treating a slow-but-real response as a hard failure.
func NewGeminiClient(apiKey, model string, httpClient *http.Client) *GeminiClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 150 * time.Second}
	}
	return &GeminiClient{
		llm: gemini.NewClient(apiKey, model, defaultBaseURL, httpClient),
	}
}

// ExtractFields implements Client.
func (c *GeminiClient) ExtractFields(ctx context.Context, text string) (*Result, error) {
	content, err := c.llm.GenerateContent(ctx, extractionSystemPrompt, text, fieldExtractionJSONSchema)
	if err != nil {
		return nil, fmt.Errorf("extraction: %w", err)
	}

	var payload extractionPayload
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		return nil, fmt.Errorf("extraction: parsing structured output content: %w", err)
	}

	return &Result{Fields: payload.toFields()}, nil
}
