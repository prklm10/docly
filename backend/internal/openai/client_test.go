package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// chatResponseWithContent builds a minimal, valid Chat Completions response
// body whose message content is the given string.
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

// TestCreateChatCompletion_HappyPath covers: a 200 response with message
// content is returned as-is.
func TestCreateChatCompletion_HappyPath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(chatResponseWithContent(t, `{"hello":"world"}`)))
	}))
	defer server.Close()

	client := NewClient("test-api-key", server.URL, http.DefaultClient)
	content, err := client.CreateChatCompletion(context.Background(), ChatCompletionsRequest{
		Model:    "gpt-4o-mini",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("CreateChatCompletion unexpected error: %v", err)
	}
	if content != `{"hello":"world"}` {
		t.Errorf("content = %q, want %q", content, `{"hello":"world"}`)
	}
}

// TestCreateChatCompletion_RequestConstruction verifies the request sent to
// OpenAI carries the configured model, the API key as a bearer token, the
// messages, and an optional response_format when provided.
func TestCreateChatCompletion_RequestConstruction(t *testing.T) {
	var captured ChatCompletionsRequest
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

	client := NewClient("sk-test-123", server.URL, http.DefaultClient)

	req := ChatCompletionsRequest{
		Model: "gpt-4o-mini",
		Messages: []ChatMessage{
			{Role: "system", Content: "system prompt"},
			{Role: "user", Content: "some document text"},
		},
		ResponseFormat: &ResponseFormat{
			Type: "json_schema",
			JSONSchema: JSONSchemaSpec{
				Name:   "test_schema",
				Strict: true,
				Schema: map[string]any{"type": "object"},
			},
		},
	}

	if _, err := client.CreateChatCompletion(context.Background(), req); err != nil {
		t.Fatalf("CreateChatCompletion unexpected error: %v", err)
	}

	if authHeader != "Bearer sk-test-123" {
		t.Errorf("Authorization header = %q, want %q", authHeader, "Bearer sk-test-123")
	}
	if captured.Model != "gpt-4o-mini" {
		t.Errorf("Model = %q, want %q", captured.Model, "gpt-4o-mini")
	}
	if captured.ResponseFormat == nil || captured.ResponseFormat.Type != "json_schema" {
		t.Errorf("ResponseFormat = %+v, want json_schema", captured.ResponseFormat)
	}
	if captured.ResponseFormat != nil && !captured.ResponseFormat.JSONSchema.Strict {
		t.Error("ResponseFormat.JSONSchema.Strict = false, want true")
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

// TestCreateChatCompletion_NoResponseFormat covers: a request with a nil
// ResponseFormat omits response_format from the JSON body entirely (rather
// than sending an empty object), matching a free-text completion call.
func TestCreateChatCompletion_NoResponseFormat(t *testing.T) {
	var raw map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Fatalf("decoding raw request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(chatResponseWithContent(t, "an answer")))
	}))
	defer server.Close()

	client := NewClient("test-api-key", server.URL, http.DefaultClient)
	if _, err := client.CreateChatCompletion(context.Background(), ChatCompletionsRequest{
		Model:    "gpt-4o-mini",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("CreateChatCompletion unexpected error: %v", err)
	}

	if _, ok := raw["response_format"]; ok {
		t.Errorf("request body = %v, want no response_format key when ResponseFormat is nil", raw)
	}
}

// TestCreateChatCompletion_Refusal covers the error path: a model refusal
// must surface as a *RefusalError carrying the refusal reason, not be
// returned as if it were content.
func TestCreateChatCompletion_Refusal(t *testing.T) {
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

	client := NewClient("test-api-key", server.URL, http.DefaultClient)
	_, err := client.CreateChatCompletion(context.Background(), ChatCompletionsRequest{
		Model:    "gpt-4o-mini",
		Messages: []ChatMessage{{Role: "user", Content: "some text"}},
	})
	if err == nil {
		t.Fatal("CreateChatCompletion expected an error on refusal, got nil")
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

// TestCreateChatCompletion_APIError covers the error path: a non-2xx
// response from OpenAI must surface as a clear wrapped error including the
// API's error message, not a panic or a silently empty result.
func TestCreateChatCompletion_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}`))
	}))
	defer server.Close()

	client := NewClient("test-api-key", server.URL, http.DefaultClient)
	_, err := client.CreateChatCompletion(context.Background(), ChatCompletionsRequest{
		Model:    "gpt-4o-mini",
		Messages: []ChatMessage{{Role: "user", Content: "some text"}},
	})
	if err == nil {
		t.Fatal("CreateChatCompletion expected an error for a non-2xx response, got nil")
	}
	if !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Errorf("error message = %q, want it to contain the API error message", err.Error())
	}
}

// TestCreateChatCompletion_APIErrorNoMessage covers the defensive fallback:
// a non-2xx response whose body doesn't parse into the expected error shape
// still surfaces a clear "unknown error" message rather than an empty one.
func TestCreateChatCompletion_APIErrorNoMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	client := NewClient("test-api-key", server.URL, http.DefaultClient)
	_, err := client.CreateChatCompletion(context.Background(), ChatCompletionsRequest{
		Model:    "gpt-4o-mini",
		Messages: []ChatMessage{{Role: "user", Content: "some text"}},
	})
	if err == nil {
		t.Fatal("CreateChatCompletion expected an error for a non-2xx response, got nil")
	}
	if !strings.Contains(err.Error(), "unknown error") {
		t.Errorf("error message = %q, want it to contain the fallback \"unknown error\"", err.Error())
	}
}

// TestCreateChatCompletion_NoChoices covers a defensive error path: a
// response with an empty choices array must not panic on index access.
func TestCreateChatCompletion_NoChoices(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer server.Close()

	client := NewClient("test-api-key", server.URL, http.DefaultClient)
	_, err := client.CreateChatCompletion(context.Background(), ChatCompletionsRequest{
		Model:    "gpt-4o-mini",
		Messages: []ChatMessage{{Role: "user", Content: "some text"}},
	})
	if err == nil {
		t.Fatal("CreateChatCompletion expected an error for a response with no choices, got nil")
	}
}

// TestCreateChatCompletion_NeitherContentNorRefusal covers a defensive error
// path: a response with neither content nor a refusal must not be silently
// treated as an empty success.
func TestCreateChatCompletion_NeitherContentNorRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(chatResponseWithContent(t, "")))
	}))
	defer server.Close()

	client := NewClient("test-api-key", server.URL, http.DefaultClient)
	_, err := client.CreateChatCompletion(context.Background(), ChatCompletionsRequest{
		Model:    "gpt-4o-mini",
		Messages: []ChatMessage{{Role: "user", Content: "some text"}},
	})
	if err == nil {
		t.Fatal("CreateChatCompletion expected an error for a response with neither content nor a refusal, got nil")
	}
}

// TestCreateChatCompletion_MalformedResponseBody covers a defensive error
// path: a response body that isn't valid JSON must surface a clear decode
// error, not a panic.
func TestCreateChatCompletion_MalformedResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`not valid json`))
	}))
	defer server.Close()

	client := NewClient("test-api-key", server.URL, http.DefaultClient)
	_, err := client.CreateChatCompletion(context.Background(), ChatCompletionsRequest{
		Model:    "gpt-4o-mini",
		Messages: []ChatMessage{{Role: "user", Content: "some text"}},
	})
	if err == nil {
		t.Fatal("CreateChatCompletion expected an error for a malformed response body, got nil")
	}
}
