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

	"backend/internal/openai"
)

// newTestClient builds an OpenAIClient pointed at a local httptest.Server
// standing in for the real OpenAI API, mirroring
// extraction/client_test.go's newTestClient — no real network calls (no
// live OpenAI API key is available in this sandbox).
func newTestClient(baseURL string) *OpenAIClient {
	return &OpenAIClient{
		model: DefaultSynthesisModel,
		llm:   openai.NewClient("test-api-key", baseURL, http.DefaultClient),
	}
}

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

// TestCheckGrounding_HappyPath covers: a grounding check call whose response
// matches the Structured Outputs schema parses into a GroundingResult.
func TestCheckGrounding_HappyPath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var captured openai.ChatCompletionsRequest
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decoding captured request: %v", err)
		}
		if captured.ResponseFormat == nil || captured.ResponseFormat.Type != "json_schema" {
			t.Errorf("ResponseFormat = %+v, want json_schema Structured Outputs", captured.ResponseFormat)
		}
		if captured.ResponseFormat != nil && !captured.ResponseFormat.JSONSchema.Strict {
			t.Error("JSONSchema.Strict = false, want true")
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(chatResponseWithContent(t, `{"grounded":true,"reasoning":"excerpt directly answers the question"}`)))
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
		_, _ = w.Write([]byte(chatResponseWithContent(t, `{"grounded":false,"reasoning":"excerpt is unrelated to the question"}`)))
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

// TestCheckGrounding_Refusal covers the error path: a model refusal during
// the grounding check must surface as a typed *openai.RefusalError (wrapped
// with qa call-site context), not a generic untyped error — the same typed
// refusal handling extraction.Client has always had, now shared via the
// backend/internal/openai package's CreateChatCompletion.
func TestCheckGrounding_Refusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "", "refusal": "cannot evaluate this content"}},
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

	var refusalErr *openai.RefusalError
	if !errors.As(err, &refusalErr) {
		t.Fatalf("error = %v (%T), want it to wrap a *openai.RefusalError", err, err)
	}
	if refusalErr.Reason != "cannot evaluate this content" {
		t.Errorf("RefusalError.Reason = %q, want %q", refusalErr.Reason, "cannot evaluate this content")
	}
}

// TestSynthesizeAnswer_HappyPath covers: a synthesis call returns the
// model's free-text answer content, without a Structured Outputs
// response_format (unlike CheckGrounding).
func TestSynthesizeAnswer_HappyPath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var captured openai.ChatCompletionsRequest
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decoding captured request: %v", err)
		}
		if captured.ResponseFormat != nil {
			t.Errorf("ResponseFormat = %+v, want nil for free-text synthesis", captured.ResponseFormat)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(chatResponseWithContent(t, "The invoice total is $500.")))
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
// the drift fix — that error must wrap a typed *openai.RefusalError rather
// than being collapsed into a plain fmt.Errorf as qa's previous
// package-local client did.
func TestSynthesizeAnswer_Refusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "", "refusal": "cannot comply"}},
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
	if !strings.Contains(err.Error(), "refused") {
		t.Errorf("error = %q, want it to mention the refusal", err.Error())
	}

	var refusalErr *openai.RefusalError
	if !errors.As(err, &refusalErr) {
		t.Fatalf("error = %v (%T), want it to wrap a *openai.RefusalError", err, err)
	}
	if refusalErr.Reason != "cannot comply" {
		t.Errorf("RefusalError.Reason = %q, want %q", refusalErr.Reason, "cannot comply")
	}
}

// TestSynthesizeAnswer_APIError covers the error path: a non-2xx response
// from OpenAI must surface as a clear wrapped error.
func TestSynthesizeAnswer_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}`))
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

// TestSynthesizeAnswer_LiveAPI is an optional, opt-in live-network test
// against the real OpenAI API, mirroring
// extraction.TestExtractFields_LiveAPI — skipped unless both
// OPENAI_API_KEY and QA_LIVE_TEST are set, since no live API key is
// available in this sandbox.
func TestSynthesizeAnswer_LiveAPI(t *testing.T) {
	apiKey := os.Getenv("OPENAI_API_KEY")
	if apiKey == "" || os.Getenv("QA_LIVE_TEST") == "" {
		t.Skip("set OPENAI_API_KEY and QA_LIVE_TEST=1 to run this test against the real OpenAI API")
	}

	client := NewOpenAIClient(apiKey)
	answer, err := client.SynthesizeAnswer(context.Background(), "What is the total?", []string{"Invoice #A-42, total due: $99.50"})
	if err != nil {
		t.Fatalf("SynthesizeAnswer against live API unexpected error: %v", err)
	}
	if answer == "" {
		t.Fatal("SynthesizeAnswer against live API returned empty answer")
	}
}
