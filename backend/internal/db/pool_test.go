package db

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestNewPool_Connects is the happy-path test: it connects to a live
// Postgres instance (with the vector extension available) via DATABASE_URL.
//
// There is no live Supabase/Postgres instance available in this sandbox, so
// this test skips gracefully when DATABASE_URL is not set rather than
// failing the suite. To run it for real: point DATABASE_URL at a reachable
// Postgres instance that has (or can CREATE EXTENSION) pgvector, then
// `go test ./internal/db/...`.
func TestNewPool_Connects(t *testing.T) {
	connString := os.Getenv("DATABASE_URL")
	if connString == "" {
		t.Skip("DATABASE_URL not set; skipping live-database test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, connString)
	if err != nil {
		t.Fatalf("NewPool() returned error against live DATABASE_URL: %v", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("pool.Ping() failed after successful NewPool(): %v", err)
	}
}

// TestNewPool_EmptyConnString is the error path: an empty connection string
// must fail clearly and immediately, not hang or return a usable nil pool.
func TestNewPool_EmptyConnString(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, "")
	if err == nil {
		if pool != nil {
			pool.Close()
		}
		t.Fatal("NewPool(\"\") expected an error, got nil")
	}
	if pool != nil {
		t.Fatal("NewPool(\"\") expected a nil pool alongside the error")
	}
}

// TestNewPool_InvalidConnString is the error path for a malformed (but
// non-empty) connection string: ParseConfig should reject it clearly.
func TestNewPool_InvalidConnString(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, "not-a-valid-connection-string://???")
	if err == nil {
		if pool != nil {
			pool.Close()
		}
		t.Fatal("NewPool() with a malformed connection string expected an error, got nil")
	}
	if pool != nil {
		t.Fatal("NewPool() with a malformed connection string expected a nil pool alongside the error")
	}
}

// TestNewPool_UnreachableHost is an error path: a well-formed connection
// string pointing at a host that cannot be reached should fail with a
// wrapped, clear error rather than hanging indefinitely or panicking. Uses
// a short timeout via the context so the test itself stays fast.
func TestNewPool_UnreachableHost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// 203.0.113.0/24 is TEST-NET-3 (RFC 5737): guaranteed non-routable, so
	// this reliably fails fast instead of depending on network flakiness.
	pool, err := NewPool(ctx, "postgres://user:pass@203.0.113.1:5432/testdb?connect_timeout=2")
	if err == nil {
		if pool != nil {
			pool.Close()
		}
		t.Fatal("NewPool() against an unreachable host expected an error, got nil")
	}
	if pool != nil {
		t.Fatal("NewPool() against an unreachable host expected a nil pool alongside the error")
	}
}

// TestMigrationIdempotent documents (and, when a live database is
// available, verifies) that running migrations/0001_init.sql twice against
// the same database does not error. U1 ships the raw SQL migration file
// without a Go-side migration runner (see plan Files list), so this is
// verified here at the SQL level using the pool this package builds.
//
// Manual verification without a live DB (documented per plan's practical
// notes):
//  1. psql "$DATABASE_URL" -f migrations/0001_init.sql
//  2. psql "$DATABASE_URL" -f migrations/0001_init.sql   # run again
//  3. Expect no error on either run — every DDL statement in the file uses
//     IF NOT EXISTS, so the second run is a no-op.
func TestMigrationIdempotent(t *testing.T) {
	connString := os.Getenv("DATABASE_URL")
	if connString == "" {
		t.Skip("DATABASE_URL not set; skipping live-database migration idempotency test")
	}

	migrationSQL, err := os.ReadFile("../../migrations/0001_init.sql")
	if err != nil {
		t.Fatalf("reading migration file: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, connString)
	if err != nil {
		t.Fatalf("NewPool() returned error against live DATABASE_URL: %v", err)
	}
	defer pool.Close()

	if _, err := pool.Exec(ctx, string(migrationSQL)); err != nil {
		t.Fatalf("first migration run failed: %v", err)
	}

	if _, err := pool.Exec(ctx, string(migrationSQL)); err != nil {
		t.Fatalf("second migration run failed (migration is not idempotent): %v", err)
	}
}
