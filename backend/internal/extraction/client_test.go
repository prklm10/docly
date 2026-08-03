package extraction

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"backend/internal/openai"
)

// newTestClient builds an OpenAIClient pointed at a local httptest.Server
// standing in for the real OpenAI API, so these tests exercise the actual
// request-construction and response-parsing logic in client.go without any
// real network calls (no live OpenAI API key is available in this sandbox).
func newTestClient(baseURL string) *OpenAIClient {
	return &OpenAIClient{
		model: DefaultModel,
		llm:   openai.NewClient("test-api-key", baseURL, http.DefaultClient),
	}
}

// chatResponseWithContent builds a minimal, valid OpenAI chat completions
// response body whose message content is the given structured-output JSON
// string.
func chatResponseWithContent(t *testing.T, content string) string {
	t.Helper()
	resp := map[string]any{
		"choices": []map[string]any{
			{
				"message": map[string]any{
					"content": content,
					"refusal": "",
				},
			},
		},
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshaling fake response: %v", err)
	}
	return string(b)
}

// TestExtractFields_HappyPath covers: extraction call returns valid JSON
// matching the schema -> fields are parsed and returned as a flat map.
func TestExtractFields_HappyPath(t *testing.T) {
	content := `{"fields":[{"key":"invoice_number","value":"INV-1001"},{"key":"total_amount","value":"42.00"}]}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(chatResponseWithContent(t, content)))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	result, err := client.ExtractFields(context.Background(), "Invoice #INV-1001, total due $42.00")
	if err != nil {
		t.Fatalf("ExtractFields unexpected error: %v", err)
	}

	want := map[string]string{"invoice_number": "INV-1001", "total_amount": "42.00"}
	if len(result.Fields) != len(want) {
		t.Fatalf("Fields = %v, want %v", result.Fields, want)
	}
	for k, v := range want {
		if result.Fields[k] != v {
			t.Errorf("Fields[%q] = %q, want %q", k, result.Fields[k], v)
		}
	}
}

// TestExtractFields_RequestConstruction verifies the request sent to OpenAI
// carries strict Structured Outputs, the configured model, the API key as a
// bearer token, and the input text in the user message — proving the client
// builds the request the plan's Key Technical Decisions call for, without
// relying on a real network call.
func TestExtractFields_RequestConstruction(t *testing.T) {
	var captured openai.ChatCompletionsRequest
	var authHeader string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decoding captured request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(chatResponseWithContent(t, `{"fields":[]}`)))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	client.llm = openai.NewClient("sk-test-123", server.URL, http.DefaultClient)

	if _, err := client.ExtractFields(context.Background(), "some document text"); err != nil {
		t.Fatalf("ExtractFields unexpected error: %v", err)
	}

	if authHeader != "Bearer sk-test-123" {
		t.Errorf("Authorization header = %q, want %q", authHeader, "Bearer sk-test-123")
	}
	if captured.Model != DefaultModel {
		t.Errorf("Model = %q, want %q", captured.Model, DefaultModel)
	}
	if captured.ResponseFormat == nil || captured.ResponseFormat.Type != "json_schema" {
		t.Errorf("ResponseFormat.Type = %+v, want %q", captured.ResponseFormat, "json_schema")
	}
	if captured.ResponseFormat != nil && !captured.ResponseFormat.JSONSchema.Strict {
		t.Error("ResponseFormat.JSONSchema.Strict = false, want true (Structured Outputs strict mode)")
	}
	if captured.ResponseFormat != nil && captured.ResponseFormat.JSONSchema.Name != FieldExtractionSchemaName {
		t.Errorf("JSONSchema.Name = %q, want %q", captured.ResponseFormat.JSONSchema.Name, FieldExtractionSchemaName)
	}

	foundUserMessage := false
	for _, m := range captured.Messages {
		if m.Role == "user" && m.Content == "some document text" {
			foundUserMessage = true
		}
	}
	if !foundUserMessage {
		t.Errorf("Messages = %+v, want a user message containing the input text", captured.Messages)
	}
}

// TestExtractFields_EmptyFieldSet covers the edge case: an extraction that
// returns an empty fields array must succeed with a non-nil empty map, not
// be treated as a failure.
func TestExtractFields_EmptyFieldSet(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(chatResponseWithContent(t, `{"fields":[]}`)))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	result, err := client.ExtractFields(context.Background(), "")
	if err != nil {
		t.Fatalf("ExtractFields unexpected error: %v", err)
	}
	if result.Fields == nil {
		t.Fatal("Fields is nil, want a non-nil empty map")
	}
	if len(result.Fields) != 0 {
		t.Errorf("Fields = %v, want empty", result.Fields)
	}
}

// TestExtractFields_Refusal covers the error path: a model refusal must
// surface as a *RefusalError carrying the refusal reason, not be parsed as
// structured content.
func TestExtractFields_Refusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"content": "",
						"refusal": "I cannot process this content",
					},
				},
			},
		}
		b, _ := json.Marshal(resp)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.ExtractFields(context.Background(), "some text")
	if err == nil {
		t.Fatal("ExtractFields expected an error on refusal, got nil")
	}

	var refusalErr *RefusalError
	if !errors.As(err, &refusalErr) {
		t.Fatalf("error = %v (%T), want a *RefusalError", err, err)
	}
	if refusalErr.Reason != "I cannot process this content" {
		t.Errorf("RefusalError.Reason = %q, want %q", refusalErr.Reason, "I cannot process this content")
	}
	if !strings.Contains(err.Error(), "refused") {
		t.Errorf("error message = %q, want it to mention the refusal", err.Error())
	}
}

// TestExtractFields_APIError covers the error path: a non-2xx response from
// OpenAI must surface as a clear wrapped error including the API's error
// message, not a panic or a silently empty result.
func TestExtractFields_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}`))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.ExtractFields(context.Background(), "some text")
	if err == nil {
		t.Fatal("ExtractFields expected an error for a non-2xx response, got nil")
	}
	if !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Errorf("error message = %q, want it to contain the API error message", err.Error())
	}
}

// TestExtractFields_MalformedStructuredContent covers a defensive error
// path: if the model's message content is not valid JSON (should not happen
// under strict:true, but the client must not panic if it does), ExtractFields
// returns a clear error.
func TestExtractFields_MalformedStructuredContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(chatResponseWithContent(t, `not valid json`)))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.ExtractFields(context.Background(), "some text")
	if err == nil {
		t.Fatal("ExtractFields expected an error for malformed structured content, got nil")
	}
}

// TestExtractFields_NoChoices covers a defensive error path: an OpenAI
// response with an empty choices array must not panic on index access.
func TestExtractFields_NoChoices(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.ExtractFields(context.Background(), "some text")
	if err == nil {
		t.Fatal("ExtractFields expected an error for a response with no choices, got nil")
	}
}

// TestExtractFields_LiveAPI is an optional, opt-in live-network test against
// the real OpenAI API. It is skipped unless both OPENAI_API_KEY and
// EXTRACTION_LIVE_TEST are set, since no live API key is available in this
// sandbox and the rest of this file's fake-server tests are what must run
// unconditionally.
func TestExtractFields_LiveAPI(t *testing.T) {
	apiKey := os.Getenv("OPENAI_API_KEY")
	if apiKey == "" || os.Getenv("EXTRACTION_LIVE_TEST") == "" {
		t.Skip("set OPENAI_API_KEY and EXTRACTION_LIVE_TEST=1 to run this test against the real OpenAI API")
	}

	client := NewOpenAIClient(apiKey)
	result, err := client.ExtractFields(context.Background(), "Invoice #A-42\nTotal due: $99.50\nDue date: 2026-09-01")
	if err != nil {
		t.Fatalf("ExtractFields against live API unexpected error: %v", err)
	}
	if len(result.Fields) == 0 {
		t.Fatal("ExtractFields against live API returned zero fields, want at least one")
	}
}
