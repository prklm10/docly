package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// generateContentResponseWithText builds a minimal, valid generateContent
// response body whose first candidate's text is the given string and whose
// finishReason is the given reason (pass "" to omit it).
func generateContentResponseWithText(t *testing.T, text, finishReason string) string {
	t.Helper()
	candidate := map[string]any{
		"content": map[string]any{
			"parts": []map[string]any{
				{"text": text},
			},
		},
	}
	if finishReason != "" {
		candidate["finishReason"] = finishReason
	}
	resp := map[string]any{
		"candidates": []map[string]any{candidate},
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshaling fake response: %v", err)
	}
	return string(b)
}

// TestGenerateContent_HappyPath covers: a 200 response with STOP finishReason
// and candidate text is returned as-is.
func TestGenerateContent_HappyPath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, `{"hello":"world"}`, "STOP")))
	}))
	defer server.Close()

	client := NewClient("test-api-key", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)
	content, err := client.GenerateContent(context.Background(), "system prompt", "hi", nil)
	if err != nil {
		t.Fatalf("GenerateContent unexpected error: %v", err)
	}
	if content != `{"hello":"world"}` {
		t.Errorf("content = %q, want %q", content, `{"hello":"world"}`)
	}
}

// TestGenerateContent_RequestConstruction verifies the request sent to
// Gemini carries the configured model in the URL path, the API key as the
// x-goog-api-key header, the user content as contents[0].parts[0].text, the
// system prompt as a top-level systemInstruction, and a responseSchema when
// provided.
func TestGenerateContent_RequestConstruction(t *testing.T) {
	var captured generateContentRequest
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
		_, _ = w.Write([]byte(generateContentResponseWithText(t, `{"fields":[]}`, "STOP")))
	}))
	defer server.Close()

	client := NewClient("test-api-key-123", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)

	schema := map[string]any{"type": "OBJECT"}
	if _, err := client.GenerateContent(context.Background(), "system prompt", "some document text", schema); err != nil {
		t.Fatalf("GenerateContent unexpected error: %v", err)
	}

	if apiKeyHeader != "test-api-key-123" {
		t.Errorf("x-goog-api-key header = %q, want %q", apiKeyHeader, "test-api-key-123")
	}
	if !strings.Contains(requestPath, "gemini-3.5-flash-lite:generateContent") {
		t.Errorf("request path = %q, want it to contain the model and :generateContent", requestPath)
	}
	if captured.SystemInstruction == nil || len(captured.SystemInstruction.Parts) != 1 || captured.SystemInstruction.Parts[0].Text != "system prompt" {
		t.Errorf("SystemInstruction = %+v, want a single part with %q", captured.SystemInstruction, "system prompt")
	}
	if len(captured.Contents) != 1 || len(captured.Contents[0].Parts) != 1 || captured.Contents[0].Parts[0].Text != "some document text" {
		t.Errorf("Contents = %+v, want a single user part with %q", captured.Contents, "some document text")
	}
	if captured.GenerationConfig == nil || captured.GenerationConfig.ResponseMIMEType != "application/json" {
		t.Errorf("GenerationConfig = %+v, want responseMimeType application/json", captured.GenerationConfig)
	}
	if captured.GenerationConfig != nil && captured.GenerationConfig.ResponseSchema == nil {
		t.Error("GenerationConfig.ResponseSchema = nil, want the provided schema")
	}
}

// TestGenerateContent_NoResponseSchema covers: a nil responseSchema omits
// generationConfig from the JSON body entirely (rather than sending an empty
// object), matching a free-text generation call.
func TestGenerateContent_NoResponseSchema(t *testing.T) {
	var raw map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Fatalf("decoding raw request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, "an answer", "STOP")))
	}))
	defer server.Close()

	client := NewClient("test-api-key", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)
	if _, err := client.GenerateContent(context.Background(), "", "hi", nil); err != nil {
		t.Fatalf("GenerateContent unexpected error: %v", err)
	}

	if _, ok := raw["generationConfig"]; ok {
		t.Errorf("request body = %v, want no generationConfig key when responseSchema is nil", raw)
	}
	if _, ok := raw["systemInstruction"]; ok {
		t.Errorf("request body = %v, want no systemInstruction key when systemPrompt is empty", raw)
	}
}

// TestGenerateContent_BlockedPrompt covers the decline path: a non-empty
// promptFeedback.blockReason (input rejected before generation started) must
// surface as a *RefusalError carrying that reason, not be treated as empty
// content.
func TestGenerateContent_BlockedPrompt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"candidates": []map[string]any{},
			"promptFeedback": map[string]any{
				"blockReason": "SAFETY",
			},
		}
		b, _ := json.Marshal(resp)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	}))
	defer server.Close()

	client := NewClient("test-api-key", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)
	_, err := client.GenerateContent(context.Background(), "system prompt", "some text", nil)
	if err == nil {
		t.Fatal("GenerateContent expected an error on a blocked prompt, got nil")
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

// TestGenerateContent_FinishReasonRefusal covers the decline path: a
// candidate finishReason other than STOP/MAX_TOKENS (e.g. a post-generation
// safety cutoff) must surface as a *RefusalError, not be parsed as normal
// content.
func TestGenerateContent_FinishReasonRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, "", "PROHIBITED_CONTENT")))
	}))
	defer server.Close()

	client := NewClient("test-api-key", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)
	_, err := client.GenerateContent(context.Background(), "system prompt", "some text", nil)
	if err == nil {
		t.Fatal("GenerateContent expected an error for a non-STOP finishReason, got nil")
	}

	var refusalErr *RefusalError
	if !errors.As(err, &refusalErr) {
		t.Fatalf("error = %v (%T), want a *RefusalError", err, err)
	}
	if refusalErr.Reason != "PROHIBITED_CONTENT" {
		t.Errorf("RefusalError.Reason = %q, want %q", refusalErr.Reason, "PROHIBITED_CONTENT")
	}
}

// TestGenerateContent_MaxTokensIsNotARefusal covers the important
// distinction: MAX_TOKENS means truncation, not a decline. Whatever partial
// content the model produced must still be returned successfully.
func TestGenerateContent_MaxTokensIsNotARefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, "partial content", "MAX_TOKENS")))
	}))
	defer server.Close()

	client := NewClient("test-api-key", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)
	content, err := client.GenerateContent(context.Background(), "system prompt", "some text", nil)
	if err != nil {
		t.Fatalf("GenerateContent unexpected error for MAX_TOKENS: %v", err)
	}
	if content != "partial content" {
		t.Errorf("content = %q, want %q", content, "partial content")
	}
}

// TestGenerateContent_APIError covers the error path: a non-2xx response
// from Gemini must surface as a clear wrapped error including the API's
// error message, not a panic or a silently empty result.
func TestGenerateContent_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","status":"RESOURCE_EXHAUSTED"}}`))
	}))
	defer server.Close()

	client := NewClient("test-api-key", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)
	_, err := client.GenerateContent(context.Background(), "system prompt", "some text", nil)
	if err == nil {
		t.Fatal("GenerateContent expected an error for a non-2xx response, got nil")
	}
	if !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Errorf("error message = %q, want it to contain the API error message", err.Error())
	}
}

// TestGenerateContent_APIErrorNoMessage covers the defensive fallback: a
// non-2xx response whose body doesn't parse into the expected error shape
// still surfaces a clear "unknown error" message rather than an empty one.
func TestGenerateContent_APIErrorNoMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	client := NewClient("test-api-key", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)
	_, err := client.GenerateContent(context.Background(), "system prompt", "some text", nil)
	if err == nil {
		t.Fatal("GenerateContent expected an error for a non-2xx response, got nil")
	}
	if !strings.Contains(err.Error(), "unknown error") {
		t.Errorf("error message = %q, want it to contain the fallback \"unknown error\"", err.Error())
	}
}

// TestGenerateContent_NoCandidates covers a defensive error path: a response
// with an empty candidates array (and no blockReason) must not panic on
// index access.
func TestGenerateContent_NoCandidates(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"candidates":[]}`))
	}))
	defer server.Close()

	client := NewClient("test-api-key", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)
	_, err := client.GenerateContent(context.Background(), "system prompt", "some text", nil)
	if err == nil {
		t.Fatal("GenerateContent expected an error for a response with no candidates, got nil")
	}
}

// TestGenerateContent_NeitherContentNorDecline covers a defensive error path:
// a response with a STOP finishReason but no text parts must not be
// silently treated as an empty success.
func TestGenerateContent_NeitherContentNorDecline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(generateContentResponseWithText(t, "", "STOP")))
	}))
	defer server.Close()

	client := NewClient("test-api-key", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)
	_, err := client.GenerateContent(context.Background(), "system prompt", "some text", nil)
	if err == nil {
		t.Fatal("GenerateContent expected an error for a response with neither content nor a decline reason, got nil")
	}
}

// TestGenerateContent_MalformedResponseBody covers a defensive error path: a
// response body that isn't valid JSON must surface a clear decode error, not
// a panic.
func TestGenerateContent_MalformedResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`not valid json`))
	}))
	defer server.Close()

	client := NewClient("test-api-key", "gemini-3.5-flash-lite", server.URL, http.DefaultClient)
	_, err := client.GenerateContent(context.Background(), "system prompt", "some text", nil)
	if err == nil {
		t.Fatal("GenerateContent expected an error for a malformed response body, got nil")
	}
}
