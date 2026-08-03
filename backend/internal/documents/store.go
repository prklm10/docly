package documents

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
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
	ID           int64             `json:"id"`
	Filename     string            `json:"filename"`
	Status       string            `json:"status"`
	ErrorMessage *string           `json:"error_message,omitempty"`
	RawText      *string           `json:"raw_text,omitempty"`
	Fields       map[string]string `json:"fields"`
	CreatedAt    time.Time         `json:"created_at"`
}

// ErrNotFound is returned by DocumentStore methods that look up a document
// by id when no row with that id exists.
var ErrNotFound = errors.New("documents: document not found")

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

	// GetByID fetches a single document row by id, returning ErrNotFound if
	// no such row exists. Used by the GET/PATCH fields endpoints and by
	// retry to look up the document's current status and stored raw_text.
	GetByID(ctx context.Context, id int64) (*Document, error)

	// PersistExtractedFields stores the LLM's proposed fields (U3) for a
	// document and moves its status to StatusProcessing, clearing any prior
	// error_message. This covers both a fresh upload (already processing)
	// and a retry from status=failed (recovering it back to processing). It
	// deliberately does NOT set status=ready: per the plan's Key Technical
	// Decisions, only the final pipeline stage (U4, embeddings — not yet
	// implemented) does that, since a document isn't ready for Q&A until it
	// has embeddings too.
	PersistExtractedFields(ctx context.Context, id int64, fields map[string]string) (*Document, error)

	// MarkFailed transitions an existing document row to status=failed with
	// the given error message. Used when a later pipeline stage (U3 field
	// extraction, or U4's embedding stage) fails for a document that already
	// has a row — as opposed to CreateFailed above, used when extraction
	// fails before any row exists yet.
	MarkFailed(ctx context.Context, id int64, errMsg string) (*Document, error)

	// MarkReady transitions an existing document row to status=ready,
	// clearing any prior error_message. This is the handler-owned pipeline's
	// final step (U4): called only after BOTH field extraction (U3) AND
	// chunking/embedding (U4) have succeeded — see the plan's Key Technical
	// Decisions on why status=ready is never set by an intermediate stage.
	MarkReady(ctx context.Context, id int64) (*Document, error)

	// SetFields overwrites a document's fields JSONB column with
	// user-corrected values, without touching its status. This is the
	// PATCH /documents/{id}/fields endpoint's persistence — the resulting
	// value is what's read everywhere downstream (table, filters, Q&A
	// context), per origin R6.
	SetFields(ctx context.Context, id int64, fields map[string]string) (*Document, error)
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
		RETURNING id, filename, status, error_message, raw_text, fields, created_at`

	doc := &Document{}
	err := s.pool.QueryRow(ctx, q, filename, status, errMsg, rawText).Scan(
		&doc.ID, &doc.Filename, &doc.Status, &doc.ErrorMessage, &doc.RawText, &doc.Fields, &doc.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("documents: inserting document row: %w", err)
	}

	return doc, nil
}

// GetByID implements DocumentStore.
func (s *Store) GetByID(ctx context.Context, id int64) (*Document, error) {
	const q = `
		SELECT id, filename, status, error_message, raw_text, fields, created_at
		FROM documents
		WHERE id = $1`

	doc := &Document{}
	err := s.pool.QueryRow(ctx, q, id).Scan(
		&doc.ID, &doc.Filename, &doc.Status, &doc.ErrorMessage, &doc.RawText, &doc.Fields, &doc.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("documents: fetching document %d: %w", id, err)
	}

	return doc, nil
}

// PersistExtractedFields implements DocumentStore.
func (s *Store) PersistExtractedFields(ctx context.Context, id int64, fields map[string]string) (*Document, error) {
	const q = `
		UPDATE documents
		SET fields = $1, status = $2, error_message = NULL
		WHERE id = $3
		RETURNING id, filename, status, error_message, raw_text, fields, created_at`

	doc := &Document{}
	err := s.pool.QueryRow(ctx, q, fields, StatusProcessing, id).Scan(
		&doc.ID, &doc.Filename, &doc.Status, &doc.ErrorMessage, &doc.RawText, &doc.Fields, &doc.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("documents: persisting extracted fields for document %d: %w", id, err)
	}

	return doc, nil
}

// MarkFailed implements DocumentStore.
func (s *Store) MarkFailed(ctx context.Context, id int64, errMsg string) (*Document, error) {
	const q = `
		UPDATE documents
		SET status = $1, error_message = $2
		WHERE id = $3
		RETURNING id, filename, status, error_message, raw_text, fields, created_at`

	doc := &Document{}
	err := s.pool.QueryRow(ctx, q, StatusFailed, errMsg, id).Scan(
		&doc.ID, &doc.Filename, &doc.Status, &doc.ErrorMessage, &doc.RawText, &doc.Fields, &doc.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("documents: marking document %d failed: %w", id, err)
	}

	return doc, nil
}

// MarkReady implements DocumentStore.
func (s *Store) MarkReady(ctx context.Context, id int64) (*Document, error) {
	const q = `
		UPDATE documents
		SET status = $1, error_message = NULL
		WHERE id = $2
		RETURNING id, filename, status, error_message, raw_text, fields, created_at`

	doc := &Document{}
	err := s.pool.QueryRow(ctx, q, StatusReady, id).Scan(
		&doc.ID, &doc.Filename, &doc.Status, &doc.ErrorMessage, &doc.RawText, &doc.Fields, &doc.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("documents: marking document %d ready: %w", id, err)
	}

	return doc, nil
}

// SetFields implements DocumentStore.
func (s *Store) SetFields(ctx context.Context, id int64, fields map[string]string) (*Document, error) {
	const q = `
		UPDATE documents
		SET fields = $1
		WHERE id = $2
		RETURNING id, filename, status, error_message, raw_text, fields, created_at`

	doc := &Document{}
	err := s.pool.QueryRow(ctx, q, fields, id).Scan(
		&doc.ID, &doc.Filename, &doc.Status, &doc.ErrorMessage, &doc.RawText, &doc.Fields, &doc.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("documents: setting fields for document %d: %w", id, err)
	}

	return doc, nil
}
