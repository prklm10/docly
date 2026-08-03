// Package extraction implements LLM-based structured field extraction
// against an uploaded document's raw text, using OpenAI's Structured
// Outputs (response_format: json_schema, strict: true) to constrain the
// model to a document-agnostic flat key/value schema — see schema.go.
package extraction

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"backend/internal/openai"
)

// DefaultModel is the OpenAI chat model used for field extraction. Chosen
// for Structured Outputs (json_schema, strict) support at low per-call cost,
// appropriate for a synchronous per-upload pipeline stage.
const DefaultModel = "gpt-4o-mini"

const defaultBaseURL = "https://api.openai.com/v1"

// Client is the LLM field-extraction dependency the documents pipeline
// needs. It is an interface — not just the concrete OpenAIClient below — so
// the upload handler's pipeline and tests can substitute a fake
// implementation rather than making real network calls (no live OpenAI API
// key is available in this sandbox; see client_test.go and
// documents/handler_test.go).
type Client interface {
	// ExtractFields sends the document's raw text to the LLM and returns
	// the proposed flat key/value fields. On a model refusal, it returns a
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
// extraction request (OpenAI's `refusal` field on the response message —
// e.g. for policy reasons) instead of returning structured output. Per the
// plan, a refusal is handled identically to any other extraction error: the
// document is marked status=failed with the refusal reason, and the
// pipeline stops.
//
// This is a type alias for openai.RefusalError: the refusal-detection logic
// itself lives in the shared backend/internal/openai package (it's identical
// for every OpenAI chat-completions caller in this backend), but the alias
// keeps extraction.RefusalError a valid, stable name for existing callers
// (see documents/handler.go and documents/handler_test.go) — this is purely
// an internal implementation change, not a contract change.
type RefusalError = openai.RefusalError

// OpenAIClient calls OpenAI's Chat Completions API with a Structured
// Outputs response_format to perform field extraction. It implements
// Client.
type OpenAIClient struct {
	model string
	llm   *openai.Client
}

var _ Client = (*OpenAIClient)(nil)

// NewOpenAIClient builds an OpenAIClient using DefaultModel and the real
// OpenAI API base URL, with a timeout generous enough for a synchronous
// pipeline stage that may be extracting fields from a large document.
func NewOpenAIClient(apiKey string) *OpenAIClient {
	return &OpenAIClient{
		model: DefaultModel,
		llm: openai.NewClient(apiKey, defaultBaseURL, &http.Client{
			Timeout: 90 * time.Second,
		}),
	}
}

// ExtractFields implements Client.
func (c *OpenAIClient) ExtractFields(ctx context.Context, text string) (*Result, error) {
	req := openai.ChatCompletionsRequest{
		Model: c.model,
		Messages: []openai.ChatMessage{
			{Role: "system", Content: extractionSystemPrompt},
			{Role: "user", Content: text},
		},
		ResponseFormat: &openai.ResponseFormat{
			Type: "json_schema",
			JSONSchema: openai.JSONSchemaSpec{
				Name:   FieldExtractionSchemaName,
				Strict: true,
				Schema: fieldExtractionJSONSchema,
			},
		},
	}

	content, err := c.llm.CreateChatCompletion(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("extraction: %w", err)
	}

	var payload extractionPayload
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		return nil, fmt.Errorf("extraction: parsing structured output content: %w", err)
	}

	return &Result{Fields: payload.toFields()}, nil
}
