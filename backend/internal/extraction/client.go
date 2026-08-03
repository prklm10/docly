// Package extraction implements LLM-based structured field extraction
// against an uploaded document's raw text, using OpenAI's Structured
// Outputs (response_format: json_schema, strict: true) to constrain the
// model to a document-agnostic flat key/value schema — see schema.go.
package extraction

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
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
type RefusalError struct {
	Reason string
}

func (e *RefusalError) Error() string {
	return fmt.Sprintf("extraction: model refused to extract fields: %s", e.Reason)
}

// OpenAIClient calls OpenAI's Chat Completions API with a Structured
// Outputs response_format to perform field extraction. It implements
// Client.
type OpenAIClient struct {
	apiKey     string
	model      string
	baseURL    string
	httpClient *http.Client
}

var _ Client = (*OpenAIClient)(nil)

// NewOpenAIClient builds an OpenAIClient using DefaultModel and the real
// OpenAI API base URL, with a timeout generous enough for a synchronous
// pipeline stage that may be extracting fields from a large document.
func NewOpenAIClient(apiKey string) *OpenAIClient {
	return &OpenAIClient{
		apiKey:  apiKey,
		model:   DefaultModel,
		baseURL: defaultBaseURL,
		httpClient: &http.Client{
			Timeout: 90 * time.Second,
		},
	}
}

// --- OpenAI Chat Completions wire types (request/response subset used) ---

type chatCompletionsRequest struct {
	Model          string         `json:"model"`
	Messages       []chatMessage  `json:"messages"`
	ResponseFormat responseFormat `json:"response_format"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responseFormat struct {
	Type       string         `json:"type"`
	JSONSchema jsonSchemaSpec `json:"json_schema"`
}

type jsonSchemaSpec struct {
	Name   string `json:"name"`
	Strict bool   `json:"strict"`
	Schema any    `json:"schema"`
}

type chatCompletionsResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
			Refusal string `json:"refusal"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// ExtractFields implements Client.
func (c *OpenAIClient) ExtractFields(ctx context.Context, text string) (*Result, error) {
	reqBody := chatCompletionsRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: extractionSystemPrompt},
			{Role: "user", Content: text},
		},
		ResponseFormat: responseFormat{
			Type: "json_schema",
			JSONSchema: jsonSchemaSpec{
				Name:   FieldExtractionSchemaName,
				Strict: true,
				Schema: fieldExtractionJSONSchema,
			},
		},
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("extraction: encoding request body: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("extraction: building request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("extraction: calling openai chat completions: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("extraction: reading openai response body: %w", err)
	}

	var parsed chatCompletionsResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("extraction: decoding openai response (status %d): %w", resp.StatusCode, err)
	}

	if resp.StatusCode != http.StatusOK {
		msg := "unknown error"
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return nil, fmt.Errorf("extraction: openai api error (status %d): %s", resp.StatusCode, msg)
	}

	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("extraction: openai response contained no choices")
	}

	message := parsed.Choices[0].Message
	if message.Refusal != "" {
		return nil, &RefusalError{Reason: message.Refusal}
	}

	if message.Content == "" {
		return nil, fmt.Errorf("extraction: openai response contained neither structured content nor a refusal")
	}

	var payload extractionPayload
	if err := json.Unmarshal([]byte(message.Content), &payload); err != nil {
		return nil, fmt.Errorf("extraction: parsing structured output content: %w", err)
	}

	return &Result{Fields: payload.toFields()}, nil
}
