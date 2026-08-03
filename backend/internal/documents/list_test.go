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
