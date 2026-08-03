package documents

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Document status values. These match the CHECK constraint on the
// documents.status column in migrations/0001_init.sql.
const (
	StatusProcessing = "processing"
	StatusReady      = "ready"
	StatusFailed     = "failed"
)

// Document mirrors a row of the documents table.
type Document struct {
	ID           int64     `json:"id"`
	Filename     string    `json:"filename"`
	Status       string    `json:"status"`
	ErrorMessage *string   `json:"error_message,omitempty"`
	RawText      *string   `json:"raw_text,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// DocumentStore is the persistence dependency the upload handler needs.
// Store (below) is the concrete implementation backed by *pgxpool.Pool;
// handler tests substitute an in-memory fake against this interface so they
// can run without a live Postgres instance (no live DB is available in this
// sandbox — see internal/db/pool_test.go for the equivalent pattern used
// where a real connection is unavoidable).
type DocumentStore interface {
	// CreateProcessing inserts a new document row with status=processing
	// and the given extracted raw_text — the U2 end state for a successful
	// upload; later units advance the status further.
	CreateProcessing(ctx context.Context, filename, rawText string) (*Document, error)

	// CreateFailed inserts a new document row with status=failed and the
	// given error message, so an extraction failure is always visible as a
	// row rather than silently dropped.
	CreateFailed(ctx context.Context, filename, errMsg string) (*Document, error)
}

// Store persists document rows against Postgres via pgx.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore builds a Store backed by the given pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

var _ DocumentStore = (*Store)(nil)

// CreateProcessing implements DocumentStore.
func (s *Store) CreateProcessing(ctx context.Context, filename, rawText string) (*Document, error) {
	return s.insert(ctx, filename, StatusProcessing, nil, &rawText)
}

// CreateFailed implements DocumentStore.
func (s *Store) CreateFailed(ctx context.Context, filename, errMsg string) (*Document, error) {
	return s.insert(ctx, filename, StatusFailed, &errMsg, nil)
}

func (s *Store) insert(ctx context.Context, filename, status string, errMsg, rawText *string) (*Document, error) {
	const q = `
		INSERT INTO documents (filename, status, error_message, raw_text)
		VALUES ($1, $2, $3, $4)
		RETURNING id, filename, status, error_message, raw_text, created_at`

	doc := &Document{}
	err := s.pool.QueryRow(ctx, q, filename, status, errMsg, rawText).Scan(
		&doc.ID, &doc.Filename, &doc.Status, &doc.ErrorMessage, &doc.RawText, &doc.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("documents: inserting document row: %w", err)
	}

	return doc, nil
}
