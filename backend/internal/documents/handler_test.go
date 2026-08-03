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

	"github.com/go-chi/chi/v5"

	"backend/internal/extraction"
)

// fakeStore is an in-memory DocumentStore used so handler tests can run
// without a live Postgres instance (none is available in this sandbox — see
// internal/db/pool_test.go for the equivalent live-DB-gated pattern used
// where a real connection is unavoidable). It also records which method was
// called and how many times, so tests can assert a row was (or was not)
// created/updated.
type fakeStore struct {
	mu              sync.Mutex
	nextID          int64
	docs            []*Document
	processingCalls int
	failedCalls     int

	getByIDCalls       int
	persistFieldsCalls int
	markFailedCalls    int
	setFieldsCalls     int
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
		Fields:    map[string]string{},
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
		Fields:       map[string]string{},
		CreatedAt:    time.Now(),
	}
	f.docs = append(f.docs, doc)
	return doc, nil
}

func (f *fakeStore) findByIDLocked(id int64) *Document {
	for _, d := range f.docs {
		if d.ID == id {
			return d
		}
	}
	return nil
}

func (f *fakeStore) GetByID(_ context.Context, id int64) (*Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getByIDCalls++
	doc := f.findByIDLocked(id)
	if doc == nil {
		return nil, ErrNotFound
	}
	cp := *doc
	return &cp, nil
}

func (f *fakeStore) PersistExtractedFields(_ context.Context, id int64, fields map[string]string) (*Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.persistFieldsCalls++
	doc := f.findByIDLocked(id)
	if doc == nil {
		return nil, ErrNotFound
	}
	doc.Fields = fields
	doc.Status = StatusProcessing
	doc.ErrorMessage = nil
	cp := *doc
	return &cp, nil
}

func (f *fakeStore) MarkFailed(_ context.Context, id int64, errMsg string) (*Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.markFailedCalls++
	doc := f.findByIDLocked(id)
	if doc == nil {
		return nil, ErrNotFound
	}
	doc.Status = StatusFailed
	doc.ErrorMessage = &errMsg
	cp := *doc
	return &cp, nil
}

func (f *fakeStore) SetFields(_ context.Context, id int64, fields map[string]string) (*Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setFieldsCalls++
	doc := f.findByIDLocked(id)
	if doc == nil {
		return nil, ErrNotFound
	}
	doc.Fields = fields
	cp := *doc
	return &cp, nil
}

var _ DocumentStore = (*fakeStore)(nil)

// fakeExtractionClient is an in-memory extraction.Client used so handler
// tests can run without a live OpenAI API key (none is available in this
// sandbox). It returns a canned result or error, and records how many times
// it was invoked.
type fakeExtractionClient struct {
	mu     sync.Mutex
	calls  int
	result *extraction.Result
	err    error
}

func (f *fakeExtractionClient) ExtractFields(_ context.Context, _ string) (*extraction.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.result, nil
}

var _ extraction.Client = (*fakeExtractionClient)(nil)

// succeedingExtractionClient returns a fakeExtractionClient that always
// succeeds with a small, plausible set of extracted fields — used by tests
// that only care about the upload/extraction flow reaching completion, not
// about the specific field values.
func succeedingExtractionClient() *fakeExtractionClient {
	return &fakeExtractionClient{
		result: &extraction.Result{Fields: map[string]string{"detected_field": "detected_value"}},
	}
}

// requestWithIDParam builds an httptest.Request with the chi {id} URL
// param pre-populated, for testing per-document handlers (GetFields,
// PatchFields, Retry) directly without a live chi.Mux/router.
func requestWithIDParam(t *testing.T, method, path, id string, body []byte) *http.Request {
	t.Helper()
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, path, bytes.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", id)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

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
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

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
	// U3 happy path: the LLM field extraction stage's proposed fields must
	// be persisted, and the document must remain status=processing (not
	// ready — U4's embedding stage doesn't exist yet, see the plan's Key
	// Technical Decisions).
	if doc.Fields["detected_field"] != "detected_value" {
		t.Errorf("Fields = %v, want it to contain the extraction client's proposed field", doc.Fields)
	}
	if store.persistFieldsCalls != 1 {
		t.Errorf("persistFieldsCalls = %d, want 1", store.persistFieldsCalls)
	}
}

// TestUpload_DOCX_HappyPath covers: valid DOCX upload extracts correctly.
func TestUpload_DOCX_HappyPath(t *testing.T) {
	data, err := os.ReadFile("testdata/sample.docx")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}

	store := &fakeStore{}
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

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
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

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
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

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
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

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
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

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
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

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
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if store.processingCalls != 0 || store.failedCalls != 0 {
		t.Errorf("store calls: processing=%d failed=%d, want no document row created", store.processingCalls, store.failedCalls)
	}
}

// --- U3: LLM structured field extraction + review/edit API ---

// TestUpload_ExtractionError_MarksDocumentFailed covers the error path: the
// LLM call fails (or refuses) -> the document ends up status=failed with the
// error stored and returned to the client, and the pipeline stops (no fields
// are persisted).
func TestUpload_ExtractionError_MarksDocumentFailed(t *testing.T) {
	content := []byte("Invoice #123\nAmount due: $42.00\n")

	store := &fakeStore{}
	h := &Handler{
		store:            store,
		extractionClient: &fakeExtractionClient{err: &extraction.RefusalError{Reason: "disallowed content"}},
	}

	req := buildMultipartRequest(t, "invoice.txt", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (a document row is still created; body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusFailed {
		t.Errorf("Status = %q, want %q", doc.Status, StatusFailed)
	}
	if doc.ErrorMessage == nil || !strings.Contains(*doc.ErrorMessage, "refused") {
		t.Errorf("ErrorMessage = %v, want it to mention the refusal", doc.ErrorMessage)
	}
	if store.markFailedCalls != 1 {
		t.Errorf("markFailedCalls = %d, want 1", store.markFailedCalls)
	}
	if store.persistFieldsCalls != 0 {
		t.Errorf("persistFieldsCalls = %d, want 0 (pipeline must stop on extraction failure)", store.persistFieldsCalls)
	}
}

// TestUpload_ExtractionEmptyFieldSet_NotTreatedAsFailure covers the edge
// case: an extraction that returns an empty field set (e.g. a near-blank
// document) must persist an empty fields object, not be treated as a
// failure.
func TestUpload_ExtractionEmptyFieldSet_NotTreatedAsFailure(t *testing.T) {
	content := []byte(" ")

	store := &fakeStore{}
	h := &Handler{
		store:            store,
		extractionClient: &fakeExtractionClient{result: &extraction.Result{Fields: map[string]string{}}},
	}

	req := buildMultipartRequest(t, "blank.txt", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("Status = %q, want %q (an empty field set is a successful extraction, not a failure)", doc.Status, StatusProcessing)
	}
	if doc.Fields == nil {
		t.Error("Fields is nil, want a non-nil empty object")
	}
	if len(doc.Fields) != 0 {
		t.Errorf("Fields = %v, want empty", doc.Fields)
	}
	if store.markFailedCalls != 0 {
		t.Errorf("markFailedCalls = %d, want 0", store.markFailedCalls)
	}
}

// TestGetFields_ReturnsCurrentFields is the happy path for GET
// /documents/{id}/fields: it returns the document's current fields and
// status.
func TestGetFields_ReturnsCurrentFields(t *testing.T) {
	store := &fakeStore{}
	rawText := "some text"
	store.docs = append(store.docs, &Document{
		ID:      1,
		Status:  StatusProcessing,
		RawText: &rawText,
		Fields:  map[string]string{"invoice_number": "INV-1"},
	})
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

	req := requestWithIDParam(t, http.MethodGet, "/documents/1/fields", "1", nil)
	rec := httptest.NewRecorder()
	h.GetFields(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp fieldsResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp.Fields["invoice_number"] != "INV-1" {
		t.Errorf("Fields = %v, want invoice_number=INV-1", resp.Fields)
	}
	if resp.Status != StatusProcessing {
		t.Errorf("Status = %q, want %q", resp.Status, StatusProcessing)
	}
}

// TestPatchFields_CorrectionReflectedInSubsequentGet covers AE3: a user
// PATCHes a field value, and a subsequent GET reflects the corrected value,
// not the original LLM proposal.
func TestPatchFields_CorrectionReflectedInSubsequentGet(t *testing.T) {
	store := &fakeStore{}
	rawText := "some text"
	store.docs = append(store.docs, &Document{
		ID:      1,
		Status:  StatusProcessing,
		RawText: &rawText,
		Fields:  map[string]string{"invoice_number": "INV-1"},
	})
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

	patchBody, err := json.Marshal(patchFieldsRequest{Fields: map[string]string{"invoice_number": "INV-CORRECTED"}})
	if err != nil {
		t.Fatalf("marshaling patch body: %v", err)
	}

	patchReq := requestWithIDParam(t, http.MethodPatch, "/documents/1/fields", "1", patchBody)
	patchRec := httptest.NewRecorder()
	h.PatchFields(patchRec, patchReq)

	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d, want %d (body: %s)", patchRec.Code, http.StatusOK, patchRec.Body.String())
	}

	getReq := requestWithIDParam(t, http.MethodGet, "/documents/1/fields", "1", nil)
	getRec := httptest.NewRecorder()
	h.GetFields(getRec, getReq)

	var resp fieldsResponse
	if err := json.NewDecoder(getRec.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding GET response: %v", err)
	}
	if resp.Fields["invoice_number"] != "INV-CORRECTED" {
		t.Errorf("Fields after PATCH+GET = %v, want invoice_number=INV-CORRECTED (the correction, not the original LLM proposal)", resp.Fields)
	}
	if store.setFieldsCalls != 1 {
		t.Errorf("setFieldsCalls = %d, want 1", store.setFieldsCalls)
	}
}

// TestRetry_FailedDocument_ReRunsExtraction is the happy path for POST
// /documents/{id}/retry: retrying a status=failed document re-runs field
// extraction against its stored raw_text and recovers it out of the failed
// state, without requiring re-upload.
func TestRetry_FailedDocument_ReRunsExtraction(t *testing.T) {
	store := &fakeStore{}
	rawText := "Invoice #999\nTotal: $10.00"
	errMsg := "extraction: openai api error (status 500): transient failure"
	store.docs = append(store.docs, &Document{
		ID:           1,
		Status:       StatusFailed,
		ErrorMessage: &errMsg,
		RawText:      &rawText,
		Fields:       map[string]string{},
	})

	extractionClient := &fakeExtractionClient{
		result: &extraction.Result{Fields: map[string]string{"invoice_number": "999", "total": "10.00"}},
	}
	h := &Handler{store: store, extractionClient: extractionClient}

	req := requestWithIDParam(t, http.MethodPost, "/documents/1/retry", "1", nil)
	rec := httptest.NewRecorder()
	h.Retry(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("Status = %q, want %q (retry recovers a failed document back to processing on success)", doc.Status, StatusProcessing)
	}
	if doc.ErrorMessage != nil {
		t.Errorf("ErrorMessage = %v, want nil after a successful retry", doc.ErrorMessage)
	}
	if doc.Fields["invoice_number"] != "999" || doc.Fields["total"] != "10.00" {
		t.Errorf("Fields = %v, want the re-run extraction's proposed fields", doc.Fields)
	}
	if extractionClient.calls != 1 {
		t.Errorf("extraction client calls = %d, want 1", extractionClient.calls)
	}
}

// TestRetry_NoRawText_Rejected covers the case where a document failed
// before any text was ever extracted (e.g. a corrupted PDF at upload time) —
// retry has nothing to re-run extraction against, so it must fail clearly
// rather than calling the LLM with empty text.
func TestRetry_NoRawText_Rejected(t *testing.T) {
	store := &fakeStore{}
	errMsg := "documents: opening pdf: ..."
	store.docs = append(store.docs, &Document{
		ID:           1,
		Status:       StatusFailed,
		ErrorMessage: &errMsg,
		RawText:      nil,
		Fields:       map[string]string{},
	})

	extractionClient := &fakeExtractionClient{result: &extraction.Result{Fields: map[string]string{}}}
	h := &Handler{store: store, extractionClient: extractionClient}

	req := requestWithIDParam(t, http.MethodPost, "/documents/1/retry", "1", nil)
	rec := httptest.NewRecorder()
	h.Retry(rec, req)

	if rec.Code == http.StatusOK {
		t.Fatalf("status = %d, want a client error when there is no raw_text to retry from", rec.Code)
	}
	if extractionClient.calls != 0 {
		t.Errorf("extraction client calls = %d, want 0 (must not call the LLM with no text)", extractionClient.calls)
	}
}

// TestRetry_ReadyDocument_Rejected covers rejecting a retry on a document
// that isn't in a retryable state (only failed or stuck-processing documents
// may be retried).
func TestRetry_ReadyDocument_Rejected(t *testing.T) {
	store := &fakeStore{}
	rawText := "some text"
	store.docs = append(store.docs, &Document{
		ID:      1,
		Status:  StatusReady,
		RawText: &rawText,
		Fields:  map[string]string{"a": "b"},
	})

	extractionClient := &fakeExtractionClient{result: &extraction.Result{Fields: map[string]string{}}}
	h := &Handler{store: store, extractionClient: extractionClient}

	req := requestWithIDParam(t, http.MethodPost, "/documents/1/retry", "1", nil)
	rec := httptest.NewRecorder()
	h.Retry(rec, req)

	if rec.Code == http.StatusOK {
		t.Fatalf("status = %d, want a client error for retrying a non-retryable (ready) document", rec.Code)
	}
	if extractionClient.calls != 0 {
		t.Errorf("extraction client calls = %d, want 0", extractionClient.calls)
	}
}

// TestGetFields_NotFound covers the not-found path for a document id that
// does not exist.
func TestGetFields_NotFound(t *testing.T) {
	store := &fakeStore{}
	h := &Handler{store: store, extractionClient: succeedingExtractionClient()}

	req := requestWithIDParam(t, http.MethodGet, "/documents/999/fields", "999", nil)
	rec := httptest.NewRecorder()
	h.GetFields(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusNotFound, rec.Body.String())
	}
}
