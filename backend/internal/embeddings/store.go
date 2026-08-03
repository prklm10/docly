package embeddings

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
)

// Chunk pairs a chunk's text content with its embedding vector, ready to
// persist via ChunkStore.SaveChunks. Embedding is a plain []float32 (not a
// pgvector.Vector) so this type has no pgvector import dependency at the
// call site (documents/handler.go) — Store wraps it in
// pgvector.NewVector(...) internally when it builds the INSERT.
type Chunk struct {
	Content   string
	Embedding []float32
}

// SimilarChunk is one row of a similarity-query result: a chunk's content,
// which document it belongs to, and its cosine distance from the query
// vector (lower is more similar). U6 (Q&A, not yet implemented) will use
// this to build retrieval context and citations; it is defined here because
// it belongs to the embeddings/chunks data-access layer this package owns.
type SimilarChunk struct {
	DocumentID int64
	Content    string
	Distance   float64
}

// ChunkStore is the persistence dependency the embeddings pipeline needs.
// Store (below) is the concrete implementation backed by *pgxpool.Pool;
// documents handler tests substitute an in-memory fake against this
// interface, mirroring documents.DocumentStore's fake-for-tests pattern (no
// live Postgres instance is available in this sandbox).
type ChunkStore interface {
	// SaveChunks persists all of chunks for documentID in one all-or-nothing
	// operation: per the plan, a failure partway through must not leave a
	// partial set of chunks in the table. chunk_index is assigned as each
	// chunk's position in the slice (0-based), matching ChunkText's output
	// order.
	SaveChunks(ctx context.Context, documentID int64, chunks []Chunk) error

	// SimilarChunks runs a pgvector cosine-distance similarity query
	// (`ORDER BY embedding <=> $1 LIMIT k`) and returns the closest limit
	// chunks across all documents, ordered nearest-first. U6 will call this
	// with an embedded question; it is not wired to any HTTP endpoint yet.
	SimilarChunks(ctx context.Context, queryEmbedding []float32, limit int) ([]SimilarChunk, error)
}

// Store persists chunk rows against Postgres via pgx + pgvector-go's pgx
// adapter (github.com/pgvector/pgvector-go/pgx, registered as a pool
// AfterConnect hook in internal/db.NewPool).
type Store struct {
	pool *pgxpool.Pool
}

// NewStore builds a Store backed by the given pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

var _ ChunkStore = (*Store)(nil)

// SaveChunks implements ChunkStore.
//
// Every chunk's embedding dimension is validated against Dimensions before
// any row is inserted — an unexpected dimension is a clear, named error
// here, not a silent/obscure pgvector insert failure discovered only after
// some rows already landed. Any of the document's existing chunk rows are
// deleted before the new batch is inserted, all inside one transaction, so
// a retry (e.g. POST /documents/{id}/retry re-running the embeddings stage)
// replaces the prior chunk set rather than appending a second copy of it
// alongside the first — see Finding 1: without this delete, a retry after a
// partial earlier success (chunks persisted, but the final status update
// failing) would permanently duplicate that document's Q&A retrieval
// content. A mid-batch failure (validation, the delete, or a later DB
// error) still leaves no partial chunk set for the document, since nothing
// commits until the end.
func (s *Store) SaveChunks(ctx context.Context, documentID int64, chunks []Chunk) error {
	if len(chunks) == 0 {
		return fmt.Errorf("embeddings: no chunks to save for document %d", documentID)
	}

	for i, c := range chunks {
		if len(c.Embedding) != Dimensions {
			return fmt.Errorf("embeddings: chunk %d for document %d has embedding dimension %d, want %d",
				i, documentID, len(c.Embedding), Dimensions)
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("embeddings: beginning transaction to save chunks for document %d: %w", documentID, err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op once Commit succeeds

	if _, err := tx.Exec(ctx, `DELETE FROM chunks WHERE document_id = $1`, documentID); err != nil {
		return fmt.Errorf("embeddings: deleting prior chunks for document %d: %w", documentID, err)
	}

	const q = `
		INSERT INTO chunks (document_id, content, embedding, chunk_index)
		VALUES ($1, $2, $3, $4)`

	for i, c := range chunks {
		vec := pgvector.NewVector(c.Embedding)
		if _, err := tx.Exec(ctx, q, documentID, c.Content, vec, i); err != nil {
			return fmt.Errorf("embeddings: inserting chunk %d for document %d: %w", i, documentID, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("embeddings: committing chunks for document %d: %w", documentID, err)
	}

	return nil
}

// SimilarChunks implements ChunkStore.
func (s *Store) SimilarChunks(ctx context.Context, queryEmbedding []float32, limit int) ([]SimilarChunk, error) {
	vec := pgvector.NewVector(queryEmbedding)

	const q = `
		SELECT document_id, content, embedding <=> $1 AS distance
		FROM chunks
		ORDER BY embedding <=> $1
		LIMIT $2`

	rows, err := s.pool.Query(ctx, q, vec, limit)
	if err != nil {
		return nil, fmt.Errorf("embeddings: querying similar chunks: %w", err)
	}
	defer rows.Close()

	var results []SimilarChunk
	for rows.Next() {
		var r SimilarChunk
		if err := rows.Scan(&r.DocumentID, &r.Content, &r.Distance); err != nil {
			return nil, fmt.Errorf("embeddings: scanning similar chunk row: %w", err)
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("embeddings: iterating similar chunk rows: %w", err)
	}

	return results, nil
}
