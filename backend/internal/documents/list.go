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
//     fields[<name>] matches <value>, per ?op= below (default: exact,
//     case-sensitive equality). Both params must be given together; giving
//     only one is a client error (see ParseListParams). Example:
//     ?field=vendor&value=Acme.
//   - ?op=<operator> — how ?value= is compared against fields[<name>].
//     Only meaningful alongside field/value (given without them, it's a
//     client error — same reasoning as field/value needing each other:
//     there is nothing for it to apply to). "eq" (the default when ?op=
//     is omitted) is exact, case-sensitive string equality — the
//     original, sole behavior before ?op= existed, preserved unchanged
//     for backward compatibility. "contains" is a case-insensitive
//     substring match. "gt", "gte", "lt", and "lte" are numeric
//     comparison (>, >=, <, <=) after stripping non-numeric characters
//     from both the stored field value and <value>, so free-text
//     LLM-extracted amounts like "$4,756.54" can be compared numerically.
//     See Store.ListDocuments for exactly how each op is translated to
//     SQL.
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
// the field/value/op filter above, never a status filter).
type ListParams struct {
	FilterField string // empty means no filter applied
	FilterValue string
	FilterOp    string // one of filterOps; "eq" when unset/defaulted
	SortField   string // one of sortableColumns, or an arbitrary fields key
	SortDesc    bool
}

// filterOps is the allowlist of valid ?op= values (see ListParams and
// ParseListParams). "eq" is the default applied when ?op= is omitted,
// matching the pre-?op= exact-match-only behavior exactly.
var filterOps = map[string]bool{
	"eq":       true,
	"contains": true,
	"gt":       true,
	"gte":      true,
	"lt":       true,
	"lte":      true,
}

// defaultFilterOp is applied when ?op= is omitted but ?field=/?value= are
// given — the original exact-match behavior, preserved so every existing
// caller that never passes ?op= keeps behaving identically.
const defaultFilterOp = "eq"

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

// ParseListParams parses and validates the ?field=, ?value=, ?op=, and
// ?sort= query params for GET /documents (see ListParams for the full
// scheme). Returns an error — always safe to surface as an HTTP 400 to the
// client — if field/value are given inconsistently (one without the
// other), ?op= is given without field/value, ?op= is not one of filterOps,
// or sort is malformed.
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

	hasOp := q.Has("op")
	if hasOp && !hasField {
		return ListParams{}, fmt.Errorf("documents: %q query param is only meaningful together with %q and %q", "op", "field", "value")
	}
	op := defaultFilterOp
	if hasOp {
		op = strings.TrimSpace(q.Get("op"))
		if !filterOps[op] {
			return ListParams{}, fmt.Errorf("documents: %q query param %q is not a recognized filter operator", "op", op)
		}
	}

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
		FilterOp:    op,
		SortField:   sortField,
		SortDesc:    sortDesc,
	}, nil
}
