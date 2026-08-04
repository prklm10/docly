package documents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"backend/internal/embeddings"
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
	markReadyCalls     int
	listCalls          int
	claimForRetryCalls int

	// markFailedErr, when non-nil, is returned by MarkFailed instead of a
	// successful update — used to simulate Finding 3's double-failure edge
	// case (a pipeline stage fails AND the DB write recording that failure
	// also fails).
	markFailedErr error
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
	if f.markFailedErr != nil {
		return nil, f.markFailedErr
	}
	doc := f.findByIDLocked(id)
	if doc == nil {
		return nil, ErrNotFound
	}
	doc.Status = StatusFailed
	doc.ErrorMessage = &errMsg
	cp := *doc
	return &cp, nil
}

// ClaimForRetry mirrors Store.ClaimForRetry's atomic semantics: under the
// same mutex fakeStore already uses to serialize all its methods, only a
// status=failed document is claimed (flipped to status=processing); anything
// else (not found, already processing, ready) is rejected — matching the
// real Store's `UPDATE ... WHERE status = 'failed'` exactly closely enough
// for handler tests to exercise Finding 2's race guard without a live DB.
func (f *fakeStore) ClaimForRetry(_ context.Context, id int64) (*Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimForRetryCalls++
	doc := f.findByIDLocked(id)
	if doc == nil {
		return nil, ErrNotFound
	}
	if doc.Status != StatusFailed {
		cp := *doc
		return &cp, ErrNotRetryable
	}
	doc.Status = StatusProcessing
	cp := *doc
	return &cp, nil
}

func (f *fakeStore) MarkReady(_ context.Context, id int64) (*Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.markReadyCalls++
	doc := f.findByIDLocked(id)
	if doc == nil {
		return nil, ErrNotFound
	}
	doc.Status = StatusReady
	doc.ErrorMessage = nil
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

// ListDocuments mirrors Store.ListDocuments's semantics against the
// in-memory fake: apply the field/value/op filter (if any), then sort by
// SortField (falling back to the fields map for anything that isn't one of
// the top-level columns id/filename/status/created_at), with id as the
// final tiebreaker — matching the real Store's `ORDER BY <col> <dir>, id ASC`
// exactly so the two implementations agree on ordering. Never filters on
// status, so a status=failed document is always included.
//
// Also mirrors the real Store's list-only omission of raw_text (Finding 2,
// P2): the returned copies' RawText is always cleared, matching
// Store.ListDocuments not selecting that column at all.
func (f *fakeStore) ListDocuments(_ context.Context, params ListParams) ([]*Document, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++

	result := []*Document{}
	for _, d := range f.docs {
		if params.FilterField != "" && !matchesFilter(d.Fields[params.FilterField], params.FilterOp, params.FilterValue) {
			continue
		}
		cp := *d
		cp.RawText = nil
		result = append(result, &cp)
	}

	sort.SliceStable(result, func(i, j int) bool {
		a, b := result[i], result[j]
		cmp := compareSortValue(a, b, params.SortField)
		if cmp == 0 {
			cmp = compareInt64(a.ID, b.ID)
		}
		if params.SortDesc {
			return cmp > 0
		}
		return cmp < 0
	})

	return result, nil
}

// matchesFilter mirrors, in Go, the same per-operator comparison
// Store.ListDocuments builds in SQL (see its doc comment and
// numericCleanupExpr/numericComparisonSQL in store.go) so fakeStore's filter
// behavior agrees with the real Store's for the fast, no-DB handler tests in
// list_test.go. fieldValue is the document's raw fields[field] value (never
// trimmed/cleaned beforehand, matching fields->>$1 in SQL).
func matchesFilter(fieldValue, op, filterValue string) bool {
	switch op {
	case "contains":
		return strings.Contains(strings.ToLower(fieldValue), strings.ToLower(filterValue))
	case "gt", "gte", "lt", "lte":
		a, aOK := numericCleanup(fieldValue)
		b, bOK := numericCleanup(filterValue)
		if !aOK || !bOK {
			// Mirrors the SQL NULLIF(...)::numeric comparison evaluating to
			// NULL (excluded, not an error) when either side doesn't parse.
			return false
		}
		switch op {
		case "gt":
			return a > b
		case "gte":
			return a >= b
		case "lt":
			return a < b
		default: // "lte"
			return a <= b
		}
	default: // "eq", and the zero value for backward compatibility
		return fieldValue == filterValue
	}
}

// numericCleanupRe mirrors the SQL regexp_replace(expr, '[^0-9.\-]', ”,
// 'g') used by Store.ListDocuments's numericCleanupExpr: strips everything
// except digits, '.', and '-' before parsing as a float.
var numericCleanupRe = regexp.MustCompile(`[^0-9.\-]`)

// numericCleanup mirrors numericCleanupExpr+::numeric in store.go: strips
// non-numeric characters, then parses the remainder as a float. Returns
// ok=false when the cleaned string is empty or doesn't parse — the fake's
// equivalent of the SQL NULLIF(...)::numeric producing NULL.
func numericCleanup(s string) (float64, bool) {
	cleaned := numericCleanupRe.ReplaceAllString(s, "")
	if cleaned == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(cleaned, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// compareSortValue compares a and b on the given field name the same way
// Store.ListDocuments's SQL does: one of the top-level columns
// (id/filename/status/created_at) if field names one, else the fields map.
// Returns <0, 0, or >0.
func compareSortValue(a, b *Document, field string) int {
	switch field {
	case "id":
		return compareInt64(a.ID, b.ID)
	case "filename":
		return strings.Compare(a.Filename, b.Filename)
	case "status":
		return strings.Compare(a.Status, b.Status)
	case "created_at":
		return a.CreatedAt.Compare(b.CreatedAt)
	default:
		return strings.Compare(a.Fields[field], b.Fields[field])
	}
}

func compareInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

var _ DocumentStore = (*fakeStore)(nil)

// fakeExtractionClient is an in-memory extraction.Client used so handler
// tests can run without a live Gemini API key (none is available in this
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

// blockingExtractionClient blocks inside ExtractFields until unblock is
// closed, signaling started (via startOnce, so a hypothetical double-call
// can't panic on a double-close) the first time it's entered. Used by
// TestRetry_ConcurrentClaims_SecondRejectedWithoutRerunningPipeline (Finding
// 2) to hold a Retry call genuinely in flight — past its atomic claim, mid
// pipeline — so a second, truly concurrent Retry call on the same document
// can be issued and asserted rejected before the first completes.
type blockingExtractionClient struct {
	mu      sync.Mutex
	calls   int
	once    sync.Once
	started chan struct{}
	unblock chan struct{}
	result  *extraction.Result
}

func (f *blockingExtractionClient) ExtractFields(_ context.Context, _ string) (*extraction.Result, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	f.once.Do(func() { close(f.started) })
	<-f.unblock
	return f.result, nil
}

var _ extraction.Client = (*blockingExtractionClient)(nil)

// panickingExtractionClient panics inside ExtractFields — used by
// TestUpload_BackgroundPipelinePanicRecovered_MarksDocumentFailed to prove
// Handler.runPipelineInBackground's recover() actually catches an unexpected
// panic from anywhere in the pipeline rather than letting it crash the
// process.
type panickingExtractionClient struct{}

func (panickingExtractionClient) ExtractFields(_ context.Context, _ string) (*extraction.Result, error) {
	panic("simulated panic from extraction client")
}

var _ extraction.Client = panickingExtractionClient{}

// succeedingExtractionClient returns a fakeExtractionClient that always
// succeeds with a small, plausible set of extracted fields — used by tests
// that only care about the upload/extraction flow reaching completion, not
// about the specific field values.
func succeedingExtractionClient() *fakeExtractionClient {
	return &fakeExtractionClient{
		result: &extraction.Result{Fields: map[string]string{"detected_field": "detected_value"}},
	}
}

// --- U4: chunking/embedding pipeline fakes ---

// fakeEmbeddingsClient is an in-memory embeddings.Client used so handler
// tests can run without a live Gemini API key (none is available in this
// sandbox). It records how many times it was called and the inputs it last
// received (so tests can assert the handler makes exactly one batched call
// with N inputs, not N calls), and returns either a canned/generated set of
// correctly-dimensioned vectors or a canned error.
type fakeEmbeddingsClient struct {
	mu         sync.Mutex
	calls      int
	lastInputs []string
	vectors    [][]float32
	err        error
}

func (f *fakeEmbeddingsClient) Embed(_ context.Context, inputs []string) ([][]float32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastInputs = inputs
	if f.err != nil {
		return nil, f.err
	}
	if f.vectors != nil {
		return f.vectors, nil
	}
	// Default: one correctly-dimensioned, non-zero vector per input, so
	// tests that don't care about specific vector values (most of them) get
	// a valid happy path for free.
	vectors := make([][]float32, len(inputs))
	for i := range vectors {
		v := make([]float32, embeddings.Dimensions)
		v[0] = float32(i + 1)
		vectors[i] = v
	}
	return vectors, nil
}

var _ embeddings.Client = (*fakeEmbeddingsClient)(nil)

// succeedingEmbeddingsClient returns a fakeEmbeddingsClient that always
// succeeds with correctly-dimensioned vectors.
func succeedingEmbeddingsClient() *fakeEmbeddingsClient {
	return &fakeEmbeddingsClient{}
}

// fakeChunkStore is an in-memory embeddings.ChunkStore used so handler tests
// can run without a live Postgres instance (none is available in this
// sandbox). It records how many times SaveChunks was called and what was
// persisted per document, so tests can assert both the happy path (chunks
// with embeddings landed) and the error paths (nothing was persisted on
// failure).
type fakeChunkStore struct {
	mu          sync.Mutex
	saveCalls   int
	savedChunks map[int64][]embeddings.Chunk
	err         error
}

func (f *fakeChunkStore) SaveChunks(_ context.Context, documentID int64, chunks []embeddings.Chunk) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saveCalls++
	if f.err != nil {
		return f.err
	}
	if f.savedChunks == nil {
		f.savedChunks = map[int64][]embeddings.Chunk{}
	}
	f.savedChunks[documentID] = chunks
	return nil
}

func (f *fakeChunkStore) SimilarChunks(_ context.Context, _ []float32, _ int) ([]embeddings.SimilarChunk, error) {
	return nil, nil
}

var _ embeddings.ChunkStore = (*fakeChunkStore)(nil)

// succeedingChunkStore returns a fakeChunkStore that always succeeds.
func succeedingChunkStore() *fakeChunkStore {
	return &fakeChunkStore{}
}

// syncRunAsync is the test override for Handler.runAsync: it runs fn
// synchronously, in the caller's goroutine, rather than spawning a new one.
// Since Upload/Retry now write their HTTP response *before* calling
// h.runAsync (see runPipelineInBackground), using this override means that by
// the time Upload/Retry's test call returns, the background pipeline has
// already completed and the store reflects its final state — deterministic,
// no sleeping or polling required — even though the already-written response
// body still (correctly) shows status=processing, matching production
// behavior. Tests that need the pipeline's outcome assert against the store
// directly (e.g. store.GetByID) after the handler call returns, rather than
// against the immediate response body.
func syncRunAsync(fn func()) { fn() }

// newTestHandler builds a Handler wired with the given store and
// extractionClient, plus succeeding embeddings fakes by default — the U4
// pipeline stage that runs after every successful extraction in Upload/Retry
// needs *some* embeddingsClient/chunkStore or it would nil-panic, and most
// tests (everything except U4's own error-path tests) only care about the
// extraction-stage behavior, so a succeeding default keeps them focused.
//
// runAsync defaults to syncRunAsync (see its doc comment) so pipeline-outcome
// assertions are deterministic without sleeping or polling; the one test that
// needs to prove the async behavior itself is real overrides it directly.
func newTestHandler(store DocumentStore, extractionClient extraction.Client) *Handler {
	return &Handler{
		store:            store,
		extractionClient: extractionClient,
		embeddingsClient: succeedingEmbeddingsClient(),
		chunkStore:       succeedingChunkStore(),
		runAsync:         syncRunAsync,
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

// mustGetDoc fetches document id from store, failing the test on error. Used
// after an Upload/Retry call made with runAsync: syncRunAsync (the default —
// see newTestHandler) to read the document's post-pipeline state: the
// immediate HTTP response only ever carries the pre-pipeline status=processing
// document (see Upload/Retry's doc comments), so tests that care about the
// pipeline's eventual outcome (ready/failed, persisted fields, etc.) must look
// here instead of at the decoded response body.
func mustGetDoc(t *testing.T, store *fakeStore, id int64) *Document {
	t.Helper()
	doc, err := store.GetByID(context.Background(), id)
	if err != nil {
		t.Fatalf("store.GetByID(%d): %v", id, err)
	}
	return doc
}

// TestUpload_PDF_HappyPath covers: valid PDF upload -> text extracted,
// document row created with extracted raw_text.
func TestUpload_PDF_HappyPath(t *testing.T) {
	data, err := os.ReadFile("testdata/sample.pdf")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}

	store := &fakeStore{}
	h := newTestHandler(store, succeedingExtractionClient())

	req := buildMultipartRequest(t, "sample.pdf", data)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	// The immediate response is the just-created document (status=processing,
	// no fields yet) — the pipeline runs in the background afterward and is
	// not waited on before responding.
	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q", doc.Status, StatusProcessing)
	}
	if doc.RawText == nil || strings.TrimSpace(*doc.RawText) == "" {
		t.Errorf("RawText is empty, want extracted PDF text")
	}
	if store.processingCalls != 1 || store.failedCalls != 0 {
		t.Errorf("store calls: processing=%d failed=%d, want processing=1 failed=0", store.processingCalls, store.failedCalls)
	}

	// runAsync: syncRunAsync (the newTestHandler default) means the
	// background pipeline has already completed by the time Upload returned
	// above — assert its outcome against the store. U3+U4 happy path: the LLM
	// field extraction stage's proposed fields must be persisted, and the
	// document reaches status=ready only once the U4 embeddings stage
	// (chunk -> batch-embed -> persist) has also succeeded, per the plan's Key
	// Technical Decisions.
	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusReady {
		t.Errorf("final Status = %q, want %q", final.Status, StatusReady)
	}
	if final.Fields["detected_field"] != "detected_value" {
		t.Errorf("Fields = %v, want it to contain the extraction client's proposed field", final.Fields)
	}
	if store.persistFieldsCalls != 1 {
		t.Errorf("persistFieldsCalls = %d, want 1", store.persistFieldsCalls)
	}
	if store.markReadyCalls != 1 {
		t.Errorf("markReadyCalls = %d, want 1", store.markReadyCalls)
	}
}

// TestUpload_DOCX_HappyPath covers: valid DOCX upload extracts correctly.
func TestUpload_DOCX_HappyPath(t *testing.T) {
	data, err := os.ReadFile("testdata/sample.docx")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}

	store := &fakeStore{}
	h := newTestHandler(store, succeedingExtractionClient())

	req := buildMultipartRequest(t, "sample.docx", data)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	// RawText is set synchronously (text extraction happens before the
	// response is written); the pipeline's status transitions happen in the
	// background afterward — see mustGetDoc's doc comment.
	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q", doc.Status, StatusProcessing)
	}
	if doc.RawText == nil || !strings.Contains(*doc.RawText, "Lorem ipsum") {
		t.Errorf("RawText = %v, want it to contain %q", doc.RawText, "Lorem ipsum")
	}

	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusReady {
		t.Errorf("final Status = %q, want %q", final.Status, StatusReady)
	}
}

// TestUpload_TXT_HappyPath covers: valid TXT upload extracts correctly.
func TestUpload_TXT_HappyPath(t *testing.T) {
	content := []byte("Invoice #123\nAmount due: $42.00\n")

	store := &fakeStore{}
	h := newTestHandler(store, succeedingExtractionClient())

	req := buildMultipartRequest(t, "invoice.txt", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q", doc.Status, StatusProcessing)
	}
	if doc.RawText == nil || *doc.RawText != string(content) {
		t.Errorf("RawText = %v, want %q", doc.RawText, string(content))
	}

	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusReady {
		t.Errorf("final Status = %q, want %q", final.Status, StatusReady)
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
	h := newTestHandler(store, succeedingExtractionClient())

	req := buildMultipartRequest(t, filename, content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d for a body exactly at the size cap (body: %.200s)", rec.Code, http.StatusCreated, rec.Body.String())
	}
	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q", doc.Status, StatusProcessing)
	}

	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusReady {
		t.Errorf("final Status = %q, want %q", final.Status, StatusReady)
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
	h := newTestHandler(store, succeedingExtractionClient())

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
	h := newTestHandler(store, succeedingExtractionClient())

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
	h := newTestHandler(store, succeedingExtractionClient())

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
	h := newTestHandler(store, succeedingExtractionClient())

	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if store.processingCalls != 0 || store.failedCalls != 0 {
		t.Errorf("store calls: processing=%d failed=%d, want no document row created", store.processingCalls, store.failedCalls)
	}
}

// TestUpload_RespondsBeforeBackgroundPipelineCompletes proves the async
// behavior itself is real, not merely that the refactored pipeline still
// produces the same eventual outcome: Upload's HTTP response is written and
// returned — with status=processing, before any pipeline stage has run —
// while the extraction+embeddings pipeline is still genuinely in flight in a
// separate goroutine.
//
// Unlike every other test in this file (which overrides runAsync with
// syncRunAsync purely so pipeline-outcome assertions are deterministic), this
// test overrides runAsync with a real `go fn()` — production's actual
// behavior — plus a channel closed once fn returns, so the test can wait for
// background completion deterministically (a bounded select) rather than
// sleeping or polling. A blockingExtractionClient holds the pipeline
// genuinely stuck inside its extraction call until the test explicitly
// unblocks it, which is what lets the test prove Upload already responded
// while that call was still blocked — a true async race, not a guess about
// scheduling.
func TestUpload_RespondsBeforeBackgroundPipelineCompletes(t *testing.T) {
	content := []byte("Invoice #1\nTotal: $1.00\n")

	store := &fakeStore{}
	extractionClient := &blockingExtractionClient{
		started: make(chan struct{}),
		unblock: make(chan struct{}),
		result:  &extraction.Result{Fields: map[string]string{"invoice_number": "1"}},
	}

	pipelineDone := make(chan struct{})
	h := &Handler{
		store:            store,
		extractionClient: extractionClient,
		embeddingsClient: succeedingEmbeddingsClient(),
		chunkStore:       succeedingChunkStore(),
		runAsync: func(fn func()) {
			go func() {
				fn()
				close(pipelineDone)
			}()
		},
	}

	req := buildMultipartRequest(t, "invoice.txt", content)
	rec := httptest.NewRecorder()

	// Upload must return here without waiting on the pipeline — its response
	// is already fully written by this point.
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}
	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("Status = %q, want %q (Upload must respond before the background pipeline has run)", doc.Status, StatusProcessing)
	}

	// Prove the pipeline really is still running concurrently at this point,
	// not already finished before we even got here: wait for it to have
	// genuinely entered (and become blocked inside) the extraction stage,
	// then confirm it has NOT yet signaled completion.
	select {
	case <-extractionClient.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the background pipeline to enter the extraction stage")
	}
	select {
	case <-pipelineDone:
		t.Fatal("background pipeline already finished — it should still be blocked in the extraction stage, proving Upload did not wait for it")
	default:
	}

	close(extractionClient.unblock)

	select {
	case <-pipelineDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the background pipeline to finish after unblocking it")
	}

	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusReady {
		t.Errorf("final Status = %q, want %q", final.Status, StatusReady)
	}
}

// TestUpload_BackgroundPipelinePanicRecovered_MarksDocumentFailed proves
// runPipelineInBackground's recover() actually works: an unexpected panic
// anywhere in the pipeline (simulated here via panickingExtractionClient)
// must not crash the test process, and must leave the document visibly
// status=failed with a message noting the recovered panic — never stuck
// silently in status=processing forever.
func TestUpload_BackgroundPipelinePanicRecovered_MarksDocumentFailed(t *testing.T) {
	content := []byte("Invoice #1\nTotal: $1.00\n")

	store := &fakeStore{}
	h := newTestHandler(store, panickingExtractionClient{})

	req := buildMultipartRequest(t, "invoice.txt", content)
	rec := httptest.NewRecorder()

	h.Upload(rec, req) // must not crash even though the background pipeline panics

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}
	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q", doc.Status, StatusProcessing)
	}

	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusFailed {
		t.Errorf("final Status = %q, want %q (a panic in the background pipeline must mark the document failed, not crash the process or leave it stuck processing)", final.Status, StatusFailed)
	}
	if final.ErrorMessage == nil || !strings.Contains(*final.ErrorMessage, "simulated panic") {
		t.Errorf("ErrorMessage = %v, want it to mention the recovered panic", final.ErrorMessage)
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
	h := newTestHandler(store, &fakeExtractionClient{err: &extraction.RefusalError{Reason: "disallowed content"}})

	req := buildMultipartRequest(t, "invoice.txt", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (a document row is still created; body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q", doc.Status, StatusProcessing)
	}

	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusFailed {
		t.Errorf("final Status = %q, want %q", final.Status, StatusFailed)
	}
	if final.ErrorMessage == nil || !strings.Contains(*final.ErrorMessage, "declined") {
		t.Errorf("ErrorMessage = %v, want it to mention the refusal", final.ErrorMessage)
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
	h := newTestHandler(store, &fakeExtractionClient{result: &extraction.Result{Fields: map[string]string{}}})

	req := buildMultipartRequest(t, "blank.txt", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q", doc.Status, StatusProcessing)
	}

	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusReady {
		t.Errorf("final Status = %q, want %q (an empty field set is a successful extraction, not a failure, and the U4 stage still succeeds)", final.Status, StatusReady)
	}
	if final.Fields == nil {
		t.Error("Fields is nil, want a non-nil empty object")
	}
	if len(final.Fields) != 0 {
		t.Errorf("Fields = %v, want empty", final.Fields)
	}
	if store.markFailedCalls != 0 {
		t.Errorf("markFailedCalls = %d, want 0", store.markFailedCalls)
	}
}

// --- U4: chunking/embedding pipeline (pgvector ingest) ---

// multiParagraphContent builds enough whitespace-delimited words (well over
// embeddings.chunkSizeWords's 500-word target) that ChunkText must produce
// more than one chunk, for tests exercising the multi-chunk happy path.
func multiParagraphContent() []byte {
	paragraph := "The quarterly report summarizes revenue, expenses, and headcount changes across every business unit. "
	return []byte(strings.Repeat(paragraph, 100)) // ~1500 words
}

// TestUpload_MultiParagraphDocument_ProducesMultipleChunksViaSingleBatchedCall
// covers the happy path: a multi-paragraph document produces multiple
// stored chunks, each with a non-empty (correctly-dimensioned) embedding,
// via a single batched embeddings call — asserting the fake embeddings
// client received exactly one call with N inputs, not N calls.
func TestUpload_MultiParagraphDocument_ProducesMultipleChunksViaSingleBatchedCall(t *testing.T) {
	content := multiParagraphContent()

	store := &fakeStore{}
	embClient := &fakeEmbeddingsClient{}
	chunkStore := &fakeChunkStore{}
	h := &Handler{store: store, extractionClient: succeedingExtractionClient(), embeddingsClient: embClient, chunkStore: chunkStore, runAsync: syncRunAsync}

	req := buildMultipartRequest(t, "report.txt", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Fatalf("immediate response Status = %q, want %q (body: %s)", doc.Status, StatusProcessing, rec.Body.String())
	}
	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusReady {
		t.Fatalf("final Status = %q, want %q", final.Status, StatusReady)
	}

	if embClient.calls != 1 {
		t.Errorf("embeddings client calls = %d, want 1 (a single batched call, not one per chunk)", embClient.calls)
	}
	if len(embClient.lastInputs) <= 1 {
		t.Fatalf("embeddings client received %d inputs in its one call, want >1 (multi-paragraph document should chunk into multiple pieces)", len(embClient.lastInputs))
	}

	if chunkStore.saveCalls != 1 {
		t.Errorf("chunk store SaveChunks calls = %d, want 1", chunkStore.saveCalls)
	}
	saved := chunkStore.savedChunks[doc.ID]
	if len(saved) != len(embClient.lastInputs) {
		t.Fatalf("saved chunk count = %d, want %d (one saved chunk per embedded input)", len(saved), len(embClient.lastInputs))
	}
	for i, c := range saved {
		if len(c.Embedding) != embeddings.Dimensions {
			t.Errorf("saved chunk %d embedding dimension = %d, want %d", i, len(c.Embedding), embeddings.Dimensions)
		}
		if c.Content == "" {
			t.Errorf("saved chunk %d content is empty, want non-empty text", i)
		}
	}
}

// TestUpload_ShortDocument_ProducesExactlyOneChunk covers the edge case: a
// very short document (well below one chunk's ~500-word target size) must
// still produce exactly one stored chunk, never zero.
func TestUpload_ShortDocument_ProducesExactlyOneChunk(t *testing.T) {
	content := []byte("Invoice #1. Total due: $5.\n")

	store := &fakeStore{}
	embClient := &fakeEmbeddingsClient{}
	chunkStore := &fakeChunkStore{}
	h := &Handler{store: store, extractionClient: succeedingExtractionClient(), embeddingsClient: embClient, chunkStore: chunkStore, runAsync: syncRunAsync}

	req := buildMultipartRequest(t, "short.txt", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Fatalf("immediate response Status = %q, want %q (body: %s)", doc.Status, StatusProcessing, rec.Body.String())
	}
	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusReady {
		t.Fatalf("final Status = %q, want %q", final.Status, StatusReady)
	}

	if len(embClient.lastInputs) != 1 {
		t.Errorf("embeddings client received %d inputs, want exactly 1 for a short document", len(embClient.lastInputs))
	}
	if got := len(chunkStore.savedChunks[doc.ID]); got != 1 {
		t.Errorf("saved chunk count = %d, want exactly 1 (never zero) for a short document", got)
	}
}

// TestUpload_EmbeddingsAPIError_MarksDocumentFailed covers the error path:
// the batched embeddings API call fails -> the document ends up
// status=failed with the error message, and no partial chunk set is
// persisted (the pipeline reached extraction successfully, proving the
// failure is specific to the embeddings stage, not extraction).
func TestUpload_EmbeddingsAPIError_MarksDocumentFailed(t *testing.T) {
	content := []byte("Invoice #123\nAmount due: $42.00\n")

	store := &fakeStore{}
	embClient := &fakeEmbeddingsClient{err: errors.New("embeddings: gemini api error (status 500): transient failure")}
	chunkStore := &fakeChunkStore{}
	h := &Handler{store: store, extractionClient: succeedingExtractionClient(), embeddingsClient: embClient, chunkStore: chunkStore, runAsync: syncRunAsync}

	req := buildMultipartRequest(t, "invoice.txt", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (a document row is still created; body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q", doc.Status, StatusProcessing)
	}

	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusFailed {
		t.Errorf("final Status = %q, want %q", final.Status, StatusFailed)
	}
	if final.ErrorMessage == nil || !strings.Contains(*final.ErrorMessage, "transient failure") {
		t.Errorf("ErrorMessage = %v, want it to mention the embeddings API failure", final.ErrorMessage)
	}
	if chunkStore.saveCalls != 0 {
		t.Errorf("chunk store SaveChunks calls = %d, want 0 (no partial chunks persisted on an embeddings API failure)", chunkStore.saveCalls)
	}
	// Extraction itself succeeded (fields were persisted); the failure is
	// specific to the embeddings stage, proving extraction success alone
	// does not reach status=ready.
	if store.persistFieldsCalls != 1 {
		t.Errorf("persistFieldsCalls = %d, want 1 (extraction stage must have succeeded before the embeddings stage ran)", store.persistFieldsCalls)
	}
	if store.markReadyCalls != 0 {
		t.Errorf("markReadyCalls = %d, want 0 (must never reach ready when the embeddings stage fails)", store.markReadyCalls)
	}
}

// TestUpload_EmbeddingWrongDimension_MarksDocumentFailed covers the error
// path: an embedding is returned with an unexpected vector dimension (not
// embeddings.Dimensions) -> the document is marked status=failed with a
// clear error, not left to fail silently/obscurely at DB insert time.
func TestUpload_EmbeddingWrongDimension_MarksDocumentFailed(t *testing.T) {
	content := []byte("Invoice #123\nAmount due: $42.00\n") // short -> exactly one chunk

	store := &fakeStore{}
	embClient := &fakeEmbeddingsClient{vectors: [][]float32{make([]float32, 42)}} // wrong dimension
	chunkStore := &fakeChunkStore{}
	h := &Handler{store: store, extractionClient: succeedingExtractionClient(), embeddingsClient: embClient, chunkStore: chunkStore, runAsync: syncRunAsync}

	req := buildMultipartRequest(t, "invoice.txt", content)
	rec := httptest.NewRecorder()
	h.Upload(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d (a document row is still created; body: %s)", rec.Code, http.StatusCreated, rec.Body.String())
	}

	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q", doc.Status, StatusProcessing)
	}

	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusFailed {
		t.Errorf("final Status = %q, want %q", final.Status, StatusFailed)
	}
	if final.ErrorMessage == nil || !strings.Contains(*final.ErrorMessage, "dimension") {
		t.Errorf("ErrorMessage = %v, want it to mention the embedding dimension mismatch", final.ErrorMessage)
	}
	if chunkStore.saveCalls != 0 {
		t.Errorf("chunk store SaveChunks calls = %d, want 0 (a wrong-dimension embedding must be caught before any DB insert is attempted)", chunkStore.saveCalls)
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
	h := newTestHandler(store, succeedingExtractionClient())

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
	h := newTestHandler(store, succeedingExtractionClient())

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

	// PatchFields must return the same fieldsResponse shape GetFields does
	// (document_id, not a raw Document's top-level id) — the frontend's
	// updateDocumentFields/Review.tsx read data.document_id from this
	// response to drive the subsequent retry-by-ID flow. Decoding the raw
	// Document shape here would leave document_id absent (zero-valued) even
	// though "id" decodes fine, which is exactly the gap that let this ship
	// broken (see Finding 1).
	var patchResp fieldsResponse
	if err := json.NewDecoder(patchRec.Body).Decode(&patchResp); err != nil {
		t.Fatalf("decoding PATCH response: %v (body: %s)", err, patchRec.Body.String())
	}
	if patchResp.DocumentID != 1 {
		t.Errorf("PATCH response document_id = %d, want 1 (body: %s)", patchResp.DocumentID, patchRec.Body.String())
	}
	if patchResp.Fields["invoice_number"] != "INV-CORRECTED" {
		t.Errorf("PATCH response Fields = %v, want invoice_number=INV-CORRECTED", patchResp.Fields)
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
// extraction against its stored raw_text and, once the U4 embeddings stage
// also succeeds, recovers it all the way to status=ready — without requiring
// re-upload.
func TestRetry_FailedDocument_ReRunsExtraction(t *testing.T) {
	store := &fakeStore{}
	rawText := "Invoice #999\nTotal: $10.00"
	errMsg := "extraction: gemini api error (status 500): transient failure"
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
	h := newTestHandler(store, extractionClient)

	req := requestWithIDParam(t, http.MethodPost, "/documents/1/retry", "1", nil)
	rec := httptest.NewRecorder()
	h.Retry(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}

	// Immediate response: the just-claimed document, status=processing — the
	// pipeline runs in the background afterward.
	doc := decodeDocument(t, rec)
	if doc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q", doc.Status, StatusProcessing)
	}

	final := mustGetDoc(t, store, doc.ID)
	if final.Status != StatusReady {
		t.Errorf("final Status = %q, want %q (retry recovers a failed document all the way to ready once both stages succeed)", final.Status, StatusReady)
	}
	if final.ErrorMessage != nil {
		t.Errorf("ErrorMessage = %v, want nil after a successful retry", final.ErrorMessage)
	}
	if final.Fields["invoice_number"] != "999" || final.Fields["total"] != "10.00" {
		t.Errorf("Fields = %v, want the re-run extraction's proposed fields", final.Fields)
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
	h := newTestHandler(store, extractionClient)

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
	h := newTestHandler(store, extractionClient)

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

// TestRetry_ConcurrentClaims_SecondRejectedWithoutRerunningPipeline covers
// Finding 2 (P2): two concurrent POST /documents/{id}/retry calls on the
// same failed document must not both run the pipeline. The first call is
// started in a goroutine and held mid-pipeline (blocked inside its
// extraction client call, i.e. genuinely past the atomic claim that flips
// status failed -> processing but before the request returns). While it's
// still in flight, a second retry call for the same document id arrives —
// it must be rejected with 409 and must not invoke the extraction client
// itself, proving DocumentStore.ClaimForRetry's atomic conditional UPDATE
// rejects the second claim rather than letting both callers race through
// the pipeline (doubling LLM calls, per the finding).
func TestRetry_ConcurrentClaims_SecondRejectedWithoutRerunningPipeline(t *testing.T) {
	store := &fakeStore{}
	rawText := "Invoice #1\nTotal: $1.00"
	store.docs = append(store.docs, &Document{
		ID:      1,
		Status:  StatusFailed,
		RawText: &rawText,
		Fields:  map[string]string{},
	})

	extractionClient := &blockingExtractionClient{
		started: make(chan struct{}),
		unblock: make(chan struct{}),
		result:  &extraction.Result{Fields: map[string]string{"invoice_number": "1"}},
	}
	h := newTestHandler(store, extractionClient)

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := requestWithIDParam(t, http.MethodPost, "/documents/1/retry", "1", nil)
		rec := httptest.NewRecorder()
		h.Retry(rec, req)
		firstDone <- rec
	}()

	// Wait until the first call has actually entered the extraction stage —
	// i.e. it has already claimed the row (status flipped to processing) —
	// before issuing the second, so this is a genuine "second arrives after
	// the first has already claimed the row" race, not a guess about timing.
	select {
	case <-extractionClient.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the first retry call to enter the extraction stage")
	}

	secondReq := requestWithIDParam(t, http.MethodPost, "/documents/1/retry", "1", nil)
	secondRec := httptest.NewRecorder()
	h.Retry(secondRec, secondReq)

	if secondRec.Code != http.StatusConflict {
		t.Fatalf("second concurrent retry status = %d, want %d (body: %s)", secondRec.Code, http.StatusConflict, secondRec.Body.String())
	}

	close(extractionClient.unblock)

	var firstRec *httptest.ResponseRecorder
	select {
	case firstRec = <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the first retry call to finish after unblocking it")
	}
	if firstRec.Code != http.StatusOK {
		t.Fatalf("first retry status = %d, want %d (body: %s)", firstRec.Code, http.StatusOK, firstRec.Body.String())
	}

	extractionClient.mu.Lock()
	calls := extractionClient.calls
	extractionClient.mu.Unlock()
	if calls != 1 {
		t.Errorf("extraction client calls = %d, want 1 (the second concurrent retry must not re-run the pipeline)", calls)
	}
}

// TestRunExtractionStage_ExtractionFailsAndMarkFailedAlsoFails covers Finding
// 3 (P2): if the extraction stage fails AND the subsequent store.MarkFailed
// write meant to record that failure *also* fails, the handler must not
// return the stale pre-update document (which would still show
// status=processing) — that would let a double failure be misread as "still
// processing", and Upload/Retry gate the next pipeline stage purely on
// doc.Status != StatusFailed. The returned document's Status must be forced
// to StatusFailed in-memory regardless of whether the DB write landed, and
// Retry must not proceed to the embeddings stage on top of it.
func TestRunExtractionStage_ExtractionFailsAndMarkFailedAlsoFails(t *testing.T) {
	store := &fakeStore{markFailedErr: errors.New("documents: db connection reset")}
	rawText := "Invoice #1\nTotal: $1.00"
	store.docs = append(store.docs, &Document{
		ID:      1,
		Status:  StatusFailed, // pre-retry state; runExtractionStage itself doesn't depend on this
		RawText: &rawText,
		Fields:  map[string]string{},
	})

	extractionClient := &fakeExtractionClient{err: errors.New("extraction: gemini api error (status 500): transient failure")}

	h := &Handler{
		store:            store,
		extractionClient: extractionClient,
		embeddingsClient: succeedingEmbeddingsClient(),
		chunkStore:       succeedingChunkStore(),
	}

	doc, _ := store.GetByID(context.Background(), 1)
	got := h.runExtractionStage(context.Background(), doc)

	if got.Status != StatusFailed {
		t.Fatalf("runExtractionStage() returned Status = %q, want %q even though the MarkFailed DB write itself failed (a stale non-failed status here could fool a caller into treating this stage as still succeeding)", got.Status, StatusFailed)
	}
	if got.ErrorMessage == nil {
		t.Fatal("ErrorMessage is nil, want a message describing both the extraction failure and the MarkFailed failure")
	}
	if !strings.Contains(*got.ErrorMessage, "transient failure") {
		t.Errorf("ErrorMessage = %q, want it to mention the original extraction failure", *got.ErrorMessage)
	}
	if !strings.Contains(*got.ErrorMessage, "db connection reset") {
		t.Errorf("ErrorMessage = %q, want it to also mention the MarkFailed persistence failure", *got.ErrorMessage)
	}

	// The caller-facing contract this protects: Retry/Upload gate the next
	// stage on doc.Status != StatusFailed. Prove that gate now correctly
	// stops here rather than incorrectly running the embeddings stage.
	if got.Status != StatusFailed {
		t.Fatal("expected Status = StatusFailed to correctly gate off the next pipeline stage")
	}
}

// TestRetry_MarkFailedAlsoFails_ReturnsFailedStatusAndStopsPipeline covers
// Finding 3 end-to-end through the Retry handler: when the re-run extraction
// stage fails and the store's MarkFailed write also fails, the embeddings
// stage (and its MarkReady) must never run on top of it — proving
// runPipelineInBackground's doc.Status != StatusFailed gate correctly sees
// the forceFailed in-memory override and stops, even though (per Finding 3's
// premise) the DB write recording the failure did not itself land. The
// immediate HTTP response is asserted separately: per the new async contract
// it reports the claimed document's pre-pipeline status=processing, not the
// eventual outcome — and here, uniquely, that eventual outcome is *only*
// ever visible in-memory inside the (now backgrounded) pipeline goroutine,
// never in the store, since MarkFailed's own failure means nothing durable
// gets written either; TestRunExtractionStage_ExtractionFailsAndMarkFailedAlsoFails
// is what directly proves that in-memory forced-failed value's shape.
func TestRetry_MarkFailedAlsoFails_ReturnsFailedStatusAndStopsPipeline(t *testing.T) {
	store := &fakeStore{markFailedErr: errors.New("documents: db connection reset")}
	rawText := "Invoice #1\nTotal: $1.00"
	store.docs = append(store.docs, &Document{
		ID:      1,
		Status:  StatusFailed,
		RawText: &rawText,
		Fields:  map[string]string{},
	})

	// ClaimForRetry succeeds normally (that's not what's under test here);
	// only the subsequent MarkFailed call, made once extraction fails, is
	// made to fail — simulating a DB hiccup arriving exactly at that moment.
	extractionClient := &fakeExtractionClient{err: errors.New("extraction: gemini api error (status 500): transient failure")}
	embClient := &fakeEmbeddingsClient{}
	chunkStore := &fakeChunkStore{}
	h := &Handler{store: store, extractionClient: extractionClient, embeddingsClient: embClient, chunkStore: chunkStore, runAsync: syncRunAsync}

	req := requestWithIDParam(t, http.MethodPost, "/documents/1/retry", "1", nil)
	rec := httptest.NewRecorder()
	h.Retry(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (the handler still returns the claimed document; body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}

	// The immediate response reflects the claimed-but-not-yet-processed
	// document (status=processing) — the background pipeline's outcome is not
	// waited on before responding.
	respDoc := decodeDocument(t, rec)
	if respDoc.Status != StatusProcessing {
		t.Errorf("immediate response Status = %q, want %q (pipeline outcome isn't known yet at response time)", respDoc.Status, StatusProcessing)
	}

	// runAsync: syncRunAsync means the background pipeline has already run to
	// completion by the time Retry returned above — MarkFailed was attempted
	// (and, per this test's setup, itself failed to persist)...
	if store.markFailedCalls != 1 {
		t.Errorf("markFailedCalls = %d, want 1", store.markFailedCalls)
	}
	// ...but the pipeline must still have stopped there rather than
	// incorrectly proceeding to the embeddings stage on top of it.
	if embClient.calls != 0 {
		t.Errorf("embeddings client calls = %d, want 0 (the embeddings stage must not run once the stage is correctly seen as failed)", embClient.calls)
	}
	if chunkStore.saveCalls != 0 {
		t.Errorf("chunk store SaveChunks calls = %d, want 0", chunkStore.saveCalls)
	}
	if store.markReadyCalls != 0 {
		t.Errorf("markReadyCalls = %d, want 0", store.markReadyCalls)
	}
}

// TestGetFields_NotFound covers the not-found path for a document id that
// does not exist.
func TestGetFields_NotFound(t *testing.T) {
	store := &fakeStore{}
	h := newTestHandler(store, succeedingExtractionClient())

	req := requestWithIDParam(t, http.MethodGet, "/documents/999/fields", "999", nil)
	rec := httptest.NewRecorder()
	h.GetFields(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusNotFound, rec.Body.String())
	}
}
