package documents

import (
	"fmt"
	"net/http"
	"strings"
)

// ListParams holds the optional filter and sort query parameters accepted by
// GET /documents. The query-param scheme is intentionally simple, matching
// the flat key-value fields schema — no separate search index is needed at
// this scale, per the plan's Key Technical Decisions:
//
//   - ?field=<name>&value=<value> — filter to documents whose
//     fields[<name>] equals <value> exactly (case-sensitive). Both params
//     must be given together; giving only one is a client error (see
//     ParseListParams). Example: ?field=vendor&value=Acme.
//   - ?sort=<name> — sort ascending by <name>, which is either one of the
//     top-level document columns (id, filename, status, created_at) or,
//     for any other name, the JSONB fields[<name>] value (compared as
//     text). Prefix with "-" to sort descending, e.g. ?sort=-created_at.
//     Defaults to "-created_at" (newest upload first) when omitted.
//
// A document's status is never used to exclude it from the list — a
// status=failed document always appears, with its error_message intact, so
// a failure stays visible rather than silently dropped (see
// Store.ListDocuments and fakeStore.ListDocuments, both of which apply only
// the field/value filter above, never a status filter).
type ListParams struct {
	FilterField string // empty means no filter applied
	FilterValue string
	SortField   string // one of sortableColumns, or an arbitrary fields key
	SortDesc    bool
}

// sortableColumns are the top-level document columns that may be sorted on
// directly, as opposed to falling through to a fields->>'<name>' JSONB
// lookup. Kept as an explicit allowlist for two reasons: it lets
// Store.ListDocuments build safe SQL (a column name can't be passed as a
// bound query parameter, so it must be checked against a known-safe list
// before being interpolated), and it makes an arbitrary/misspelled ?sort
// value fall through predictably to a fields lookup rather than needing
// special-case rejection.
var sortableColumns = map[string]bool{
	"id":         true,
	"filename":   true,
	"status":     true,
	"created_at": true,
}

// isSortableColumn reports whether name is one of the top-level document
// columns in sortableColumns, as opposed to a JSONB fields key.
func isSortableColumn(name string) bool {
	return sortableColumns[name]
}

// defaultSortField is applied (descending) when the ?sort query param is
// omitted — newest-uploaded-first, the most useful default for a document
// browse table.
const defaultSortField = "created_at"

// ParseListParams parses and validates the ?field=, ?value=, and ?sort=
// query params for GET /documents (see ListParams for the full scheme).
// Returns an error — always safe to surface as an HTTP 400 to the client —
// if field/value are given inconsistently (one without the other) or sort
// is malformed.
func ParseListParams(r *http.Request) (ListParams, error) {
	q := r.URL.Query()

	hasField := q.Has("field")
	hasValue := q.Has("value")
	if hasField != hasValue {
		return ListParams{}, fmt.Errorf("documents: %q and %q query params must be given together", "field", "value")
	}

	field := strings.TrimSpace(q.Get("field"))
	if hasField && field == "" {
		return ListParams{}, fmt.Errorf("documents: %q query param must not be empty", "field")
	}
	// value is intentionally not trimmed: a leading/trailing space is a
	// valid (if unusual) exact-match target against a stored field value.
	value := q.Get("value")

	sortField := strings.TrimSpace(q.Get("sort"))
	sortDesc := false
	switch {
	case sortField == "":
		sortField = defaultSortField
		sortDesc = true
	case strings.HasPrefix(sortField, "-"):
		sortField = strings.TrimPrefix(sortField, "-")
		sortDesc = true
		if sortField == "" {
			return ListParams{}, fmt.Errorf("documents: %q query param must name a field after \"-\"", "sort")
		}
	}

	return ListParams{
		FilterField: field,
		FilterValue: value,
		SortField:   sortField,
		SortDesc:    sortDesc,
	}, nil
}
