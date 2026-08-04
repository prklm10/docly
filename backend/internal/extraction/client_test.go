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

	"backend/internal/gemini"
)

// newTestClient builds a GeminiClient pointed at a local httptest.Server
// standing in for the real Gemini API, so these tests exercise the actual
// request-construction and response-parsing logic in client.go without any
// real network calls (no live Gemini API key is available in this sandbox).
func newTestClient(baseURL string) *GeminiClient {
	return &GeminiClient{
		llm: geminiTestClient("test-api-key", baseURL),
	}
}

// geminiTestClient constructs a gemini.Client via the package's exported
// NewClient, pointed at baseURL with the first model in DefaultModels, for
// use in tests that need to swap the API key.
func geminiTestClient(apiKey, baseURL string) *gemini.Client {
	return gemini.NewClient(apiKey, DefaultModels[0], baseURL, http.DefaultClient)
}

// generateContentResponseWithText builds a minimal, valid generateContent
// response body whose first candidate's text is the given structured-output
// JSON string, with a STOP finishReason.
func generateContentResponseWithText(t *testing.T, text string) string {
	t.Helper()
	resp := map[string]any{
		"candidates": []map[string]any{
			{
				"content": map[string]any{
					"parts": []map[string]any{
						{"text": text},
					},
				},
				"finishReason": "STOP",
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
		_, _ = w.Write([]byte(generateContentResponseWithText(t, content)))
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

// TestExtractFields_RequestConstruction verifies the request sent to Gemini
// carries a responseSchema, the configured model in the URL path, the API
// key as the x-goog-api-key header, and the input text in the user content —
// proving the client builds the request the plan's Key Technical Decisions
// call for, without relying on a real network call.
func TestExtractFields_RequestConstruction(t *testing.T) {
	var captured struct {
		Contents []struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"contents"`
		SystemInstruction *struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"systemInstruction"`
		GenerationConfig *struct {
			ResponseMIMEType string         `json:"responseMimeType"`
			ResponseSchema   map[string]any `json:"responseSchema"`
		} `json:"generationConfig"`
	}
	var apiKeyHeader string
	var requestPath string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiKeyHeader = r.Header.Get("x-goog-api-key")
		requestPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decoding captured request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, `{"fields":[]}`)))
	}))
	defer server.Close()

	client := &GeminiClient{llm: geminiTestClient("sk-test-123", server.URL)}

	if _, err := client.ExtractFields(context.Background(), "some document text"); err != nil {
		t.Fatalf("ExtractFields unexpected error: %v", err)
	}

	if apiKeyHeader != "sk-test-123" {
		t.Errorf("x-goog-api-key header = %q, want %q", apiKeyHeader, "sk-test-123")
	}
	if !strings.Contains(requestPath, DefaultModels[0]+":generateContent") {
		t.Errorf("request path = %q, want it to contain %q", requestPath, DefaultModels[0]+":generateContent")
	}
	if captured.GenerationConfig == nil || captured.GenerationConfig.ResponseMIMEType != "application/json" {
		t.Errorf("GenerationConfig = %+v, want responseMimeType application/json", captured.GenerationConfig)
	}
	if captured.GenerationConfig != nil && captured.GenerationConfig.ResponseSchema == nil {
		t.Error("GenerationConfig.ResponseSchema = nil, want the field-extraction schema")
	}
	if captured.SystemInstruction == nil || len(captured.SystemInstruction.Parts) == 0 || !strings.Contains(captured.SystemInstruction.Parts[0].Text, "document field extraction") {
		t.Errorf("SystemInstruction = %+v, want the extraction system prompt", captured.SystemInstruction)
	}

	foundUserContent := false
	for _, c := range captured.Contents {
		for _, p := range c.Parts {
			if p.Text == "some document text" {
				foundUserContent = true
			}
		}
	}
	if !foundUserContent {
		t.Errorf("Contents = %+v, want a part containing the input text", captured.Contents)
	}
}

// TestExtractFields_EmptyFieldSet covers the edge case: an extraction that
// returns an empty fields array must succeed with a non-nil empty map, not
// be treated as a failure.
func TestExtractFields_EmptyFieldSet(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, `{"fields":[]}`)))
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

// TestExtractFields_Refusal covers the error path: a model decline (surfaced
// via a non-STOP finishReason) must produce a *RefusalError carrying the
// reason, not be parsed as structured content.
func TestExtractFields_Refusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"candidates": []map[string]any{
				{
					"content":      map[string]any{"parts": []map[string]any{{"text": ""}}},
					"finishReason": "SAFETY",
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
	if refusalErr.Reason != "SAFETY" {
		t.Errorf("RefusalError.Reason = %q, want %q", refusalErr.Reason, "SAFETY")
	}
	if !strings.Contains(err.Error(), "declined") {
		t.Errorf("error message = %q, want it to mention the decline", err.Error())
	}
}

// TestExtractFields_APIError covers the error path: a non-2xx response from
// Gemini must surface as a clear wrapped error including the API's error
// message, not a panic or a silently empty result.
func TestExtractFields_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","status":"RESOURCE_EXHAUSTED"}}`))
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
// path: if the model's returned text is not valid JSON (should not happen
// with a responseSchema, but the client must not panic if it does),
// ExtractFields returns a clear error.
func TestExtractFields_MalformedStructuredContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, `not valid json`)))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.ExtractFields(context.Background(), "some text")
	if err == nil {
		t.Fatal("ExtractFields expected an error for malformed structured content, got nil")
	}
}

// TestExtractFields_NoCandidates covers a defensive error path: a Gemini
// response with an empty candidates array must not panic on index access.
func TestExtractFields_NoCandidates(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"candidates":[]}`))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.ExtractFields(context.Background(), "some text")
	if err == nil {
		t.Fatal("ExtractFields expected an error for a response with no candidates, got nil")
	}
}

// TestExtractFields_FallsBackAcrossModelsOnRateLimit covers the cross-cutting
// integration between extraction and gemini: GeminiClient.llm is a
// gemini.Generator, and NewGeminiClient wires it up as a
// gemini.FallbackClient internally, so a rate limit on the first configured
// model must transparently fall through to the second model and still
// succeed — exactly 2 HTTP calls, in order.
func TestExtractFields_FallsBackAcrossModelsOnRateLimit(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if len(calls) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","status":"RESOURCE_EXHAUSTED"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, `{"fields":[{"key":"invoice_number","value":"INV-1001"}]}`)))
	}))
	defer server.Close()

	client := &GeminiClient{
		llm: gemini.NewFallbackClient("test-api-key", server.URL, []string{"model-a", "model-b"}, http.DefaultClient),
	}

	result, err := client.ExtractFields(context.Background(), "Invoice #INV-1001")
	if err != nil {
		t.Fatalf("ExtractFields unexpected error: %v", err)
	}
	if result.Fields["invoice_number"] != "INV-1001" {
		t.Errorf("Fields = %v, want invoice_number = INV-1001", result.Fields)
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %v, want exactly 2 HTTP calls (fallback to second model)", calls)
	}
	if !strings.Contains(calls[0], "model-a:generateContent") {
		t.Errorf("calls[0] = %q, want it to contain model-a", calls[0])
	}
	if !strings.Contains(calls[1], "model-b:generateContent") {
		t.Errorf("calls[1] = %q, want it to contain model-b", calls[1])
	}
}

// TestExtractFields_LiveAPI is an optional, opt-in live-network test against
// the real Gemini API. It is skipped unless both GEMINI_API_KEY and
// EXTRACTION_LIVE_TEST are set, since no live API key is available in this
// sandbox and the rest of this file's fake-server tests are what must run
// unconditionally.
func TestExtractFields_LiveAPI(t *testing.T) {
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" || os.Getenv("EXTRACTION_LIVE_TEST") == "" {
		t.Skip("set GEMINI_API_KEY and EXTRACTION_LIVE_TEST=1 to run this test against the real Gemini API")
	}

	client := NewGeminiClient(apiKey, DefaultModels, nil)
	result, err := client.ExtractFields(context.Background(), "Invoice #A-42\nTotal due: $99.50\nDue date: 2026-09-01")
	if err != nil {
		t.Fatalf("ExtractFields against live API unexpected error: %v", err)
	}
	if len(result.Fields) == 0 {
		t.Fatal("ExtractFields against live API returned zero fields, want at least one")
	}
}
