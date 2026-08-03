package documents

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// ErrNotRetryable is returned by DocumentStore.ClaimForRetry when a document
// exists but is not currently status=failed — either because it's status=
// ready, or because another retry call has already claimed it (flipped its
// status to processing) first. See ClaimForRetry's doc comment for why the
// claim is intentionally scoped to status=failed only (Finding 2).
var ErrNotRetryable = errors.New("documents: document is not in a retryable (failed) state")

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

	// ClaimForRetry atomically transitions a document from status=failed to
	// status=processing via a single conditional UPDATE ... WHERE status =
	// 'failed', so that when two POST /documents/{id}/retry requests race on
	// the same document, at most one of them observes its row actually
	// change (and only that one runs the retry pipeline) — Finding 2.
	//
	// The claim is deliberately scoped to status=failed only, not also
	// status=processing: once a document is processing (whether because this
	// call just claimed it, or because an earlier pipeline run is stuck
	// mid-flight), a second concurrent claim attempt must keep failing for as
	// long as it stays processing, or the exact race this method exists to
	// close would reopen the moment the first claim lands (a WHERE clause
	// that still matched status=processing would let every subsequent racer
	// re-"claim" the already-claimed row, since that transition is a no-op).
	// A consequence: a document stuck in status=processing from a past crash
	// (not from a live concurrent claim) is no longer retryable through this
	// endpoint — recovering that case safely would need a lease/heartbeat
	// column this fix does not add; see the retry handler's doc comment.
	//
	// Returns ErrNotFound if no document with id exists, or ErrNotRetryable
	// (with the document's current state, for a useful error message) if the
	// document exists but was not status=failed at claim time.
	ClaimForRetry(ctx context.Context, id int64) (*Document, error)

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

	// ListDocuments returns every document row — each with its current
	// fields and status — optionally filtered to documents whose
	// fields[params.FilterField] equals params.FilterValue exactly, and
	// sorted per params.SortField/SortDesc. This is the GET /documents
	// endpoint's persistence (U5). A status=failed document is never
	// excluded: its error_message stays visible in the result, so a failure
	// is always visible as a row, never silently dropped from the list. See
	// ParseListParams (list.go) for the full query-param scheme this serves.
	//
	// The returned Documents' RawText is always nil: the list view has no
	// use for every row's full extracted text, so it is intentionally not
	// fetched for this endpoint (unlike GetByID and the other
	// single-document paths, which the retry pipeline depends on reading
	// raw_text back from).
	ListDocuments(ctx context.Context, params ListParams) ([]*Document, error)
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

// ClaimForRetry implements DocumentStore.
func (s *Store) ClaimForRetry(ctx context.Context, id int64) (*Document, error) {
	const q = `
		UPDATE documents
		SET status = $1
		WHERE id = $2 AND status = $3
		RETURNING id, filename, status, error_message, raw_text, fields, created_at`

	doc := &Document{}
	err := s.pool.QueryRow(ctx, q, StatusProcessing, id, StatusFailed).Scan(
		&doc.ID, &doc.Filename, &doc.Status, &doc.ErrorMessage, &doc.RawText, &doc.Fields, &doc.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The UPDATE's WHERE didn't match: either id doesn't exist, or
			// the document exists but wasn't status=failed. Disambiguate
			// with a plain read so the caller gets ErrNotFound vs
			// ErrNotRetryable (and, for the latter, the document's actual
			// current state to report back to the client).
			existing, getErr := s.GetByID(ctx, id)
			if getErr != nil {
				return nil, getErr
			}
			return existing, ErrNotRetryable
		}
		return nil, fmt.Errorf("documents: claiming document %d for retry: %w", id, err)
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

// ListDocuments implements DocumentStore.
//
// The optional field/value filter is matched server-side against the JSONB
// fields column via the ->> operator (fields->>$N = $N), per the plan's Key
// Technical Decisions — the simplest approach given the flat key-value
// fields schema, with no separate search index needed at this scale. The
// filter field name is passed as a bound parameter (safe from injection);
// only the sort column, below, is ever interpolated directly into the SQL
// text, and only after being checked against the sortableColumns allowlist.
//
// The sort column is either interpolated directly (when
// isSortableColumn(params.SortField) — safe, since it's checked against the
// sortableColumns allowlist first; a column name cannot itself be a bound
// query parameter) or, for any other name, matched as a JSONB fields lookup
// via a bound parameter (fields->>$N). Either way, a document's id is always
// the final tiebreaker, so the result order is deterministic even when many
// rows share the same sort value.
//
// No WHERE clause ever filters on status, so a status=failed document is
// always included, its error_message intact.
//
// Deliberately omits raw_text from the SELECT list (unlike GetByID/insert/
// the other single-document queries above, which all need it back for the
// retry pipeline): the frontend's list view (Table.tsx) never reads
// raw_text, and every row's full extracted text is otherwise shipped over
// the wire on every list load for no reason. The returned Document.RawText
// is simply left nil here (never scanned) — its `json:"raw_text,omitempty"`
// tag already omits it from the response in that case, so no separate
// response type is needed for this list-only shape.
func (s *Store) ListDocuments(ctx context.Context, params ListParams) ([]*Document, error) {
	var (
		args []interface{}
		q    strings.Builder
	)

	q.WriteString(`SELECT id, filename, status, error_message, fields, created_at FROM documents`)

	if params.FilterField != "" {
		args = append(args, params.FilterField, params.FilterValue)
		fmt.Fprintf(&q, ` WHERE fields->>$%d = $%d`, len(args)-1, len(args))
	}

	var orderExpr string
	if isSortableColumn(params.SortField) {
		orderExpr = params.SortField
	} else {
		args = append(args, params.SortField)
		orderExpr = fmt.Sprintf(`fields->>$%d`, len(args))
	}
	dir := "ASC"
	if params.SortDesc {
		dir = "DESC"
	}
	fmt.Fprintf(&q, ` ORDER BY %s %s, id ASC`, orderExpr, dir)

	rows, err := s.pool.Query(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("documents: listing documents: %w", err)
	}
	defer rows.Close()

	docs := []*Document{}
	for rows.Next() {
		doc := &Document{}
		if err := rows.Scan(
			&doc.ID, &doc.Filename, &doc.Status, &doc.ErrorMessage, &doc.Fields, &doc.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("documents: scanning document row: %w", err)
		}
		docs = append(docs, doc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("documents: iterating document rows: %w", err)
	}

	return docs, nil
}
