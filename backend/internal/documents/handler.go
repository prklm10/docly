package documents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"backend/internal/embeddings"
	"backend/internal/extraction"
	"backend/internal/httpserver/respond"
)

const (
	// MaxUploadBytes is the hard cap on the total upload request body,
	// enforced via http.MaxBytesReader before ParseMultipartForm runs (per
	// plan: MaxBytesReader, not maxMemory alone, since maxMemory does not
	// bound disk buffering). Picked from the plan's 20-25MB range.
	MaxUploadBytes = 22 * 1024 * 1024 // 22MB

	// maxPatchFieldsBytes caps the PATCH /documents/{id}/fields request
	// body, mirroring MaxUploadBytes's use of http.MaxBytesReader above but
	// sized for a small JSON fields map rather than a file upload.
	maxPatchFieldsBytes = 1 << 20 // 1MB

	// maxMultipartMemory bounds how much of the parsed multipart form
	// ParseMultipartForm keeps in memory (vs spilling to a temp file) while
	// parsing a request already capped at MaxUploadBytes above.
	maxMultipartMemory = 10 << 20 // 10MB

	// uploadFormField is the multipart form field name the uploaded file is
	// expected under.
	uploadFormField = "file"

	// backgroundPipelineTimeout bounds the background goroutine that runs
	// runExtractionStage + runEmbeddingsStage after Upload/Retry has already
	// responded to the client (see Handler.runAsync). It is intentionally
	// generous — Gemini's documented slow-generation behavior can make either
	// stage alone take well over a minute — since the entire point of moving
	// this work off the request path is to stop treating a slow-but-genuine
	// Gemini response as a failure. 5 minutes comfortably covers both stages
	// combined even under sustained slow-generation conditions.
	backgroundPipelineTimeout = 5 * time.Minute
)

// Handler serves the documents HTTP endpoints.
type Handler struct {
	store            DocumentStore
	extractionClient extraction.Client
	embeddingsClient embeddings.Client
	chunkStore       embeddings.ChunkStore

	// runAsync executes fn in the background. Upload/Retry use it to run the
	// extraction+embeddings pipeline after the HTTP response has already been
	// written, so the caller never waits on Gemini's 50-150+ second latency.
	// Defaults (see NewHandler) to `go fn()` in production. Tests can
	// override this to run fn synchronously — so pipeline-outcome assertions
	// don't need to sleep or poll — or to run `go fn()` while also signaling
	// completion over a channel, for the one test that needs to prove the
	// async behavior itself is real (see handler_test.go).
	runAsync func(fn func())
}

// NewHandler builds a documents Handler backed by the given pool and the
// LLM field-extraction and embeddings clients. The two LLM clients are
// injected (rather than built internally) so the upload pipeline's
// orchestration lives here while the LLM calls themselves stay swappable —
// production wiring passes real extraction.GeminiClient/embeddings.GeminiClient
// implementations (see httpserver/router.go); tests pass fakes implementing
// extraction.Client/embeddings.Client. The two stores (documents and chunks)
// are built internally from pool, mirroring how DocumentStore itself is
// built internally here rather than injected.
func NewHandler(pool *pgxpool.Pool, extractionClient extraction.Client, embeddingsClient embeddings.Client) *Handler {
	return &Handler{
		store:            NewStore(pool),
		extractionClient: extractionClient,
		embeddingsClient: embeddingsClient,
		chunkStore:       embeddings.NewStore(pool),
		runAsync:         func(fn func()) { go fn() },
	}
}

// Upload handles POST /documents: a multipart file upload that is
// size-capped, type-validated, and text-extracted synchronously — all fast,
// local operations. The response (201, the just-created *Document*) is
// returned as soon as the document row exists; the handler-owned pipeline's
// remaining stages — LLM structured field extraction (U3) and chunking +
// embedding (U4) — run afterward in the background (see
// runPipelineInBackground) and are not waited on. A client that needs the
// final status must poll GET /documents/{id} or /documents/{id}/fields.
//
// The document row is always created on any code path past the initial
// request-shape validation (missing file field, oversized body, disallowed
// file type) — status=processing with raw_text on successful text
// extraction, or status=failed with error_message on text extraction failure
// — so a failure is always visible as a row, never a missing or silently
// dropped one. A row created as status=processing is exactly the one handed
// to the background pipeline.
func (h *Handler) Upload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxUploadBytes)

	if err := r.ParseMultipartForm(maxMultipartMemory); err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge,
			fmt.Errorf("documents: request body exceeds the %d byte upload cap or is malformed: %w", MaxUploadBytes, err))
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	file, header, err := r.FormFile(uploadFormField)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest,
			fmt.Errorf("documents: missing or unreadable %q form field: %w", uploadFormField, err))
		return
	}
	defer file.Close()

	ext, err := ValidateExtension(header.Filename)
	if err != nil {
		writeJSONError(w, http.StatusUnsupportedMediaType, err)
		return
	}

	data, err := io.ReadAll(file)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Errorf("documents: reading uploaded file contents: %w", err))
		return
	}

	if err := ValidateContentType(ext, data); err != nil {
		writeJSONError(w, http.StatusUnsupportedMediaType, err)
		return
	}

	ctx := r.Context()

	text, err := ExtractText(ext, data)
	if err != nil {
		doc, storeErr := h.store.CreateFailed(ctx, header.Filename, err.Error())
		if storeErr != nil {
			writeInternalError(w, fmt.Errorf("documents: creating failed document row: %w", storeErr))
			return
		}
		writeJSON(w, http.StatusCreated, doc)
		return
	}

	doc, err := h.store.CreateProcessing(ctx, header.Filename, text)
	if err != nil {
		writeInternalError(w, fmt.Errorf("documents: creating document row: %w", err))
		return
	}

	// Respond immediately with the just-created document (status=processing,
	// no fields yet) — the client must never block on Gemini's 50-150+ second
	// combined latency for the two pipeline stages below. Those stages run in
	// the background afterward (runPipelineInBackground), updating the
	// document's status/fields/error once they finish.
	writeJSON(w, http.StatusCreated, doc)

	h.runPipelineInBackground(doc)
}

// runPipelineInBackground runs the extraction+embeddings pipeline stages
// (runExtractionStage, then runEmbeddingsStage unless extraction failed) for
// doc via h.runAsync — see Handler.runAsync's doc comment — so Upload/Retry
// can respond to the client immediately after creating/claiming doc rather
// than blocking on Gemini's 50-150+ second latency for both stages combined.
//
// It deliberately does not use the HTTP request's context.Context: that
// context is canceled as soon as the handler returns and the response is
// written, which would abort an in-flight Gemini call mid-request. Instead it
// derives a fresh context.Background(), wrapped in a generous overall timeout
// (backgroundPipelineTimeout) covering both stages combined — the whole point
// of running this in the background is to stop treating a slow-but-genuine
// Gemini response as a failure.
//
// A panic anywhere in the pipeline is recovered so a single document's
// background failure can never crash the process: it is logged, and the
// document is marked status=failed with a message noting the recovered
// panic.
func (h *Handler) runPipelineInBackground(doc *Document) {
	h.runAsync(func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("documents: recovered panic in background pipeline for document %d: %v", doc.ID, r)
				recoverCtx, cancel := context.WithTimeout(context.Background(), backgroundPipelineTimeout)
				defer cancel()
				if _, err := h.store.MarkFailed(recoverCtx, doc.ID, fmt.Sprintf("documents: background pipeline panicked: %v", r)); err != nil {
					log.Printf("documents: marking document %d failed after recovered panic also failed to persist: %v", doc.ID, err)
				}
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), backgroundPipelineTimeout)
		defer cancel()

		// Pipeline stage: LLM structured field extraction (U3). On success
		// this leaves the document in status=processing (not ready — see
		// runExtractionStage); on failure it moves the document to
		// status=failed and the pipeline stops here.
		updated := h.runExtractionStage(ctx, doc)

		// Pipeline stage: chunking + embedding (U4), the handler's final
		// pipeline step. Only runs if extraction above succeeded — a failed
		// document has nothing further to do, and re-running this stage
		// against it would be pointless (it has no fresh raw_text to act on
		// that isn't already reflected in the failure).
		if updated.Status != StatusFailed {
			h.runEmbeddingsStage(ctx, updated)
		}
	})
}

// runExtractionStage invokes the LLM field-extraction client (U3) against
// doc's raw_text and persists the outcome:
//
//   - On success, the proposed fields are stored and the document is left in
//     status=processing (via DocumentStore.PersistExtractedFields) — not
//     status=ready. Per the plan's Key Technical Decisions, only the final
//     pipeline stage (U4's runEmbeddingsStage) sets status=ready, since a
//     document isn't ready for Q&A until it also has embeddings.
//   - On failure — an API/transport error or a model refusal
//     (*extraction.RefusalError) — the document is marked status=failed with
//     the error, and the pipeline stops: the embeddings stage does not run
//     for a failed document (see each call site).
//
// Shared by Upload (first pipeline run) and Retry (re-running this stage
// against a document's already-stored raw_text).
func (h *Handler) runExtractionStage(ctx context.Context, doc *Document) *Document {
	rawText := ""
	if doc.RawText != nil {
		rawText = *doc.RawText
	}

	result, err := h.extractionClient.ExtractFields(ctx, rawText)
	if err != nil {
		updated, storeErr := h.store.MarkFailed(ctx, doc.ID, err.Error())
		if storeErr != nil {
			// The extraction failure itself is the more actionable error to
			// surface to the caller than the secondary store failure, but we
			// must not return the stale pre-update doc as-is: its
			// Status is still whatever it was before this stage ran (e.g.
			// "processing"), and both Upload and Retry gate the next
			// pipeline stage purely on doc.Status != StatusFailed. Returning
			// it unchanged would let a double failure (stage failed AND the
			// DB write recording that also failed) be misread as "still
			// processing" and incorrectly let the pipeline proceed — see
			// Finding 3. forceFailed overrides Status in-memory so that can't
			// happen, independent of whether the DB write landed.
			return forceFailed(doc, err, storeErr)
		}
		return updated
	}

	updated, err := h.store.PersistExtractedFields(ctx, doc.ID, result.Fields)
	if err != nil {
		wrapped := fmt.Errorf("documents: persisting extracted fields: %w", err)
		updated2, storeErr := h.store.MarkFailed(ctx, doc.ID, wrapped.Error())
		if storeErr != nil {
			return forceFailed(doc, wrapped, storeErr)
		}
		return updated2
	}

	return updated
}

// runEmbeddingsStage invokes the embeddings pipeline (U4) against doc's
// raw_text — chunk, batch-embed, persist — and persists the outcome. This is
// the handler-owned pipeline's final stage:
//
//   - On success, status is set to StatusReady. Per the plan's Key
//     Technical Decisions, this is the only place status=ready is ever set —
//     a document is not ready for Q&A until it has both extracted fields
//     (U3) and embeddings (U4).
//   - On any failure — zero chunks produced, the batched embeddings API
//     call failing, a returned embedding having an unexpected dimension, or
//     the chunk persistence itself failing — the document is marked
//     status=failed with the error, and no partial chunk set is left behind
//     (ChunkStore.SaveChunks is all-or-nothing).
//
// Shared by Upload (first pipeline run) and Retry (re-running this stage
// after a successful extraction retry).
func (h *Handler) runEmbeddingsStage(ctx context.Context, doc *Document) *Document {
	rawText := ""
	if doc.RawText != nil {
		rawText = *doc.RawText
	}

	chunkTexts := embeddings.ChunkText(rawText)
	if len(chunkTexts) == 0 {
		return h.markEmbeddingsFailed(ctx, doc, fmt.Errorf("embeddings: chunking produced no chunks for document %d", doc.ID))
	}

	vectors, err := h.embeddingsClient.Embed(ctx, chunkTexts)
	if err != nil {
		return h.markEmbeddingsFailed(ctx, doc, fmt.Errorf("embeddings: embedding document %d chunks: %w", doc.ID, err))
	}
	if len(vectors) != len(chunkTexts) {
		return h.markEmbeddingsFailed(ctx, doc, fmt.Errorf(
			"embeddings: embedding call for document %d returned %d vectors for %d chunks", doc.ID, len(vectors), len(chunkTexts)))
	}

	chunks := make([]embeddings.Chunk, len(chunkTexts))
	for i, text := range chunkTexts {
		if len(vectors[i]) != embeddings.Dimensions {
			return h.markEmbeddingsFailed(ctx, doc, fmt.Errorf(
				"embeddings: chunk %d for document %d has embedding dimension %d, want %d",
				i, doc.ID, len(vectors[i]), embeddings.Dimensions))
		}
		chunks[i] = embeddings.Chunk{Content: text, Embedding: vectors[i]}
	}

	if err := h.chunkStore.SaveChunks(ctx, doc.ID, chunks); err != nil {
		return h.markEmbeddingsFailed(ctx, doc, fmt.Errorf("embeddings: persisting chunks for document %d: %w", doc.ID, err))
	}

	updated, err := h.store.MarkReady(ctx, doc.ID)
	if err != nil {
		return h.markEmbeddingsFailed(ctx, doc, fmt.Errorf("embeddings: marking document %d ready: %w", doc.ID, err))
	}

	return updated
}

// markEmbeddingsFailed marks doc status=failed with err's message. If the
// store update itself also fails, it returns a forceFailed copy of doc
// (Status overridden to StatusFailed in-memory) rather than the stale
// pre-update doc — mirroring runExtractionStage's equivalent fallback; see
// its comment and forceFailed's doc comment for why (Finding 3).
func (h *Handler) markEmbeddingsFailed(ctx context.Context, doc *Document, err error) *Document {
	updated, storeErr := h.store.MarkFailed(ctx, doc.ID, err.Error())
	if storeErr != nil {
		return forceFailed(doc, err, storeErr)
	}
	return updated
}

// forceFailed returns a shallow copy of doc with Status overridden to
// StatusFailed and ErrorMessage set to describe both stageErr (the pipeline
// stage failure that triggered the MarkFailed call) and persistErr (the
// secondary failure of that MarkFailed DB write itself).
//
// It exists for exactly one situation (Finding 3): a pipeline stage fails,
// and the subsequent store.MarkFailed call meant to record that failure
// *also* fails. Without this, the caller would fall back to returning doc
// unmodified — still showing whatever Status it had before the stage ran
// (e.g. "processing") — and Upload/Retry gate the next pipeline stage (and
// the client-visible response) purely on doc.Status != StatusFailed. A
// silently-stale doc would therefore let a double failure be misread as
// "still processing" and either incorrectly advance the pipeline or report
// a misleading status to the caller. Forcing Status here makes the failure
// visible in-memory regardless of whether the DB write actually landed —
// the persistErr text is preserved in ErrorMessage so the underlying
// persistence problem isn't lost, even though it isn't durably stored.
func forceFailed(doc *Document, stageErr, persistErr error) *Document {
	cp := *doc
	cp.Status = StatusFailed
	msg := fmt.Sprintf(
		"%s (additionally, persisting this failure to the database also failed: %s)",
		stageErr.Error(), persistErr.Error())
	cp.ErrorMessage = &msg
	return &cp
}

// documentListResponse is the response body for GET /documents.
type documentListResponse struct {
	Documents []*Document `json:"documents"`
}

// List handles GET /documents: returns every document with its current
// structured fields (JSONB) and status, optionally filtered/sorted per the
// ?field=, ?value=, and ?sort= query params — see ParseListParams (list.go)
// for the full scheme. A document with status=failed is never excluded from
// the result: its error_message stays visible, so a failure is always
// visible as a row, never silently dropped from the list.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	params, err := ParseListParams(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}

	docs, err := h.store.ListDocuments(r.Context(), params)
	if err != nil {
		writeInternalError(w, fmt.Errorf("documents: listing documents: %w", err))
		return
	}

	writeJSON(w, http.StatusOK, documentListResponse{Documents: docs})
}

// fieldsResponse is the response body for GET /documents/{id}/fields.
type fieldsResponse struct {
	DocumentID   int64             `json:"document_id"`
	Status       string            `json:"status"`
	ErrorMessage *string           `json:"error_message,omitempty"`
	Fields       map[string]string `json:"fields"`
}

// GetFields handles GET /documents/{id}/fields: returns the document's
// current fields (the LLM's proposal, or any user correction that has since
// overwritten it via PatchFields) along with its status.
func (h *Handler) GetFields(w http.ResponseWriter, r *http.Request) {
	id, err := parseDocumentID(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}

	doc, err := h.store.GetByID(r.Context(), id)
	if err != nil {
		writeDocumentLookupError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, fieldsResponse{
		DocumentID:   doc.ID,
		Status:       doc.Status,
		ErrorMessage: doc.ErrorMessage,
		Fields:       doc.Fields,
	})
}

// patchFieldsRequest is the request body for PATCH /documents/{id}/fields.
type patchFieldsRequest struct {
	Fields map[string]string `json:"fields"`
}

// PatchFields handles PATCH /documents/{id}/fields: overwrites the
// document's JSONB fields column with user-corrected values. This does not
// change the document's status — it is the value read everywhere downstream
// (table, filters, Q&A context) once set, per origin R6.
//
// The response is the same fieldsResponse shape GetFields returns (not the
// raw *Document) — the frontend's updateDocumentFields/Review.tsx read
// data.document_id from it (there is no top-level "id" in this shape), so
// returning the raw Document here previously left that field undefined.
func (h *Handler) PatchFields(w http.ResponseWriter, r *http.Request) {
	id, err := parseDocumentID(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxPatchFieldsBytes)

	var body patchFieldsRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Errorf("documents: decoding request body: %w", err))
		return
	}
	if body.Fields == nil {
		body.Fields = map[string]string{}
	}

	doc, err := h.store.SetFields(r.Context(), id, body.Fields)
	if err != nil {
		writeDocumentLookupError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, fieldsResponse{
		DocumentID:   doc.ID,
		Status:       doc.Status,
		ErrorMessage: doc.ErrorMessage,
		Fields:       doc.Fields,
	})
}

// Retry handles POST /documents/{id}/retry: re-runs the handler-owned
// pipeline — field extraction (U3), then chunking/embedding (U4) — against
// the document's already-stored raw_text, without requiring the user to
// re-upload the file. As with Upload, the response (200, the just-claimed
// *Document*, status=processing) is returned as soon as the document is
// atomically claimed; the pipeline stages run afterward in the background
// (runPipelineInBackground) and are not waited on. status=ready is only
// reached once both stages succeed; the embeddings stage does not run if
// extraction fails on this retry.
//
// Allowed only for documents currently in status=failed, claimed atomically
// via DocumentStore.ClaimForRetry (a conditional UPDATE ... WHERE status =
// 'failed') before the pipeline runs — see Finding 2. This closes a race
// where two concurrent retry calls on the same document both passed a plain
// status check and both ran the full pipeline (doubling LLM calls, and
// racing the final status/chunk writes): now at most one concurrent caller
// ever observes its claim succeed, and every other one is rejected with 409
// without running any part of the pipeline.
//
// One behavior change from before: a document stuck in status=processing
// (e.g. after a handler crash mid-pipeline, with no live retry in flight)
// is no longer retryable through this endpoint. Once processing is a
// claimable target state as well as failed, a second concurrent claim
// attempt can no longer be told apart from the first — status=processing
// stays true for both, so the very race this fix closes would reopen for
// that case. Recovering a genuinely stuck (crashed, not concurrently
// claimed) processing document safely would need a lease/heartbeat concept
// this fix does not add, and is out of scope here.
func (h *Handler) Retry(w http.ResponseWriter, r *http.Request) {
	id, err := parseDocumentID(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}

	ctx := r.Context()

	// Read first, purely to give a clear 404/422 for a nonexistent document
	// or one with no raw_text to retry from — checked before the atomic
	// claim below so a retry that can't possibly succeed never flips the
	// document's status to processing in the first place. raw_text is
	// immutable once a document row exists, so this read being separate from
	// the claim introduces no meaningful race.
	existing, err := h.store.GetByID(ctx, id)
	if err != nil {
		writeDocumentLookupError(w, err)
		return
	}

	if existing.RawText == nil || strings.TrimSpace(*existing.RawText) == "" {
		writeJSONError(w, http.StatusUnprocessableEntity,
			fmt.Errorf("documents: document %d has no extracted text to retry field extraction from", id))
		return
	}

	doc, err := h.store.ClaimForRetry(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotRetryable) {
			writeJSONError(w, http.StatusConflict, fmt.Errorf(
				"documents: only a failed document can be retried (document %d has status %q — already ready, or already claimed by another in-flight retry)",
				id, doc.Status))
			return
		}
		writeDocumentLookupError(w, err)
		return
	}

	// Respond immediately with the claimed document (status=processing) — see
	// Upload's identical rationale above. The pipeline stages run in the
	// background afterward via runPipelineInBackground.
	writeJSON(w, http.StatusOK, doc)

	h.runPipelineInBackground(doc)
}

// parseDocumentID extracts and parses the {id} chi URL param shared by the
// per-document endpoints.
func parseDocumentID(r *http.Request) (int64, error) {
	idParam := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idParam, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("documents: invalid document id %q: %w", idParam, err)
	}
	return id, nil
}

// writeDocumentLookupError maps a DocumentStore lookup error to the
// appropriate HTTP status: 404 for ErrNotFound, 500 for anything else.
func writeDocumentLookupError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, err)
		return
	}
	writeInternalError(w, fmt.Errorf("documents: document lookup: %w", err))
}

// writeInternalError logs err's full detail server-side and writes a
// generic, non-leaking 500 response body to the client (Finding 3). A 5xx
// here can carry raw internal detail — DB driver errors, wrapped Gemini API
// error bodies, etc. — that must never reach an anonymous caller verbatim,
// unlike a 4xx, which is a safe, caller-facing validation message (e.g. "bad
// file type") by construction. Every StatusInternalServerError response in
// this handler goes through this helper rather than writeJSONError directly;
// 4xx call sites are unaffected and keep calling writeJSONError with their
// specific message as before.
func writeInternalError(w http.ResponseWriter, err error) {
	log.Printf("documents: internal error: %v", err)
	writeJSONError(w, http.StatusInternalServerError, errInternalServerError)
}

// errInternalServerError is the generic message returned to the client for
// every 5xx response (see writeInternalError) — deliberately free of any
// request-specific detail.
var errInternalServerError = errors.New("internal server error")

// writeJSON, writeJSONError, and errorResponse delegate to the shared
// httpserver/respond package (see its doc comment for why documents imports
// a subpackage of httpserver rather than httpserver itself) instead of each
// defining their own byte-for-byte identical copy, as this package and qa
// previously did.
var (
	writeJSON      = respond.WriteJSON
	writeJSONError = respond.WriteJSONError
)

type errorResponse = respond.ErrorResponse
