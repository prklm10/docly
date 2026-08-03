package embeddings

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"backend/internal/db"
)

// TestSaveChunks_NoChunks_RejectedWithoutTouchingPool covers a defensive
// error path that needs no live database: SaveChunks must reject an empty
// chunk slice before it ever touches the pool (a nil pool proves this —
// the test would panic on a nil-pointer pool.Begin call if validation ran
// after, rather than before, the empty-slice check).
func TestSaveChunks_NoChunks_RejectedWithoutTouchingPool(t *testing.T) {
	s := &Store{pool: nil}
	if err := s.SaveChunks(context.Background(), 1, nil); err == nil {
		t.Fatal("SaveChunks() with zero chunks expected an error, got nil")
	}
}

// TestSaveChunks_WrongDimension_RejectedWithoutTouchingPool covers the
// error path: a chunk with an embedding dimension other than Dimensions
// must be rejected clearly, and — proven here by using a nil pool — before
// any DB call is attempted, not as a silently-obscure pgvector insert
// failure.
func TestSaveChunks_WrongDimension_RejectedWithoutTouchingPool(t *testing.T) {
	s := &Store{pool: nil}
	chunks := []Chunk{
		{Content: "valid dimension chunk", Embedding: make([]float32, Dimensions)},
		{Content: "wrong dimension chunk", Embedding: make([]float32, 42)},
	}

	err := s.SaveChunks(context.Background(), 1, chunks)
	if err == nil {
		t.Fatal("SaveChunks() with a wrong-dimension chunk expected an error, got nil")
	}
	if !strings.Contains(err.Error(), "dimension") {
		t.Errorf("error = %q, want it to mention the dimension mismatch", err.Error())
	}
}

// unitVector builds a Dimensions-length vector that is 1.0 at index and 0
// elsewhere, so cosine distance between two unitVectors at different
// indices is predictable (orthogonal -> distance 1; identical -> distance
// 0), for the similarity-query integration test below.
func unitVector(index int) []float32 {
	v := make([]float32, Dimensions)
	v[index] = 1.0
	return v
}

// TestStore_SaveAndQuerySimilarChunks_Integration is the live-database
// integration test proving the embedding round-trip: chunks saved via
// SaveChunks are retrievable via SimilarChunks against a known-similar
// query vector, and rank ahead of known-dissimilar chunks. There is no live
// Postgres+pgvector instance available in this sandbox, so this test skips
// gracefully when DATABASE_URL is unset, matching internal/db/pool_test.go's
// pattern. To run it for real: point DATABASE_URL at a reachable Postgres
// instance with migrations/0001_init.sql applied (or applicable — this test
// applies it itself, matching TestMigrationIdempotent's pattern), then
// `go test ./internal/embeddings/...`.
func TestStore_SaveAndQuerySimilarChunks_Integration(t *testing.T) {
	connString := os.Getenv("DATABASE_URL")
	if connString == "" {
		t.Skip("DATABASE_URL not set; skipping live-database integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := db.NewPool(ctx, connString)
	if err != nil {
		t.Fatalf("db.NewPool() returned error against live DATABASE_URL: %v", err)
	}
	defer pool.Close()

	migrationSQL, err := os.ReadFile("../../migrations/0001_init.sql")
	if err != nil {
		t.Fatalf("reading migration file: %v", err)
	}
	if _, err := pool.Exec(ctx, string(migrationSQL)); err != nil {
		t.Fatalf("applying migration: %v", err)
	}

	// A chunks row requires a parent documents row (FK, ON DELETE CASCADE —
	// see migrations/0001_init.sql), so create one directly.
	var documentID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO documents (filename, status, raw_text)
		VALUES ($1, $2, $3)
		RETURNING id`, "integration-test.txt", "processing", "test content").Scan(&documentID)
	if err != nil {
		t.Fatalf("inserting test document row: %v", err)
	}
	defer func() {
		if _, err := pool.Exec(ctx, `DELETE FROM documents WHERE id = $1`, documentID); err != nil {
			t.Errorf("cleaning up test document %d: %v", documentID, err)
		}
	}()

	store := NewStore(pool)

	chunks := []Chunk{
		{Content: "closest chunk content", Embedding: unitVector(0)},
		{Content: "orthogonal chunk content", Embedding: unitVector(1)},
	}
	if err := store.SaveChunks(ctx, documentID, chunks); err != nil {
		t.Fatalf("SaveChunks() unexpected error: %v", err)
	}

	// Query with a vector identical to the first chunk's embedding: it must
	// come back as the nearest (distance ~0), ranked ahead of the
	// orthogonal second chunk (cosine distance 1).
	results, err := store.SimilarChunks(ctx, unitVector(0), 2)
	if err != nil {
		t.Fatalf("SimilarChunks() unexpected error: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("SimilarChunks() returned zero results, want at least the two just-saved chunks")
	}

	nearest := results[0]
	if nearest.DocumentID != documentID {
		t.Errorf("nearest result DocumentID = %d, want %d", nearest.DocumentID, documentID)
	}
	if nearest.Content != "closest chunk content" {
		t.Errorf("nearest result Content = %q, want %q", nearest.Content, "closest chunk content")
	}
	if nearest.Distance > 0.01 {
		t.Errorf("nearest result Distance = %v, want ~0 for an identical query vector", nearest.Distance)
	}
}

// TestStore_SaveChunks_RetryReplacesRatherThanAppends is the live-database
// integration test for Finding 1 (P1): retrying a document must replace its
// chunk rows, not duplicate them. Without SaveChunks clearing a document's
// prior chunks first, an earlier attempt that persisted chunks but then
// failed only at the final status update would leave a second, duplicate
// chunk set behind on retry — permanently polluting Q&A retrieval content.
//
// This calls SaveChunks twice for the same document id with two different
// (disjoint) chunk sets and asserts only the second set's rows exist
// afterward — proving the second call replaced rather than appended to the
// first. Skips gracefully when DATABASE_URL is unset, matching this file's
// other live-DB test.
func TestStore_SaveChunks_RetryReplacesRatherThanAppends(t *testing.T) {
	connString := os.Getenv("DATABASE_URL")
	if connString == "" {
		t.Skip("DATABASE_URL not set; skipping live-database integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := db.NewPool(ctx, connString)
	if err != nil {
		t.Fatalf("db.NewPool() returned error against live DATABASE_URL: %v", err)
	}
	defer pool.Close()

	migrationSQL, err := os.ReadFile("../../migrations/0001_init.sql")
	if err != nil {
		t.Fatalf("reading migration file: %v", err)
	}
	if _, err := pool.Exec(ctx, string(migrationSQL)); err != nil {
		t.Fatalf("applying migration: %v", err)
	}

	var documentID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO documents (filename, status, raw_text)
		VALUES ($1, $2, $3)
		RETURNING id`, "retry-test.txt", "processing", "test content").Scan(&documentID)
	if err != nil {
		t.Fatalf("inserting test document row: %v", err)
	}
	defer func() {
		if _, err := pool.Exec(ctx, `DELETE FROM documents WHERE id = $1`, documentID); err != nil {
			t.Errorf("cleaning up test document %d: %v", documentID, err)
		}
	}()

	store := NewStore(pool)

	firstAttempt := []Chunk{
		{Content: "first attempt chunk A", Embedding: unitVector(0)},
		{Content: "first attempt chunk B", Embedding: unitVector(1)},
	}
	if err := store.SaveChunks(ctx, documentID, firstAttempt); err != nil {
		t.Fatalf("SaveChunks() first attempt unexpected error: %v", err)
	}

	// Simulate a retry after the first attempt's chunks landed but a later
	// pipeline step (e.g. the final status update) failed: a second call to
	// SaveChunks for the same document id, with a different chunk set.
	secondAttempt := []Chunk{
		{Content: "second attempt chunk X", Embedding: unitVector(2)},
	}
	if err := store.SaveChunks(ctx, documentID, secondAttempt); err != nil {
		t.Fatalf("SaveChunks() second attempt unexpected error: %v", err)
	}

	rows, err := pool.Query(ctx, `SELECT content FROM chunks WHERE document_id = $1 ORDER BY chunk_index`, documentID)
	if err != nil {
		t.Fatalf("querying chunks for document %d: %v", documentID, err)
	}
	defer rows.Close()

	var contents []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatalf("scanning chunk row: %v", err)
		}
		contents = append(contents, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterating chunk rows: %v", err)
	}

	if len(contents) != len(secondAttempt) {
		t.Fatalf("chunk rows for document %d = %v (%d rows), want exactly the second attempt's %d row(s) — the first attempt's rows must have been replaced, not appended to",
			documentID, contents, len(contents), len(secondAttempt))
	}
	for i, want := range secondAttempt {
		if contents[i] != want.Content {
			t.Errorf("chunk row %d content = %q, want %q", i, contents[i], want.Content)
		}
	}
	for _, c := range contents {
		if strings.Contains(c, "first attempt") {
			t.Errorf("found a first-attempt chunk (%q) still present after retry; SaveChunks must delete prior chunks before inserting the new batch", c)
		}
	}
}
