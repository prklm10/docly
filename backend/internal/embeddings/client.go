package embeddings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"
)

// DefaultModel is the OpenAI embeddings model used for ingest (U4) and, in
// U6, for embedding incoming Q&A questions with the same model so query and
// chunk vectors are comparable.
const DefaultModel = "text-embedding-3-small"

// Dimensions is the vector length text-embedding-3-small returns, matching
// the chunks.embedding vector(1536) column (migrations/0001_init.sql).
// Callers use this to validate a returned embedding's dimension before
// persisting it — an unexpected dimension must fail loudly, not surface as
// an obscure pgvector insert error later.
const Dimensions = 1536

const defaultBaseURL = "https://api.openai.com/v1"

// maxBatchSize caps how many chunk inputs go into a single OpenAI
// embeddings API request. The plan's Key Technical Decision is a single
// batched call per document to bound the synchronous upload handler to one
// embedding round-trip; this cap is the documented fallback for a document
// whose chunk count is unusually large, splitting into fixed-size batch
// groups rather than one call per chunk. 100 is comfortably under OpenAI's
// practical per-request input-array limits while keeping each request's
// payload/latency predictable for a synchronous request handler.
const maxBatchSize = 100

// Client is the embeddings dependency the documents pipeline needs. It is
// an interface — not just the concrete OpenAIClient below — so the upload
// handler's pipeline and tests can substitute a fake implementation rather
// than making real network calls (no live OpenAI API key is available in
// this sandbox; see client_test.go and documents/handler_test.go).
type Client interface {
	// Embed returns one embedding vector per input, in the same order as
	// inputs. Per the plan, this is a single batched API call for the
	// common case (bounding the caller to one round-trip); if len(inputs)
	// exceeds maxBatchSize, Embed transparently splits into multiple
	// fixed-size requests rather than failing or forcing the caller to
	// batch manually.
	Embed(ctx context.Context, inputs []string) ([][]float32, error)
}

// OpenAIClient calls OpenAI's embeddings API. It implements Client.
type OpenAIClient struct {
	apiKey     string
	model      string
	baseURL    string
	httpClient *http.Client
}

var _ Client = (*OpenAIClient)(nil)

// NewOpenAIClient builds an OpenAIClient using DefaultModel and the real
// OpenAI API base URL, with a timeout generous enough for a synchronous
// pipeline stage embedding a batch of chunks from a large document.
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

// --- OpenAI embeddings API wire types (request/response subset used) ---

type embeddingsRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingsResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// Embed implements Client.
func (c *OpenAIClient) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("embeddings: no inputs to embed")
	}

	vectors := make([][]float32, 0, len(inputs))
	for start := 0; start < len(inputs); start += maxBatchSize {
		end := start + maxBatchSize
		if end > len(inputs) {
			end = len(inputs)
		}

		batchVectors, err := c.embedBatch(ctx, inputs[start:end])
		if err != nil {
			return nil, err
		}
		vectors = append(vectors, batchVectors...)
	}

	return vectors, nil
}

// embedBatch sends a single OpenAI embeddings API request for the given
// inputs (must be <= maxBatchSize) and returns their embedding vectors in
// the same order as inputs, using each result's "index" field to reorder
// defensively rather than assuming response order matches request order.
func (c *OpenAIClient) embedBatch(ctx context.Context, inputs []string) ([][]float32, error) {
	reqBody := embeddingsRequest{
		Model: c.model,
		Input: inputs,
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("embeddings: encoding request body: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("embeddings: building request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("embeddings: calling openai embeddings api: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("embeddings: reading openai response body: %w", err)
	}

	var parsed embeddingsResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("embeddings: decoding openai response (status %d): %w", resp.StatusCode, err)
	}

	if resp.StatusCode != http.StatusOK {
		msg := "unknown error"
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return nil, fmt.Errorf("embeddings: openai api error (status %d): %s", resp.StatusCode, msg)
	}

	if len(parsed.Data) != len(inputs) {
		return nil, fmt.Errorf("embeddings: openai response returned %d embeddings for %d inputs", len(parsed.Data), len(inputs))
	}

	sort.Slice(parsed.Data, func(i, j int) bool { return parsed.Data[i].Index < parsed.Data[j].Index })

	vectors := make([][]float32, len(parsed.Data))
	for i, d := range parsed.Data {
		vectors[i] = d.Embedding
	}

	return vectors, nil
}
