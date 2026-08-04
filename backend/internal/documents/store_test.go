package documents

import (
	"context"
	"os"
	"testing"
	"time"

	"backend/internal/db"
)

// setUpLiveStore is shared setup for the live-database integration tests
// below: connects to DATABASE_URL, applies the schema migration (matching
// TestMigrationIdempotent's and embeddings/store_test.go's pattern, since
// this sandbox has no live Postgres+pgvector instance available by
// default), and returns a ready Store along with a cleanup func. Skips the
// calling test gracefully when DATABASE_URL is unset, matching
// internal/db/pool_test.go's and internal/embeddings/store_test.go's
// established pattern for tests that need a real connection.
func setUpLiveStore(t *testing.T) (*Store, context.Context) {
	t.Helper()

	connString := os.Getenv("DATABASE_URL")
	if connString == "" {
		t.Skip("DATABASE_URL not set; skipping live-database integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	pool, err := db.NewPool(ctx, connString)
	if err != nil {
		t.Fatalf("db.NewPool() returned error against live DATABASE_URL: %v", err)
	}
	t.Cleanup(pool.Close)

	migrationSQL, err := os.ReadFile("../../migrations/0001_init.sql")
	if err != nil {
		t.Fatalf("reading migration file: %v", err)
	}
	if _, err := pool.Exec(ctx, string(migrationSQL)); err != nil {
		t.Fatalf("applying migration: %v", err)
	}

	return NewStore(pool), ctx
}

// insertLiveDoc inserts a documents row directly (bypassing the Store's
// insert helpers, which don't accept a fields map) with the given fields,
// and registers cleanup to delete it afterward. Used by the live
// ListDocuments SQL tests below, which need rows with specific fields
// values already set.
func insertLiveDoc(t *testing.T, ctx context.Context, s *Store, filename string, fields map[string]string) int64 {
	t.Helper()

	var id int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO documents (filename, status, raw_text, fields)
		VALUES ($1, $2, $3, $4)
		RETURNING id`, filename, StatusReady, "test content", fields).Scan(&id)
	if err != nil {
		t.Fatalf("inserting test document %q: %v", filename, err)
	}
	t.Cleanup(func() {
		if _, err := s.pool.Exec(context.Background(), `DELETE FROM documents WHERE id = $1`, id); err != nil {
			t.Errorf("cleaning up test document %d: %v", id, err)
		}
	})
	return id
}

// TestStore_ListDocuments_FilterOpContains_Integration is the live-database
// integration test proving the "contains" operator's actual SQL (fields->>$1
// ILIKE '%' || $2 || '%') behaves as documented: a case-insensitive
// substring match includes a document whose field contains the value
// anywhere, and excludes one that doesn't contain it at all.
func TestStore_ListDocuments_FilterOpContains_Integration(t *testing.T) {
	s, ctx := setUpLiveStore(t)

	matchID := insertLiveDoc(t, ctx, s, "contains-match.txt", map[string]string{"vendor": "Acme Corporation"})
	otherID := insertLiveDoc(t, ctx, s, "contains-other.txt", map[string]string{"vendor": "Globex Inc"})

	docs, err := s.ListDocuments(ctx, ListParams{
		FilterField: "vendor",
		FilterValue: "corp", // lowercase, mid-string -- proves case-insensitivity and substring (not prefix/suffix only)
		FilterOp:    "contains",
		SortField:   "id",
	})
	if err != nil {
		t.Fatalf("ListDocuments() unexpected error: %v", err)
	}

	byID := map[int64]bool{}
	for _, d := range docs {
		byID[d.ID] = true
	}
	if !byID[matchID] {
		t.Errorf("ListDocuments(contains, %q) missing document %d (vendor=%q should match)", "corp", matchID, "Acme Corporation")
	}
	if byID[otherID] {
		t.Errorf("ListDocuments(contains, %q) unexpectedly included document %d (vendor=%q should not match)", "corp", otherID, "Globex Inc")
	}
}

// TestStore_ListDocuments_FilterOpGtLt_Integration is the live-database
// integration test proving the numeric operators' actual SQL (regexp_replace
// + regex-validity guard + ::numeric cast, see numericCleanupExpr in
// store.go) behaves as documented against free-text field values:
//   - "gt" and "lt" correctly include/exclude rows relative to the
//     threshold after stripping currency symbols/commas from both sides.
//   - A row whose field value isn't numeric-parseable even after stripping
//     (a date-like string, chosen because it's exactly the case where a
//     naive NULLIF-only implementation would make the whole query error
//     instead of excluding the row -- see numericCleanupExpr's doc comment)
//     is excluded from both comparisons, not treated as an error.
func TestStore_ListDocuments_FilterOpGtLt_Integration(t *testing.T) {
	s, ctx := setUpLiveStore(t)

	highID := insertLiveDoc(t, ctx, s, "gtlt-high.txt", map[string]string{"total": "$4,756.54"})
	lowID := insertLiveDoc(t, ctx, s, "gtlt-low.txt", map[string]string{"total": "$50.00"})
	unparseableID := insertLiveDoc(t, ctx, s, "gtlt-unparseable.txt", map[string]string{"total": "2024-01-15"})

	gtDocs, err := s.ListDocuments(ctx, ListParams{
		FilterField: "total",
		FilterValue: "100",
		FilterOp:    "gt",
		SortField:   "id",
	})
	if err != nil {
		t.Fatalf("ListDocuments(gt) unexpected error: %v", err)
	}
	gtIDs := map[int64]bool{}
	for _, d := range gtDocs {
		gtIDs[d.ID] = true
	}
	if !gtIDs[highID] {
		t.Errorf("ListDocuments(gt, 100) missing document %d (total=$4,756.54 > 100)", highID)
	}
	if gtIDs[lowID] {
		t.Errorf("ListDocuments(gt, 100) unexpectedly included document %d (total=$50.00 is not > 100)", lowID)
	}
	if gtIDs[unparseableID] {
		t.Errorf("ListDocuments(gt, 100) unexpectedly included document %d (total=%q is not numeric-parseable, must be excluded)", unparseableID, "2024-01-15")
	}

	ltDocs, err := s.ListDocuments(ctx, ListParams{
		FilterField: "total",
		FilterValue: "100",
		FilterOp:    "lt",
		SortField:   "id",
	})
	if err != nil {
		t.Fatalf("ListDocuments(lt) unexpectedly errored (this is exactly the failure mode a naive NULLIF-only numeric cleanup would hit on the date-like unparseable value -- it must instead evaluate to SQL NULL and be excluded): %v", err)
	}
	ltIDs := map[int64]bool{}
	for _, d := range ltDocs {
		ltIDs[d.ID] = true
	}
	if !ltIDs[lowID] {
		t.Errorf("ListDocuments(lt, 100) missing document %d (total=$50.00 < 100)", lowID)
	}
	if ltIDs[highID] {
		t.Errorf("ListDocuments(lt, 100) unexpectedly included document %d (total=$4,756.54 is not < 100)", highID)
	}
	if ltIDs[unparseableID] {
		t.Errorf("ListDocuments(lt, 100) unexpectedly included document %d (total=%q is not numeric-parseable, must be excluded, not errored or matched)", unparseableID, "2024-01-15")
	}
}

// TestStore_ListDocuments_FilterOpEq_BackwardCompatible_Integration is the
// live-database integration test pinning the "eq" operator's SQL
// (fields->>$1 = $2) as byte-for-byte unchanged behavior: exact,
// case-sensitive match only, proven against a live Postgres instance rather
// than only the in-memory fake.
func TestStore_ListDocuments_FilterOpEq_BackwardCompatible_Integration(t *testing.T) {
	s, ctx := setUpLiveStore(t)

	exactID := insertLiveDoc(t, ctx, s, "eq-exact.txt", map[string]string{"vendor": "Acme"})
	caseID := insertLiveDoc(t, ctx, s, "eq-case.txt", map[string]string{"vendor": "acme"})
	substrID := insertLiveDoc(t, ctx, s, "eq-substr.txt", map[string]string{"vendor": "Acme Corp"})

	docs, err := s.ListDocuments(ctx, ListParams{
		FilterField: "vendor",
		FilterValue: "Acme",
		FilterOp:    "eq",
		SortField:   "id",
	})
	if err != nil {
		t.Fatalf("ListDocuments() unexpected error: %v", err)
	}

	byID := map[int64]bool{}
	for _, d := range docs {
		byID[d.ID] = true
	}
	if !byID[exactID] {
		t.Errorf("ListDocuments(eq, %q) missing the exact-match document %d", "Acme", exactID)
	}
	if byID[caseID] {
		t.Errorf("ListDocuments(eq, %q) unexpectedly matched a different-case document %d (%q) -- eq must stay case-sensitive", "Acme", caseID, "acme")
	}
	if byID[substrID] {
		t.Errorf("ListDocuments(eq, %q) unexpectedly matched a superstring document %d (%q) -- eq must not become a substring match", "Acme", substrID, "Acme Corp")
	}
}
