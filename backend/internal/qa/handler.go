package qa

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"

	"backend/internal/embeddings"
	"backend/internal/httpserver/respond"
)

// maxQueryBodyBytes caps the POST /query request body, mirroring
// documents.MaxUploadBytes's use of http.MaxBytesReader but sized for a
// small JSON question string rather than a file upload.
const maxQueryBodyBytes = 1 << 20 // 1MB

// noRelevantDocumentsMessage is the explicit "no relevant documents found"
// answer text (R12/AE2), returned identically for all three no-match paths:
// the retrieval-stage zero-rows short-circuit, the retrieval-stage
// distance-threshold rejection, and the synthesis-stage grounding-check
// rejection — callers/tests distinguish which path fired via which
// downstream client (if any) was invoked, not via different response text.
const noRelevantDocumentsMessage = "No relevant documents found for this question."

// Handler serves the Q&A HTTP endpoint (POST /query).
type Handler struct {
	embeddingsClient embeddings.Client
	chunkStore       embeddings.ChunkStore
	llmClient        LLMClient
	topK             int
}

// NewHandler builds a Handler backed by the given embeddings client, chunk
// store, and LLM client. All three are injected interfaces — not concrete
// Gemini/pgx types — so production wiring (httpserver/router.go) passes real
// implementations while tests pass fakes, mirroring documents.NewHandler's
// pattern (see documents/handler.go).
func NewHandler(embeddingsClient embeddings.Client, chunkStore embeddings.ChunkStore, llmClient LLMClient) *Handler {
	return &Handler{
		embeddingsClient: embeddingsClient,
		chunkStore:       chunkStore,
		llmClient:        llmClient,
		topK:             DefaultTopK,
	}
}

// queryRequest is the request body for POST /query.
type queryRequest struct {
	Question string `json:"question"`
}

// queryResponse is the response body for POST /query. Found distinguishes a
// real answer from the explicit no-match response — the frontend (U9) is
// expected to render these as distinct states rather than inferring
// "no match" from an empty Citations list or empty-looking Answer text.
type queryResponse struct {
	Answer    string  `json:"answer"`
	Found     bool    `json:"found"`
	Citations []int64 `json:"citations,omitempty"`
}

// Query handles POST /query {question}: embeds the question, retrieves the
// closest chunks (Retrieve, retrieve.go), and — only if both the
// distance-threshold check and the LLM grounding check pass (CheckGrounding,
// synthesize.go) — synthesizes an answer (SynthesizeAnswer, synthesize.go)
// citing the contributing documents. Any no-match outcome along the way
// (empty corpus, above-threshold, or ungrounded) returns the same explicit
// "no relevant documents found" response rather than a fabricated answer.
func (h *Handler) Query(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxQueryBodyBytes)

	var body queryRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Errorf("qa: decoding request body: %w", err))
		return
	}
	if strings.TrimSpace(body.Question) == "" {
		writeJSONError(w, http.StatusBadRequest, fmt.Errorf("qa: question must not be empty"))
		return
	}

	ctx := r.Context()

	// Retrieval stage (retrieve.go): embed the question, similarity search,
	// zero-rows short-circuit, distance-threshold check. Neither the
	// grounding-check nor synthesis LLM call happens unless this returns a
	// usable candidate set — this is what makes the zero-rows and
	// above-threshold paths true short-circuits, not just early-return text.
	result, noMatchReason, err := Retrieve(ctx, h.embeddingsClient, h.chunkStore, body.Question, h.topK)
	if err != nil {
		writeInternalError(w, fmt.Errorf("qa: retrieval: %w", err))
		return
	}
	if noMatchReason != noMatchNone {
		writeJSON(w, http.StatusOK, noMatchResponse())
		return
	}

	chunkTexts := make([]string, len(result.Chunks))
	for i, c := range result.Chunks {
		chunkTexts[i] = c.Content
	}

	// Grounding check (synthesize.go): the secondary defense against a
	// distance threshold that passed by coincidence at small-corpus scale
	// (see the plan's Key Technical Decisions). Its verdict is authoritative
	// — a "not grounded" result returns the no-match response even though
	// retrieval already succeeded, and synthesis is never called in that
	// case.
	grounding, err := h.llmClient.CheckGrounding(ctx, body.Question, chunkTexts)
	if err != nil {
		writeInternalError(w, fmt.Errorf("qa: grounding check: %w", err))
		return
	}
	if grounding == nil || !grounding.Grounded {
		writeJSON(w, http.StatusOK, noMatchResponse())
		return
	}

	answer, err := h.llmClient.SynthesizeAnswer(ctx, body.Question, chunkTexts)
	if err != nil {
		writeInternalError(w, fmt.Errorf("qa: synthesizing answer: %w", err))
		return
	}

	writeJSON(w, http.StatusOK, queryResponse{
		Answer:    answer,
		Found:     true,
		Citations: citationDocumentIDs(result.Chunks),
	})
}

// citationDocumentIDs returns the distinct document IDs the retrieved chunks
// belong to (R11), deduplicated and sorted ascending for a stable response
// ordering — a question answerable from multiple chunks of the same
// document must cite that document once, not once per chunk.
func citationDocumentIDs(chunks []embeddings.SimilarChunk) []int64 {
	seen := make(map[int64]bool, len(chunks))
	ids := make([]int64, 0, len(chunks))
	for _, c := range chunks {
		if seen[c.DocumentID] {
			continue
		}
		seen[c.DocumentID] = true
		ids = append(ids, c.DocumentID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// noMatchResponse builds the explicit "no relevant documents found" response
// shared by every no-match path (see noRelevantDocumentsMessage).
func noMatchResponse() queryResponse {
	return queryResponse{Answer: noRelevantDocumentsMessage, Found: false}
}

// writeInternalError logs err's full detail server-side and writes a
// generic, non-leaking 500 response body to the client (Finding 3) —
// mirroring documents.writeInternalError. A 5xx here can carry raw
// retrieval/store errors or wrapped Gemini API error bodies (grounding
// check, synthesis), which must never reach an anonymous caller verbatim,
// unlike a 4xx (e.g. the empty-question validation above), which is a safe,
// caller-facing message by construction. Every StatusInternalServerError
// response in this handler goes through this helper.
func writeInternalError(w http.ResponseWriter, err error) {
	log.Printf("qa: internal error: %v", err)
	writeJSONError(w, http.StatusInternalServerError, errInternalServerError)
}

// errInternalServerError is the generic message returned to the client for
// every 5xx response (see writeInternalError) — deliberately free of any
// request-specific detail.
var errInternalServerError = errors.New("internal server error")

// writeJSON and writeJSONError delegate to the shared httpserver/respond
// package (see its doc comment for why qa imports a subpackage of
// httpserver rather than httpserver itself) instead of defining their own
// byte-for-byte identical copy, as this package and documents previously
// did.
var (
	writeJSON      = respond.WriteJSON
	writeJSONError = respond.WriteJSONError
)
