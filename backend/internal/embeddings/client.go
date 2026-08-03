package embeddings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// DefaultModel is the Gemini embeddings model used for ingest (U4) and, in
// U6, for embedding incoming Q&A questions with the same model so query and
// chunk vectors are comparable. gemini-embedding-001 is Google's GA, stable
// text embeddings model.
const DefaultModel = "gemini-embedding-001"

// Dimensions is the vector length this package's embeddings use, matching
// the chunks.embedding vector(3072) column (migrations/0001_init.sql).
// gemini-embedding-001's native output is 3072-dimensional; this client does
// not set generationConfig's outputDimensionality to truncate it, since
// Gemini's docs require a manual L2-renormalization step when the output is
// truncated below the model's native size — using the full-size output
// avoids that complexity entirely. Callers use this constant to validate a
// returned embedding's dimension before persisting it — an unexpected
// dimension must fail loudly, not surface as an obscure pgvector insert
// error later.
const Dimensions = 3072

const defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// maxBatchSize caps how many chunk inputs go into a single
// batchEmbedContents request. The plan's Key Technical Decision is a single
// batched call per document to bound the synchronous upload handler to one
// embedding round-trip; this cap is the documented fallback for a document
// whose chunk count is unusually large, splitting into fixed-size batch
// groups rather than one call per chunk.
//
// 100 carries over unchanged from the prior OpenAI-based client. Gemini's
// batchEmbedContents reference (https://ai.google.dev/api/embeddings) does
// not document an explicit maximum request count for this endpoint; a
// figure of 250 texts per request appears in Vertex AI's (a different API
// surface) text-embeddings documentation, not confirmed for this exact
// generativelanguage.googleapis.com endpoint. Absent a confirmed limit for
// this endpoint, 100 is kept as the conservative default rather than
// guessing higher.
const maxBatchSize = 100

// Client is the embeddings dependency the documents pipeline needs. It is
// an interface — not just the concrete GeminiClient below — so the upload
// handler's pipeline and tests can substitute a fake implementation rather
// than making real network calls (no live Gemini API key is available in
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

// GeminiClient calls Gemini's batchEmbedContents API. It implements Client.
type GeminiClient struct {
	apiKey     string
	model      string
	baseURL    string
	httpClient *http.Client
}

var _ Client = (*GeminiClient)(nil)

// NewGeminiClient builds a GeminiClient targeting model against the real
// Gemini API base URL, using apiKey for auth via the x-goog-api-key header.
// If httpClient is nil, a client with a timeout generous enough for a
// synchronous pipeline stage embedding a batch of chunks from a large
// document is used.
//
// model is a required constructor parameter (not a package constant baked
// into the client), matching the convention used by
// extraction.NewGeminiClient and the shared internal/gemini.NewClient.
func NewGeminiClient(apiKey, model string, httpClient *http.Client) *GeminiClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 150 * time.Second}
	}
	return &GeminiClient{
		apiKey:     apiKey,
		model:      model,
		baseURL:    defaultBaseURL,
		httpClient: httpClient,
	}
}

// --- Gemini batchEmbedContents API wire types (request/response subset used) ---

// embedContentPart is a single content part of a batchEmbedContents
// sub-request. This backend only ever sends the text variant.
type embedContentPart struct {
	Text string `json:"text"`
}

// embedContent is the content field of a single batchEmbedContents
// sub-request.
type embedContent struct {
	Parts []embedContentPart `json:"parts"`
}

// batchEmbedRequestItem is one entry in batchEmbedContentsRequest.Requests.
// Model must be the fully-qualified "models/{model-name}" form (not the bare
// model name) and must match the model in the outer batchEmbedContents URL.
type batchEmbedRequestItem struct {
	Model   string       `json:"model"`
	Content embedContent `json:"content"`
}

type batchEmbedContentsRequest struct {
	Requests []batchEmbedRequestItem `json:"requests"`
}

type batchEmbedContentsResponse struct {
	Embeddings []struct {
		Values []float32 `json:"values"`
	} `json:"embeddings"`
	Error *struct {
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// Embed implements Client.
func (c *GeminiClient) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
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

// embedBatch sends a single batchEmbedContents request for the given inputs
// (must be <= maxBatchSize) and returns their embedding vectors.
//
// Gemini's batchEmbedContents response carries no per-item id/correlation
// field — per the API reference (https://ai.google.dev/api/embeddings),
// embeddings[] is returned "in the same order as provided in the batch
// request", so this positionally zips response embeddings to inputs. This
// is the same assumption the prior OpenAI-based client's batching already
// relied on for its own batched calls (OpenAI's response there additionally
// carried an "index" field used to defensively reorder; Gemini's does not,
// so here positional order is the only correlation mechanism available).
func (c *GeminiClient) embedBatch(ctx context.Context, inputs []string) ([][]float32, error) {
	fullyQualifiedModel := "models/" + c.model

	reqItems := make([]batchEmbedRequestItem, len(inputs))
	for i, text := range inputs {
		reqItems[i] = batchEmbedRequestItem{
			Model:   fullyQualifiedModel,
			Content: embedContent{Parts: []embedContentPart{{Text: text}}},
		}
	}
	reqBody := batchEmbedContentsRequest{Requests: reqItems}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("embeddings: encoding request body: %w", err)
	}

	url := fmt.Sprintf("%s/models/%s:batchEmbedContents", c.baseURL, c.model)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("embeddings: building request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("embeddings: calling gemini batchEmbedContents api: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("embeddings: reading gemini response body: %w", err)
	}

	var parsed batchEmbedContentsResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("embeddings: decoding gemini response (status %d): %w", resp.StatusCode, err)
	}

	if resp.StatusCode != http.StatusOK {
		msg := "unknown error"
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return nil, fmt.Errorf("embeddings: gemini api error (status %d): %s", resp.StatusCode, msg)
	}

	if len(parsed.Embeddings) != len(inputs) {
		return nil, fmt.Errorf("embeddings: gemini response returned %d embeddings for %d inputs", len(parsed.Embeddings), len(inputs))
	}

	vectors := make([][]float32, len(parsed.Embeddings))
	for i, e := range parsed.Embeddings {
		vectors[i] = e.Values
	}

	return vectors, nil
}
