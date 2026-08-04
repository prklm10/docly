package qa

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
// standing in for the real Gemini API, mirroring
// extraction/client_test.go's newTestClient — no real network calls (no
// live Gemini API key is available in this sandbox).
func newTestClient(baseURL string) *GeminiClient {
	return &GeminiClient{
		llm: gemini.NewClient("test-api-key", DefaultSynthesisModels[0], baseURL, http.DefaultClient),
	}
}

// generateContentResponseWithText builds a minimal, valid generateContent
// response body whose first candidate's text is the given content string,
// with a STOP finishReason.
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

// TestCheckGrounding_HappyPath covers: a grounding check call whose response
// matches the responseSchema parses into a GroundingResult.
func TestCheckGrounding_HappyPath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var captured struct {
			GenerationConfig *struct {
				ResponseMIMEType string         `json:"responseMimeType"`
				ResponseSchema   map[string]any `json:"responseSchema"`
			} `json:"generationConfig"`
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decoding captured request: %v", err)
		}
		if captured.GenerationConfig == nil || captured.GenerationConfig.ResponseMIMEType != "application/json" {
			t.Errorf("GenerationConfig = %+v, want responseMimeType application/json", captured.GenerationConfig)
		}
		if captured.GenerationConfig != nil && captured.GenerationConfig.ResponseSchema == nil {
			t.Error("GenerationConfig.ResponseSchema = nil, want the grounding schema")
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, `{"grounded":true,"reasoning":"excerpt directly answers the question"}`)))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	result, err := client.CheckGrounding(context.Background(), "What is the invoice total?", []string{"Invoice total: $500"})
	if err != nil {
		t.Fatalf("CheckGrounding unexpected error: %v", err)
	}
	if !result.Grounded {
		t.Errorf("Grounded = false, want true")
	}
	if result.Reasoning == "" {
		t.Error("Reasoning is empty, want a non-empty explanation")
	}
}

// TestCheckGrounding_NotGrounded covers: the model can legitimately return
// grounded:false, and CheckGrounding must surface that verdict rather than
// treating it as an error.
func TestCheckGrounding_NotGrounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, `{"grounded":false,"reasoning":"excerpt is unrelated to the question"}`)))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	result, err := client.CheckGrounding(context.Background(), "What is the capital of France?", []string{"the weather is sunny today"})
	if err != nil {
		t.Fatalf("CheckGrounding unexpected error: %v", err)
	}
	if result.Grounded {
		t.Error("Grounded = true, want false")
	}
}

// TestCheckGrounding_Refusal covers the error path: a model refusal (a
// non-STOP/MAX_TOKENS finishReason) during the grounding check must surface
// as a typed *gemini.RefusalError (wrapped with qa call-site context), not a
// generic untyped error — the same typed refusal handling extraction.Client
// has always had, now shared via the backend/internal/gemini package's
// GenerateContent. This is the bug the OpenAI->Gemini consolidation was
// meant to fix: qa's old hand-rolled OpenAI client collapsed a refusal into
// a generic error instead of a typed one.
func TestCheckGrounding_Refusal(t *testing.T) {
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
	_, err := client.CheckGrounding(context.Background(), "question", []string{"chunk"})
	if err == nil {
		t.Fatal("CheckGrounding expected an error on refusal, got nil")
	}

	var refusalErr *gemini.RefusalError
	if !errors.As(err, &refusalErr) {
		t.Fatalf("error = %v (%T), want it to wrap a *gemini.RefusalError", err, err)
	}
	if refusalErr.Reason != "SAFETY" {
		t.Errorf("RefusalError.Reason = %q, want %q", refusalErr.Reason, "SAFETY")
	}
}

// TestCheckGrounding_APIError covers the error path: a non-2xx response
// from Gemini must surface as a clear wrapped error.
func TestCheckGrounding_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","status":"RESOURCE_EXHAUSTED"}}`))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.CheckGrounding(context.Background(), "question", []string{"chunk"})
	if err == nil {
		t.Fatal("CheckGrounding expected an error for a non-2xx response, got nil")
	}
	if !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Errorf("error = %q, want it to contain the API error message", err.Error())
	}
}

// TestCheckGrounding_MalformedResponse covers a defensive error path: if the
// model's returned text is not valid JSON (should not happen with a
// responseSchema, but the client must not panic if it does), CheckGrounding
// returns a clear error.
func TestCheckGrounding_MalformedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, `not valid json`)))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.CheckGrounding(context.Background(), "question", []string{"chunk"})
	if err == nil {
		t.Fatal("CheckGrounding expected an error for malformed structured content, got nil")
	}
}

// TestSynthesizeAnswer_HappyPath covers: a synthesis call returns the
// model's free-text answer content, without a responseSchema (unlike
// CheckGrounding).
func TestSynthesizeAnswer_HappyPath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var captured struct {
			GenerationConfig *struct {
				ResponseMIMEType string `json:"responseMimeType"`
			} `json:"generationConfig"`
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decoding captured request: %v", err)
		}
		if captured.GenerationConfig != nil {
			t.Errorf("GenerationConfig = %+v, want nil for free-text synthesis", captured.GenerationConfig)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, "The invoice total is $500.")))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	answer, err := client.SynthesizeAnswer(context.Background(), "What is the invoice total?", []string{"Invoice total: $500"})
	if err != nil {
		t.Fatalf("SynthesizeAnswer unexpected error: %v", err)
	}
	if answer != "The invoice total is $500." {
		t.Errorf("answer = %q, want %q", answer, "The invoice total is $500.")
	}
}

// TestSynthesizeAnswer_Refusal covers the error path: a model refusal must
// surface as an error, not be returned as if it were an answer, and — since
// the drift fix — that error must wrap a typed *gemini.RefusalError rather
// than being collapsed into a plain fmt.Errorf as qa's previous
// package-local OpenAI client did.
func TestSynthesizeAnswer_Refusal(t *testing.T) {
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
	_, err := client.SynthesizeAnswer(context.Background(), "question", []string{"chunk"})
	if err == nil {
		t.Fatal("SynthesizeAnswer expected an error on refusal, got nil")
	}
	if !strings.Contains(err.Error(), "declined") {
		t.Errorf("error = %q, want it to mention the decline", err.Error())
	}

	var refusalErr *gemini.RefusalError
	if !errors.As(err, &refusalErr) {
		t.Fatalf("error = %v (%T), want it to wrap a *gemini.RefusalError", err, err)
	}
	if refusalErr.Reason != "SAFETY" {
		t.Errorf("RefusalError.Reason = %q, want %q", refusalErr.Reason, "SAFETY")
	}
}

// TestSynthesizeAnswer_APIError covers the error path: a non-2xx response
// from Gemini must surface as a clear wrapped error.
func TestSynthesizeAnswer_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","status":"RESOURCE_EXHAUSTED"}}`))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.SynthesizeAnswer(context.Background(), "question", []string{"chunk"})
	if err == nil {
		t.Fatal("SynthesizeAnswer expected an error for a non-2xx response, got nil")
	}
	if !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Errorf("error = %q, want it to contain the API error message", err.Error())
	}
}

// TestSynthesizeAnswer_FallsBackAcrossModelsOnRateLimit covers the
// cross-cutting integration between qa and gemini: GeminiClient.llm is a
// gemini.Generator, and NewGeminiClient wires it up as a
// gemini.FallbackClient internally, so a rate limit on the first configured
// model must transparently fall through to the second model and synthesis
// must still succeed — exactly 2 HTTP calls, in order.
func TestSynthesizeAnswer_FallsBackAcrossModelsOnRateLimit(t *testing.T) {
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
		_, _ = w.Write([]byte(generateContentResponseWithText(t, "The invoice total is $500.")))
	}))
	defer server.Close()

	client := &GeminiClient{
		llm: gemini.NewFallbackClient("test-api-key", server.URL, []string{"model-a", "model-b"}, http.DefaultClient),
	}

	answer, err := client.SynthesizeAnswer(context.Background(), "What is the invoice total?", []string{"Invoice total: $500"})
	if err != nil {
		t.Fatalf("SynthesizeAnswer unexpected error: %v", err)
	}
	if answer != "The invoice total is $500." {
		t.Errorf("answer = %q, want %q", answer, "The invoice total is $500.")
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

// TestCheckGrounding_FallsBackAcrossModelsOnRateLimit mirrors
// TestSynthesizeAnswer_FallsBackAcrossModelsOnRateLimit for the grounding
// check call path.
func TestCheckGrounding_FallsBackAcrossModelsOnRateLimit(t *testing.T) {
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
		_, _ = w.Write([]byte(generateContentResponseWithText(t, `{"grounded":true,"reasoning":"excerpt directly answers the question"}`)))
	}))
	defer server.Close()

	client := &GeminiClient{
		llm: gemini.NewFallbackClient("test-api-key", server.URL, []string{"model-a", "model-b"}, http.DefaultClient),
	}

	result, err := client.CheckGrounding(context.Background(), "What is the invoice total?", []string{"Invoice total: $500"})
	if err != nil {
		t.Fatalf("CheckGrounding unexpected error: %v", err)
	}
	if !result.Grounded {
		t.Error("Grounded = false, want true")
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

// TestSynthesizeAnswer_LiveAPI is an optional, opt-in live-network test
// against the real Gemini API, mirroring extraction.TestExtractFields_LiveAPI
// — skipped unless both GEMINI_API_KEY and QA_LIVE_TEST are set, since no
// live API key is available in this sandbox.
func TestSynthesizeAnswer_LiveAPI(t *testing.T) {
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" || os.Getenv("QA_LIVE_TEST") == "" {
		t.Skip("set GEMINI_API_KEY and QA_LIVE_TEST=1 to run this test against the real Gemini API")
	}

	client := NewGeminiClient(apiKey, DefaultSynthesisModels, nil)
	answer, err := client.SynthesizeAnswer(context.Background(), "What is the total?", []string{"Invoice #A-42, total due: $99.50"})
	if err != nil {
		t.Fatalf("SynthesizeAnswer against live API unexpected error: %v", err)
	}
	if answer == "" {
		t.Fatal("SynthesizeAnswer against live API returned empty answer")
	}
}
