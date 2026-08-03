package documents

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStore is an in-memory DocumentStore used so handler tests can run
// without a live Postgres instance (none is available in this sandbox — see
// internal/db/pool_test.go for the equivalent live-DB-gated pattern used
// where a real connection is unavoidable). It also records which method was
// called and how many times, so tests can assert a row was (or was not)
// created.
type fakeStore struct {
	mu              sync.Mutex
	nextID          int64
	docs            []*Document
	processingCalls int
	failedCalls     int
}

func (f *fakeStore) CreateProcessing(_ context.Context, filename, rawText string) (*Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.processingCalls++
	doc := &Document{
		ID:        f.nextID,
		Filename:  filename,
		Status:    StatusProcessing,
		RawText:   &rawText,
		CreatedAt: time.Now(),
	}
	f.docs = append(f.docs, doc)
	return doc, nil
}

func (f *fakeStore) CreateFailed(_ context.Context, filename, errMsg string) (*Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.failedCalls++
	doc := &Document{
		ID:           f.nextID,
		Filename:     filename,
		Status:       StatusFailed,
		ErrorMessage: &errMsg,
		CreatedAt:    time.Now(),
	}
	f.docs = append(f.docs, doc)
	return doc, nil
}

var _ DocumentStore = (*fakeStore)(nil)

// buildMultipartRequest builds a POST /documents multipart request with a
// single file field containing content, under filename.
func buildMultipartRequest(t *testing.T, filename string, content []byte) *http.Request {
	t.Helper()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile(uploadFormField, filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("writing multipart content: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("closing multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/documents", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// multipartOverhead returns the number of body bytes a multipart request
// for uploadFormField/filename adds beyond the raw file content itself —
// used to construct requests whose total body size lands exactly on (or one
// byte past) MaxUploadBytes.
func multipartOverhead(t *testing.T, filename string) int {
	t.Helper()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile(uploadFormField, filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_ = part
	if err := mw.Close(); err != nil {
		t.Fatalf("closing multipart writer: %v", err)
	}
	return buf.Len()
}

func decodeDocument(t *testing.T, rec *httptest.ResponseRecorder) *Document {
	t.Helper()
	var doc Document
	if err := json.NewDecoder(rec.Body).Decode(&doc); err != nil {
		t.Fatalf("decoding response body: %v (body: %s)", err, rec.Body.String())
	}
	return &doc
}

// TestUpload_PDF_HappyPath covers: valid PDF upload -> text extracted,
// document row created with extracted raw_text.
func TestUpload_PDF_HappyPath(t *testing.T) {
	data, err := os.ReadFile("testdata/sample.pdf")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}

	store := &fakeStore{}
	h := &Handler{store: store}

	req := buildMultipartRequest(t, "sample.pdf", data)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("Status = %q, want %q", doc.Status, StatusProcessing)
	}
	if doc.RawText == nil || strings.TrimSpace(*doc.RawText) == "" {
		t.Errorf("RawText is empty, want extracted PDF text")
	}
	if store.processingCalls != 1 || store.failedCalls != 0 {
		t.Errorf("store calls: processing=%d failed=%d, want processing=1 failed=0", store.processingCalls, store.failedCalls)
	}
}

// TestUpload_DOCX_HappyPath covers: valid DOCX upload extracts correctly.
func TestUpload_DOCX_HappyPath(t *testing.T) {
	data, err := os.ReadFile("testdata/sample.docx")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}

	store := &fakeStore{}
	h := &Handler{store: store}

	req := buildMultipartRequest(t, "sample.docx", data)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("Status = %q, want %q", doc.Status, StatusProcessing)
	}
	if doc.RawText == nil || !strings.Contains(*doc.RawText, "Lorem ipsum") {
		t.Errorf("RawText = %v, want it to contain %q", doc.RawText, "Lorem ipsum")
	}
}

// TestUpload_TXT_HappyPath covers: valid TXT upload extracts correctly.
func TestUpload_TXT_HappyPath(t *testing.T) {
	content := []byte("Invoice #123\nAmount due: $42.00\n")

	store := &fakeStore{}
	h := &Handler{store: store}

	req := buildMultipartRequest(t, "invoice.txt", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("Status = %q, want %q", doc.Status, StatusProcessing)
	}
	if doc.RawText == nil || *doc.RawText != string(content) {
		t.Errorf("RawText = %v, want %q", doc.RawText, string(content))
	}
}

// TestUpload_SizeCap_ExactlyAtCapSucceeds covers the edge case: a file whose
// total request body lands exactly on MaxUploadBytes must succeed.
func TestUpload_SizeCap_ExactlyAtCapSucceeds(t *testing.T) {
	const filename = "big.txt"
	overhead := multipartOverhead(t, filename)
	if overhead >= MaxUploadBytes {
		t.Fatalf("multipart overhead (%d) unexpectedly exceeds MaxUploadBytes (%d)", overhead, MaxUploadBytes)
	}

	content := bytes.Repeat([]byte("a"), MaxUploadBytes-overhead)

	store := &fakeStore{}
	h := &Handler{store: store}

	req := buildMultipartRequest(t, filename, content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d for a body exactly at the size cap (body: %.200s)", rec.Code, http.StatusCreated, rec.Body.String())
	}
	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("Status = %q, want %q", doc.Status, StatusProcessing)
	}
}

// TestUpload_SizeCap_OverCapRejected covers the edge case: a file one byte
// over MaxUploadBytes must be rejected with a clear error, and no document
// row created — MaxBytesReader stops the body before ParseMultipartForm can
// finish parsing it.
func TestUpload_SizeCap_OverCapRejected(t *testing.T) {
	const filename = "toobig.txt"
	overhead := multipartOverhead(t, filename)
	content := bytes.Repeat([]byte("a"), MaxUploadBytes-overhead+1)

	store := &fakeStore{}
	h := &Handler{store: store}

	req := buildMultipartRequest(t, filename, content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code == http.StatusCreated {
		t.Fatalf("status = %d, want a client error for a body over the size cap", rec.Code)
	}
	if store.processingCalls != 0 || store.failedCalls != 0 {
		t.Errorf("store calls: processing=%d failed=%d, want no document row created for an over-cap request", store.processingCalls, store.failedCalls)
	}

	var errResp errorResponse
	if err := json.NewDecoder(rec.Body).Decode(&errResp); err != nil {
		t.Fatalf("decoding error response: %v", err)
	}
	if errResp.Error == "" {
		t.Error("expected a non-empty error message for an over-cap upload")
	}
}

// TestUpload_CorruptedPDF_CreatesFailedRow covers the AE1 error path: a
// corrupted/unreadable PDF must still produce a document row, with
// status=failed and a visible error message — never a blank/missing row.
func TestUpload_CorruptedPDF_CreatesFailedRow(t *testing.T) {
	corrupted := []byte("%PDF-1.4\nthis is not a valid pdf body, just garbage\n%%EOF")

	store := &fakeStore{}
	h := &Handler{store: store}

	req := buildMultipartRequest(t, "corrupted.pdf", corrupted)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (a document row is still created on extraction failure; body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusFailed {
		t.Errorf("Status = %q, want %q", doc.Status, StatusFailed)
	}
	if doc.ErrorMessage == nil || strings.TrimSpace(*doc.ErrorMessage) == "" {
		t.Error("ErrorMessage is empty, want a visible extraction error message")
	}
	if doc.RawText != nil {
		t.Errorf("RawText = %v, want nil for a failed extraction", doc.RawText)
	}
	if store.failedCalls != 1 || store.processingCalls != 0 {
		t.Errorf("store calls: processing=%d failed=%d, want processing=0 failed=1", store.processingCalls, store.failedCalls)
	}
}

// TestUpload_DisallowedFileType_RejectedBeforeExtraction covers the error
// path: a disallowed file type (e.g. .exe) is rejected before extraction is
// attempted, and no document row is created either way.
func TestUpload_DisallowedFileType_RejectedBeforeExtraction(t *testing.T) {
	content := []byte("MZ\x90\x00\x03\x00\x00\x00\x04\x00\x00\x00\xff\xff\x00\x00fake exe content")

	store := &fakeStore{}
	h := &Handler{store: store}

	req := buildMultipartRequest(t, "malware.exe", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusUnsupportedMediaType, rec.Body.String())
	}
	if store.processingCalls != 0 || store.failedCalls != 0 {
		t.Errorf("store calls: processing=%d failed=%d, want no document row created for a disallowed file type", store.processingCalls, store.failedCalls)
	}
}

// TestUpload_MissingFileField covers the request-shape error path: a
// multipart request missing the expected "file" field is rejected cleanly.
func TestUpload_MissingFileField(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("not_the_file_field", "irrelevant")
	if err := mw.Close(); err != nil {
		t.Fatalf("closing multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/documents", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	store := &fakeStore{}
	h := &Handler{store: store}

	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if store.processingCalls != 0 || store.failedCalls != 0 {
		t.Errorf("store calls: processing=%d failed=%d, want no document row created", store.processingCalls, store.failedCalls)
	}
}
