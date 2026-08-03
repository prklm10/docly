package documents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"backend/internal/extraction"
)

const (
	// MaxUploadBytes is the hard cap on the total upload request body,
	// enforced via http.MaxBytesReader before ParseMultipartForm runs (per
	// plan: MaxBytesReader, not maxMemory alone, since maxMemory does not
	// bound disk buffering). Picked from the plan's 20-25MB range.
	MaxUploadBytes = 22 * 1024 * 1024 // 22MB

	// maxMultipartMemory bounds how much of the parsed multipart form
	// ParseMultipartForm keeps in memory (vs spilling to a temp file) while
	// parsing a request already capped at MaxUploadBytes above.
	maxMultipartMemory = 10 << 20 // 10MB

	// uploadFormField is the multipart form field name the uploaded file is
	// expected under.
	uploadFormField = "file"
)

// Handler serves the documents HTTP endpoints.
type Handler struct {
	store            DocumentStore
	extractionClient extraction.Client
}

// NewHandler builds a documents Handler backed by the given pool and LLM
// field-extraction client. extractionClient is injected (rather than built
// internally) so the upload pipeline's orchestration lives here while the
// LLM call itself stays swappable — production wiring passes a real
// extraction.OpenAIClient (see httpserver/router.go); tests pass a fake
// implementing extraction.Client.
func NewHandler(pool *pgxpool.Pool, extractionClient extraction.Client) *Handler {
	return &Handler{store: NewStore(pool), extractionClient: extractionClient}
}

// Upload handles POST /documents: a multipart file upload that is
// size-capped, type-validated, and text-extracted synchronously, followed by
// the handler-owned pipeline's next stage — LLM structured field extraction
// (U3, see runExtractionStage) — before the response is returned.
//
// The document row is always created on any code path past the initial
// request-shape validation (missing file field, oversized body, disallowed
// file type) — status=processing with raw_text on successful extraction, or
// status=failed with error_message on extraction failure — so a failure is
// always visible as a row, never a missing or silently dropped one.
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
			writeJSONError(w, http.StatusInternalServerError, storeErr)
			return
		}
		writeJSON(w, http.StatusCreated, doc)
		return
	}

	doc, err := h.store.CreateProcessing(ctx, header.Filename, text)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Errorf("documents: creating document row: %w", err))
		return
	}

	// Pipeline stage: LLM structured field extraction (U3). On success this
	// leaves the document in status=processing (not ready — see
	// runExtractionStage); on failure it moves the document to
	// status=failed and the pipeline stops here.
	doc = h.runExtractionStage(ctx, doc)

	// TODO(U4): this is the handler's pipeline continuation point. Once the
	// embeddings/chunking package (internal/embeddings) exists: if
	// doc.Status == StatusProcessing here (i.e. field extraction above
	// succeeded), chunk doc's raw_text, call the embeddings client, and
	// persist the resulting chunks. Only after that stage ALSO succeeds
	// should the document's status be set to StatusReady — per the plan's
	// Key Technical Decisions, neither this stage nor U3 sets status=ready
	// on its own, since a document isn't truly ready for Q&A until it has
	// embeddings too. If the embedding stage fails, mark status=failed here
	// instead (mirroring runExtractionStage's failure handling below) and
	// stop, without touching status=ready.

	writeJSON(w, http.StatusCreated, doc)
}

// runExtractionStage invokes the LLM field-extraction client (U3) against
// doc's raw_text and persists the outcome:
//
//   - On success, the proposed fields are stored and the document is left in
//     status=processing (via DocumentStore.PersistExtractedFields) — not
//     status=ready. Per the plan's Key Technical Decisions, only the final
//     pipeline stage (U4, not yet implemented) sets status=ready, since a
//     document isn't ready for Q&A until it also has embeddings.
//   - On failure — an API/transport error or a model refusal
//     (*extraction.RefusalError) — the document is marked status=failed with
//     the error, and the pipeline stops: nothing after this call runs for a
//     failed document (see the TODO(U4) note at each call site).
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
			// surface to the caller; the store failure is a secondary
			// concern we can't recover from here, so fall back to the
			// pre-update doc rather than losing the extraction error.
			return doc
		}
		return updated
	}

	updated, err := h.store.PersistExtractedFields(ctx, doc.ID, result.Fields)
	if err != nil {
		wrapped := fmt.Errorf("documents: persisting extracted fields: %w", err)
		updated2, storeErr := h.store.MarkFailed(ctx, doc.ID, wrapped.Error())
		if storeErr != nil {
			return doc
		}
		return updated2
	}

	return updated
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
func (h *Handler) PatchFields(w http.ResponseWriter, r *http.Request) {
	id, err := parseDocumentID(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}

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

	writeJSON(w, http.StatusOK, doc)
}

// Retry handles POST /documents/{id}/retry: re-invokes the LLM field
// extraction stage against the document's already-stored raw_text, without
// requiring the user to re-upload the file. Allowed for documents in
// status=failed, or a stuck status=processing (e.g. after a handler crash
// mid-pipeline) — both are recoverable, not dead ends, per the plan's Key
// Technical Decisions.
//
// TODO(U4): once the embeddings/chunking package exists, retry should also
// re-invoke that stage after a successful extraction retry (and only then
// set status=ready), mirroring the Upload pipeline's TODO(U4) above.
func (h *Handler) Retry(w http.ResponseWriter, r *http.Request) {
	id, err := parseDocumentID(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}

	ctx := r.Context()

	doc, err := h.store.GetByID(ctx, id)
	if err != nil {
		writeDocumentLookupError(w, err)
		return
	}

	if doc.Status != StatusFailed && doc.Status != StatusProcessing {
		writeJSONError(w, http.StatusConflict,
			fmt.Errorf("documents: only failed or processing documents can be retried (document %d has status %q)", doc.ID, doc.Status))
		return
	}

	if doc.RawText == nil || strings.TrimSpace(*doc.RawText) == "" {
		writeJSONError(w, http.StatusUnprocessableEntity,
			fmt.Errorf("documents: document %d has no extracted text to retry field extraction from", doc.ID))
		return
	}

	doc = h.runExtractionStage(ctx, doc)

	writeJSON(w, http.StatusOK, doc)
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
	writeJSONError(w, http.StatusInternalServerError, err)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type errorResponse struct {
	Error string `json:"error"`
}

func writeJSONError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, errorResponse{Error: err.Error()})
}
