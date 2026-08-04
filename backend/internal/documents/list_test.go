package documents

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// decodeDocumentList decodes a GET /documents response body.
func decodeDocumentList(t *testing.T, rec *httptest.ResponseRecorder) []*Document {
	t.Helper()
	var resp documentListResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding response body: %v (body: %s)", err, rec.Body.String())
	}
	return resp.Documents
}

// TestList_HappyPath_ReturnsAllDocumentsWithCurrentFields covers the happy
// path: GET /documents returns every document, including the current
// (possibly user-corrected) field values rather than any stale copy.
func TestList_HappyPath_ReturnsAllDocumentsWithCurrentFields(t *testing.T) {
	store := &fakeStore{}
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "a.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Acme"}, CreatedAt: time.Now()},
		&Document{ID: 2, Filename: "b.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Globex"}, CreatedAt: time.Now()},
	)
	// Simulate a user correction (PATCH /documents/{id}/fields) having
	// overwritten document 1's original LLM-proposed vendor value.
	store.docs[0].Fields["vendor"] = "Acme Corrected"

	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}

	docs := decodeDocumentList(t, rec)
	if len(docs) != 2 {
		t.Fatalf("got %d documents, want 2", len(docs))
	}

	byID := map[int64]*Document{}
	for _, d := range docs {
		byID[d.ID] = d
	}
	if byID[1] == nil || byID[1].Fields["vendor"] != "Acme Corrected" {
		t.Errorf("document 1 fields = %v, want the corrected vendor value", byID[1])
	}
	if byID[2] == nil || byID[2].Fields["vendor"] != "Globex" {
		t.Errorf("document 2 fields = %v, want vendor=Globex", byID[2])
	}
	if store.listCalls != 1 {
		t.Errorf("listCalls = %d, want 1", store.listCalls)
	}
}

// TestList_FilterByFieldValue_ReturnsOnlyMatchingDocuments covers the happy
// path: filtering by ?field=&value= returns exactly the matching subset,
// not the whole corpus — the verification scenario from the plan (upload
// several documents with distinct field values, filter by one, get exactly
// that subset).
func TestList_FilterByFieldValue_ReturnsOnlyMatchingDocuments(t *testing.T) {
	store := &fakeStore{}
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "acme-1.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Acme"}},
		&Document{ID: 2, Filename: "globex-1.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Globex"}},
		&Document{ID: 3, Filename: "acme-2.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Acme"}},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents?field=vendor&value=Acme", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}

	docs := decodeDocumentList(t, rec)
	if len(docs) != 2 {
		t.Fatalf("got %d documents, want exactly 2 matching vendor=Acme (body: %s)", len(docs), rec.Body.String())
	}
	for _, d := range docs {
		if d.Fields["vendor"] != "Acme" {
			t.Errorf("document %d vendor = %q, want %q", d.ID, d.Fields["vendor"], "Acme")
		}
	}
}

// TestList_FailedDocument_StillAppears covers the edge case: a document
// with status=failed is never silently excluded from the list — its error
// state (status + error_message) must stay visible.
func TestList_FailedDocument_StillAppears(t *testing.T) {
	store := &fakeStore{}
	errMsg := "extraction: gemini api error (status 500): transient failure"
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "ok.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Acme"}},
		&Document{ID: 2, Filename: "broken.pdf", Status: StatusFailed, ErrorMessage: &errMsg, Fields: map[string]string{}},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}

	docs := decodeDocumentList(t, rec)
	if len(docs) != 2 {
		t.Fatalf("got %d documents, want 2 (a failed document must not be excluded)", len(docs))
	}

	var failed *Document
	for _, d := range docs {
		if d.ID == 2 {
			failed = d
		}
	}
	if failed == nil {
		t.Fatal("document 2 (status=failed) is missing from the list")
	}
	if failed.Status != StatusFailed {
		t.Errorf("Status = %q, want %q", failed.Status, StatusFailed)
	}
	if failed.ErrorMessage == nil || *failed.ErrorMessage != errMsg {
		t.Errorf("ErrorMessage = %v, want %q (error state must stay visible)", failed.ErrorMessage, errMsg)
	}
}

// TestList_FilterByFieldValue_NoMatches covers the edge case: a filter that
// matches nothing returns an empty (non-null) list, not an error.
func TestList_FilterByFieldValue_NoMatches(t *testing.T) {
	store := &fakeStore{}
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "acme-1.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Acme"}},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents?field=vendor&value=Nonexistent", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	docs := decodeDocumentList(t, rec)
	if len(docs) != 0 {
		t.Errorf("got %d documents, want 0 for a filter with no matches", len(docs))
	}
}

// TestList_SortByFieldValue_Ascending covers sorting by an arbitrary JSONB
// field value (not just a top-level column), ascending.
func TestList_SortByFieldValue_Ascending(t *testing.T) {
	store := &fakeStore{}
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "c.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Charlie"}},
		&Document{ID: 2, Filename: "a.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Alpha"}},
		&Document{ID: 3, Filename: "b.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Bravo"}},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents?sort=vendor", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	docs := decodeDocumentList(t, rec)
	if len(docs) != 3 {
		t.Fatalf("got %d documents, want 3", len(docs))
	}
	want := []string{"Alpha", "Bravo", "Charlie"}
	for i, d := range docs {
		if d.Fields["vendor"] != want[i] {
			t.Errorf("docs[%d].Fields[vendor] = %q, want %q (ascending sort by vendor)", i, d.Fields["vendor"], want[i])
		}
	}
}

// TestList_DefaultSort_NewestFirst covers the default ordering (no ?sort
// given): newest-uploaded-first, by created_at descending.
func TestList_DefaultSort_NewestFirst(t *testing.T) {
	store := &fakeStore{}
	older := time.Now().Add(-1 * time.Hour)
	newer := time.Now()
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "old.pdf", Status: StatusReady, Fields: map[string]string{}, CreatedAt: older},
		&Document{ID: 2, Filename: "new.pdf", Status: StatusReady, Fields: map[string]string{}, CreatedAt: newer},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	docs := decodeDocumentList(t, rec)
	if len(docs) != 2 {
		t.Fatalf("got %d documents, want 2", len(docs))
	}
	if docs[0].ID != 2 || docs[1].ID != 1 {
		t.Errorf("order = [%d, %d], want [2, 1] (newest first by default)", docs[0].ID, docs[1].ID)
	}
}

// TestList_OmitsRawText covers Finding 2 (P2): GET /documents must not ship
// each document's full extracted raw_text — the frontend's Table.tsx never
// reads it, so shipping it on every list load is unnecessary payload. The
// single-document paths (Upload/Retry/GetByID) are unaffected; this asserts
// only the list response.
func TestList_OmitsRawText(t *testing.T) {
	store := &fakeStore{}
	rawText := "the full extracted document text, potentially very large"
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "a.pdf", Status: StatusReady, RawText: &rawText, Fields: map[string]string{}},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}

	if body := rec.Body.String(); strings.Contains(body, "raw_text") {
		t.Errorf("body = %s, want no \"raw_text\" key in the list response", body)
	}

	docs := decodeDocumentList(t, rec)
	if len(docs) != 1 {
		t.Fatalf("got %d documents, want 1", len(docs))
	}
	if docs[0].RawText != nil {
		t.Errorf("RawText = %v, want nil in the list response", docs[0].RawText)
	}
}

// TestList_FieldWithoutValue_Rejected covers the client-error path: ?field
// given without ?value (or vice versa) is a malformed request, not silently
// ignored.
func TestList_FieldWithoutValue_Rejected(t *testing.T) {
	store := &fakeStore{}
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents?field=vendor", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if store.listCalls != 0 {
		t.Errorf("listCalls = %d, want 0 (must reject before querying the store)", store.listCalls)
	}
}

// TestList_FilterOpContains_MatchesSubstringCaseInsensitively covers the
// "contains" operator's happy path against the handler/fakeStore: a value
// that is a case-insensitive substring of the field matches, and a value
// that never appears in the field does not.
func TestList_FilterOpContains_MatchesSubstringCaseInsensitively(t *testing.T) {
	store := &fakeStore{}
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "a.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Acme Corporation"}},
		&Document{ID: 2, Filename: "b.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Globex Inc"}},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	// "corp" is a case-insensitive substring of "Acme Corporation" only.
	req := httptest.NewRequest(http.MethodGet, "/documents?field=vendor&value=corp&op=contains", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	docs := decodeDocumentList(t, rec)
	if len(docs) != 1 || docs[0].ID != 1 {
		t.Fatalf("got %v, want exactly document 1 (vendor contains %q case-insensitively)", docs, "corp")
	}
}

// TestList_FilterOpContains_NoMatch covers the "contains" operator's
// no-match case: a value absent from every document's field returns an
// empty list, not an error.
func TestList_FilterOpContains_NoMatch(t *testing.T) {
	store := &fakeStore{}
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "a.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Acme Corporation"}},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents?field=vendor&value=Nonexistent&op=contains", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	docs := decodeDocumentList(t, rec)
	if len(docs) != 0 {
		t.Errorf("got %d documents, want 0 for a \"contains\" filter with no matches", len(docs))
	}
}

// TestList_FilterOpGt_NumericComparisonIncludesAndExcludes covers the "gt"
// operator: a free-text amount field (e.g. "$4,756.54") is compared
// numerically after stripping non-numeric characters, correctly including
// rows above the threshold and excluding rows at or below it.
func TestList_FilterOpGt_NumericComparisonIncludesAndExcludes(t *testing.T) {
	store := &fakeStore{}
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "high.pdf", Status: StatusReady, Fields: map[string]string{"total": "$4,756.54"}},
		&Document{ID: 2, Filename: "low.pdf", Status: StatusReady, Fields: map[string]string{"total": "$50.00"}},
		&Document{ID: 3, Filename: "equal.pdf", Status: StatusReady, Fields: map[string]string{"total": "$100.00"}},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents?field=total&value=100&op=gt", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	docs := decodeDocumentList(t, rec)
	if len(docs) != 1 || docs[0].ID != 1 {
		t.Fatalf("got %v, want exactly document 1 (total > 100, equal.pdf and low.pdf excluded)", docs)
	}
}

// TestList_FilterOpLt_NumericComparisonIncludesAndExcludes covers the "lt"
// operator's symmetric case to Gt above, and also covers the best-effort
// behavior for a field value that isn't numeric-parseable even after
// stripping (e.g. a date-like string): that row is excluded from the
// comparison, not treated as an error.
func TestList_FilterOpLt_NumericComparisonIncludesAndExcludes(t *testing.T) {
	store := &fakeStore{}
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "low.pdf", Status: StatusReady, Fields: map[string]string{"total": "$50.00"}},
		&Document{ID: 2, Filename: "high.pdf", Status: StatusReady, Fields: map[string]string{"total": "$4,756.54"}},
		&Document{ID: 3, Filename: "unparseable.pdf", Status: StatusReady, Fields: map[string]string{"total": "2024-01-15"}},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents?field=total&value=100&op=lt", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	docs := decodeDocumentList(t, rec)
	if len(docs) != 1 || docs[0].ID != 1 {
		t.Fatalf("got %v, want exactly document 1 (total < 100; the date-like unparseable value must be excluded, not erroring)", docs)
	}
}

// TestList_FilterOpEqDefault_BackwardCompatible covers backward
// compatibility: omitting ?op= entirely behaves identically to the
// pre-?op= exact-match filter (the original TestList_FilterByFieldValue_
// ReturnsOnlyMatchingDocuments scenario, asserted again here to pin the
// default explicitly against FilterOp).
func TestList_FilterOpEqDefault_BackwardCompatible(t *testing.T) {
	store := &fakeStore{}
	store.docs = append(store.docs,
		&Document{ID: 1, Filename: "acme.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Acme"}},
		&Document{ID: 2, Filename: "acme-corp.pdf", Status: StatusReady, Fields: map[string]string{"vendor": "Acme Corp"}},
	)
	h := newTestHandler(store, succeedingExtractionClient())

	// No ?op= given at all -- must behave as exact match, not a substring
	// match against "Acme Corp" too.
	req := httptest.NewRequest(http.MethodGet, "/documents?field=vendor&value=Acme", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	docs := decodeDocumentList(t, rec)
	if len(docs) != 1 || docs[0].ID != 1 {
		t.Fatalf("got %v, want exactly document 1 (default op must be exact match, not contains)", docs)
	}
}

// TestList_FilterOpInvalid_Rejected covers the client-error path: an
// unrecognized ?op= value is a 400, not silently ignored or defaulted.
func TestList_FilterOpInvalid_Rejected(t *testing.T) {
	store := &fakeStore{}
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents?field=vendor&value=Acme&op=bogus", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if store.listCalls != 0 {
		t.Errorf("listCalls = %d, want 0 (must reject before querying the store)", store.listCalls)
	}
}

// TestList_FilterOpWithoutFieldValue_Rejected covers the client-error path:
// ?op= given without ?field=/?value= has nothing to apply to, so it is
// rejected the same way a lone ?field= without ?value= is.
func TestList_FilterOpWithoutFieldValue_Rejected(t *testing.T) {
	store := &fakeStore{}
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents?op=contains", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if store.listCalls != 0 {
		t.Errorf("listCalls = %d, want 0 (must reject before querying the store)", store.listCalls)
	}
}

// TestParseListParams_Op covers ParseListParams's ?op= validation directly
// (rather than through the handler): every valid operator is accepted and
// parsed onto FilterOp, an unrecognized value is rejected, an omitted ?op=
// defaults FilterOp to "eq", and ?op= given without ?field=/?value= is
// rejected.
func TestParseListParams_Op(t *testing.T) {
	validOps := []string{"eq", "contains", "gt", "gte", "lt", "lte"}
	for _, op := range validOps {
		t.Run("valid_"+op, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/documents?field=vendor&value=Acme&op="+op, nil)
			params, err := ParseListParams(req)
			if err != nil {
				t.Fatalf("ParseListParams() unexpected error for op=%q: %v", op, err)
			}
			if params.FilterOp != op {
				t.Errorf("FilterOp = %q, want %q", params.FilterOp, op)
			}
		})
	}

	t.Run("invalid_op_rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/documents?field=vendor&value=Acme&op=notarealop", nil)
		if _, err := ParseListParams(req); err == nil {
			t.Fatal("ParseListParams() expected an error for an unrecognized op, got nil")
		}
	})

	t.Run("omitted_op_defaults_to_eq", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/documents?field=vendor&value=Acme", nil)
		params, err := ParseListParams(req)
		if err != nil {
			t.Fatalf("ParseListParams() unexpected error: %v", err)
		}
		if params.FilterOp != "eq" {
			t.Errorf("FilterOp = %q, want %q (default when ?op= is omitted)", params.FilterOp, "eq")
		}
	})

	t.Run("op_without_field_value_rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/documents?op=contains", nil)
		if _, err := ParseListParams(req); err == nil {
			t.Fatal("ParseListParams() expected an error for op given without field/value, got nil")
		}
	})
}

// TestList_EmptyStore_ReturnsEmptyList covers the edge case: no documents
// uploaded yet returns an empty (non-null) list, not an error.
func TestList_EmptyStore_ReturnsEmptyList(t *testing.T) {
	store := &fakeStore{}
	h := newTestHandler(store, succeedingExtractionClient())

	req := httptest.NewRequest(http.MethodGet, "/documents", nil)
	rec := httptest.NewRecorder()
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, `"documents":[]`) {
		t.Errorf("body = %s, want an empty (non-null) documents array", body)
	}
}
