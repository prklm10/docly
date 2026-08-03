package documents

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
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
	store DocumentStore
}

// NewHandler builds a documents Handler backed by the given pool.
func NewHandler(pool *pgxpool.Pool) *Handler {
	return &Handler{store: NewStore(pool)}
}

// Upload handles POST /documents: a multipart file upload that is
// size-capped, type-validated, and text-extracted synchronously.
//
// The document row is always created on any code path past the initial
// request-shape validation (missing file field, oversized body, disallowed
// file type) — status=processing with raw_text on successful extraction, or
// status=failed with error_message on extraction failure — so a failure is
// always visible as a row, never a missing or silently dropped one.
//
// This handler intentionally stops at persisting raw_text with
// status=processing: LLM field extraction (U3) and chunking/embedding (U4)
// are later pipeline stages, out of scope here.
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

	writeJSON(w, http.StatusCreated, doc)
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
