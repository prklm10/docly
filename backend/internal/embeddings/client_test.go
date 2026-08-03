package embeddings

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestClient builds an OpenAIClient pointed at a local httptest.Server
// standing in for the real OpenAI API, so these tests exercise the actual
// request-construction/batching/response-parsing logic in client.go without
// any real network calls (no live OpenAI API key is available in this
// sandbox).
func newTestClient(baseURL string) *OpenAIClient {
	return &OpenAIClient{
		apiKey:     "test-api-key",
		model:      DefaultModel,
		baseURL:    baseURL,
		httpClient: http.DefaultClient,
	}
}

// fakeEmbeddingsResponse builds a minimal, valid OpenAI embeddings API
// response body for the given inputs, each embedding a distinct
// deterministic vector so tests can verify per-input correspondence.
func fakeEmbeddingsResponse(inputs []string) embeddingsResponse {
	resp := embeddingsResponse{}
	for i := range inputs {
		vec := make([]float32, Dimensions)
		vec[0] = float32(i + 1)
		resp.Data = append(resp.Data, struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}{Embedding: vec, Index: i})
	}
	return resp
}

// TestEmbed_HappyPath covers: a batch of inputs -> one HTTP call -> one
// embedding vector per input, in order, each with the expected dimension.
func TestEmbed_HappyPath(t *testing.T) {
	var callCount int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var req embeddingsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decoding request body: %v", err)
		}
		resp := fakeEmbeddingsResponse(req.Input)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	inputs := []string{"chunk one", "chunk two", "chunk three"}
	vectors, err := client.Embed(context.Background(), inputs)
	if err != nil {
		t.Fatalf("Embed() unexpected error: %v", err)
	}

	if callCount != 1 {
		t.Errorf("HTTP calls = %d, want 1 (a single batched request for %d inputs)", callCount, len(inputs))
	}
	if len(vectors) != len(inputs) {
		t.Fatalf("Embed() returned %d vectors, want %d", len(vectors), len(inputs))
	}
	for i, v := range vectors {
		if len(v) != Dimensions {
			t.Errorf("vector %d dimension = %d, want %d", i, len(v), Dimensions)
		}
		if v[0] != float32(i+1) {
			t.Errorf("vector %d = %v, want it to correspond to input %d (out-of-order result)", i, v, i)
		}
	}
}

// TestEmbed_RequestConstruction verifies the request sent to OpenAI carries
// the configured model, the API key as a bearer token, and all inputs in a
// single request body.
func TestEmbed_RequestConstruction(t *testing.T) {
	var captured embeddingsRequest
	var authHeader string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decoding request body: %v", err)
		}
		resp := fakeEmbeddingsResponse(captured.Input)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	client.apiKey = "sk-test-123"

	if _, err := client.Embed(context.Background(), []string{"only input"}); err != nil {
		t.Fatalf("Embed() unexpected error: %v", err)
	}

	if authHeader != "Bearer sk-test-123" {
		t.Errorf("Authorization header = %q, want %q", authHeader, "Bearer sk-test-123")
	}
	if captured.Model != DefaultModel {
		t.Errorf("Model = %q, want %q", captured.Model, DefaultModel)
	}
	if len(captured.Input) != 1 || captured.Input[0] != "only input" {
		t.Errorf("Input = %v, want [%q]", captured.Input, "only input")
	}
}

// TestEmbed_LargeBatch_SplitsIntoMultipleRequests covers the plan's
// documented fallback: a chunk count larger than maxBatchSize must still
// succeed, transparently split into fixed-size batch groups rather than one
// call per chunk or a single oversized request.
func TestEmbed_LargeBatch_SplitsIntoMultipleRequests(t *testing.T) {
	var callCount int
	var batchSizes []int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var req embeddingsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decoding request body: %v", err)
		}
		batchSizes = append(batchSizes, len(req.Input))
		if len(req.Input) > maxBatchSize {
			t.Errorf("request batch size = %d, want <= %d (maxBatchSize)", len(req.Input), maxBatchSize)
		}
		resp := fakeEmbeddingsResponse(req.Input)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := newTestClient(server.URL)

	total := maxBatchSize + 25
	inputs := make([]string, total)
	for i := range inputs {
		inputs[i] = "chunk"
	}

	vectors, err := client.Embed(context.Background(), inputs)
	if err != nil {
		t.Fatalf("Embed() unexpected error: %v", err)
	}
	if len(vectors) != total {
		t.Fatalf("Embed() returned %d vectors, want %d", len(vectors), total)
	}
	if callCount != 2 {
		t.Errorf("HTTP calls = %d, want 2 (one request of %d + one of %d)", callCount, maxBatchSize, total-maxBatchSize)
	}
}

// TestEmbed_APIError covers the error path: a non-2xx response from OpenAI
// must surface as a clear wrapped error including the API's error message,
// not a panic or a silently empty result.
func TestEmbed_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}`))
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.Embed(context.Background(), []string{"some text"})
	if err == nil {
		t.Fatal("Embed() expected an error for a non-2xx response, got nil")
	}
	if !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Errorf("error message = %q, want it to contain the API error message", err.Error())
	}
}

// TestEmbed_MismatchedResultCount covers a defensive error path: an OpenAI
// response returning a different number of embeddings than inputs sent must
// not panic or silently misalign results.
func TestEmbed_MismatchedResultCount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := fakeEmbeddingsResponse([]string{"only one"})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	_, err := client.Embed(context.Background(), []string{"input one", "input two"})
	if err == nil {
		t.Fatal("Embed() expected an error when the response embedding count doesn't match the input count, got nil")
	}
}

// TestEmbed_NoInputs covers the edge case: calling Embed with zero inputs is
// a caller error, not a valid zero-vector no-op API call.
func TestEmbed_NoInputs(t *testing.T) {
	client := newTestClient("http://unused.invalid")
	_, err := client.Embed(context.Background(), nil)
	if err == nil {
		t.Fatal("Embed() expected an error for zero inputs, got nil")
	}
}
