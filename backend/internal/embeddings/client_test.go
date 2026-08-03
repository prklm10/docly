package embeddings

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestClient builds a GeminiClient pointed at a local httptest.Server
// standing in for the real Gemini API, so these tests exercise the actual
// request-construction/batching/response-parsing logic in client.go without
// any real network calls (no live Gemini API key is available in this
// sandbox).
func newTestClient(baseURL string) *GeminiClient {
	return &GeminiClient{
		apiKey:     "test-api-key",
		model:      DefaultModel,
		baseURL:    baseURL,
		httpClient: http.DefaultClient,
	}
}

// fakeBatchEmbedResponse builds a minimal, valid Gemini batchEmbedContents
// API response body for the given request, each embedding a distinct
// deterministic vector so tests can verify per-input correspondence
// (embeddings[] returned in the same order as requests[], per
// https://ai.google.dev/api/embeddings — there is no per-item id/correlation
// field to key off of instead).
func fakeBatchEmbedResponse(req batchEmbedContentsRequest) batchEmbedContentsResponse {
	resp := batchEmbedContentsResponse{}
	for i := range req.Requests {
		vec := make([]float32, Dimensions)
		vec[0] = float32(i + 1)
		resp.Embeddings = append(resp.Embeddings, struct {
			Values []float32 `json:"values"`
		}{Values: vec})
	}
	return resp
}

// TestEmbed_HappyPath covers: a batch of inputs -> one HTTP call -> one
// embedding vector per input, in order, each with the expected dimension.
func TestEmbed_HappyPath(t *testing.T) {
	var callCount int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var req batchEmbedContentsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decoding request body: %v", err)
		}
		resp := fakeBatchEmbedResponse(req)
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

// TestEmbed_RequestConstruction verifies the request sent to Gemini carries
// the configured model (both in the URL path and, fully-qualified, inside
// each sub-request), the API key via the x-goog-api-key header, and all
// inputs in a single request body.
func TestEmbed_RequestConstruction(t *testing.T) {
	var captured batchEmbedContentsRequest
	var apiKeyHeader string
	var requestPath string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiKeyHeader = r.Header.Get("x-goog-api-key")
		requestPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatalf("decoding request body: %v", err)
		}
		resp := fakeBatchEmbedResponse(captured)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client := newTestClient(server.URL)
	client.apiKey = "test-key-123"

	if _, err := client.Embed(context.Background(), []string{"only input"}); err != nil {
		t.Fatalf("Embed() unexpected error: %v", err)
	}

	if apiKeyHeader != "test-key-123" {
		t.Errorf("x-goog-api-key header = %q, want %q", apiKeyHeader, "test-key-123")
	}
	wantPath := "/models/" + DefaultModel + ":batchEmbedContents"
	if requestPath != wantPath {
		t.Errorf("request path = %q, want %q", requestPath, wantPath)
	}
	if len(captured.Requests) != 1 {
		t.Fatalf("Requests = %v, want exactly 1 entry", captured.Requests)
	}
	wantModel := "models/" + DefaultModel
	if captured.Requests[0].Model != wantModel {
		t.Errorf("Requests[0].Model = %q, want %q (fully-qualified form)", captured.Requests[0].Model, wantModel)
	}
	if len(captured.Requests[0].Content.Parts) != 1 || captured.Requests[0].Content.Parts[0].Text != "only input" {
		t.Errorf("Requests[0].Content.Parts = %v, want a single part with text %q", captured.Requests[0].Content.Parts, "only input")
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
		var req batchEmbedContentsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decoding request body: %v", err)
		}
		batchSizes = append(batchSizes, len(req.Requests))
		if len(req.Requests) > maxBatchSize {
			t.Errorf("request batch size = %d, want <= %d (maxBatchSize)", len(req.Requests), maxBatchSize)
		}
		resp := fakeBatchEmbedResponse(req)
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

// TestEmbed_APIError covers the error path: a non-2xx response from Gemini
// must surface as a clear wrapped error including the API's error message,
// not a panic or a silently empty result.
func TestEmbed_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded","status":"RESOURCE_EXHAUSTED"}}`))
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

// TestEmbed_MismatchedResultCount covers a defensive error path: a Gemini
// response returning a different number of embeddings than inputs sent must
// not panic or silently misalign results. This matters more here than it did
// for the prior OpenAI-based client: Gemini's batchEmbedContents response
// carries no per-item id/correlation field, so there is no way to even
// detect *which* input a mismatched result set belongs to — a count check is
// the only defense available.
func TestEmbed_MismatchedResultCount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := batchEmbedContentsResponse{}
		vec := make([]float32, Dimensions)
		resp.Embeddings = append(resp.Embeddings, struct {
			Values []float32 `json:"values"`
		}{Values: vec})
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
