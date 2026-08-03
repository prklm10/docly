package qa

import (
	"context"
	"errors"
	"testing"

	"backend/internal/embeddings"
)

// fakeEmbedder is an in-memory embeddings.Client used so qa package tests
// can run without a live OpenAI API key (none is available in this
// sandbox). It embeds every input to the same canned vector (or returns a
// canned error), and records how many times it was called.
type fakeEmbedder struct {
	calls  int
	vector []float32
	err    error
}

func (f *fakeEmbedder) Embed(_ context.Context, inputs []string) ([][]float32, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	vec := f.vector
	if vec == nil {
		vec = make([]float32, embeddings.Dimensions)
	}
	vectors := make([][]float32, len(inputs))
	for i := range vectors {
		vectors[i] = vec
	}
	return vectors, nil
}

var _ embeddings.Client = (*fakeEmbedder)(nil)

// fakeChunkStore is an in-memory embeddings.ChunkStore used so qa package
// tests can run without a live Postgres instance (none is available in this
// sandbox). Only SimilarChunks is exercised by the qa package; SaveChunks is
// a no-op stub to satisfy the interface.
type fakeChunkStore struct {
	calls     int
	lastLimit int
	chunks    []embeddings.SimilarChunk
	err       error
}

func (f *fakeChunkStore) SaveChunks(_ context.Context, _ int64, _ []embeddings.Chunk) error {
	return nil
}

func (f *fakeChunkStore) SimilarChunks(_ context.Context, _ []float32, limit int) ([]embeddings.SimilarChunk, error) {
	f.calls++
	f.lastLimit = limit
	if f.err != nil {
		return nil, f.err
	}
	return f.chunks, nil
}

var _ embeddings.ChunkStore = (*fakeChunkStore)(nil)

// TestRetrieve_ZeroRows_ShortCircuits covers the edge case (Covers R12): an
// empty corpus (SimilarChunks returns zero rows) must short-circuit directly
// to NoMatchEmptyCorpus, before any distance comparison — there is no
// closest-chunk distance to compare in this case.
func TestRetrieve_ZeroRows_ShortCircuits(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{chunks: nil}

	result, reason, err := Retrieve(context.Background(), embedder, store, "any question", 5)
	if err != nil {
		t.Fatalf("Retrieve() unexpected error: %v", err)
	}
	if result != nil {
		t.Fatalf("Retrieve() result = %+v, want nil for zero-rows case", result)
	}
	if reason != NoMatchEmptyCorpus {
		t.Errorf("Retrieve() reason = %q, want %q", reason, NoMatchEmptyCorpus)
	}
	if embedder.calls != 1 {
		t.Errorf("embedder.calls = %d, want 1 (question must still be embedded before the DB query)", embedder.calls)
	}
}

// TestRetrieve_AboveThreshold covers: a non-empty corpus whose closest chunk
// exceeds DistanceThreshold must return NoMatchAboveThreshold without a
// fabricated result.
func TestRetrieve_AboveThreshold(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{
		chunks: []embeddings.SimilarChunk{
			{DocumentID: 1, Content: "far away content", Distance: DistanceThreshold + 0.5},
		},
	}

	result, reason, err := Retrieve(context.Background(), embedder, store, "out of domain question", 5)
	if err != nil {
		t.Fatalf("Retrieve() unexpected error: %v", err)
	}
	if result != nil {
		t.Fatalf("Retrieve() result = %+v, want nil for above-threshold case", result)
	}
	if reason != NoMatchAboveThreshold {
		t.Errorf("Retrieve() reason = %q, want %q", reason, NoMatchAboveThreshold)
	}
}

// TestRetrieve_WithinThreshold_ReturnsChunks covers the happy path: a
// non-empty corpus whose closest chunk is within DistanceThreshold returns
// all retrieved chunks and no no-match reason.
func TestRetrieve_WithinThreshold_ReturnsChunks(t *testing.T) {
	embedder := &fakeEmbedder{}
	want := []embeddings.SimilarChunk{
		{DocumentID: 1, Content: "closest chunk", Distance: 0.05},
		{DocumentID: 2, Content: "second closest chunk", Distance: 0.2},
	}
	store := &fakeChunkStore{chunks: want}

	result, reason, err := Retrieve(context.Background(), embedder, store, "a targeted question", 5)
	if err != nil {
		t.Fatalf("Retrieve() unexpected error: %v", err)
	}
	if reason != noMatchNone {
		t.Fatalf("Retrieve() reason = %q, want no no-match reason", reason)
	}
	if result == nil {
		t.Fatal("Retrieve() result = nil, want a non-nil RetrievalResult")
	}
	if len(result.Chunks) != len(want) {
		t.Fatalf("Retrieve() Chunks = %+v, want %+v", result.Chunks, want)
	}
}

// TestRetrieve_DefaultsTopK covers: a non-positive topK falls back to
// DefaultTopK rather than being passed through as an invalid LIMIT.
func TestRetrieve_DefaultsTopK(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{chunks: []embeddings.SimilarChunk{{DocumentID: 1, Content: "x", Distance: 0.01}}}

	if _, _, err := Retrieve(context.Background(), embedder, store, "question", 0); err != nil {
		t.Fatalf("Retrieve() with topK=0 unexpected error: %v", err)
	}
	if store.calls != 1 {
		t.Errorf("store.calls = %d, want 1", store.calls)
	}
	if store.lastLimit != DefaultTopK {
		t.Errorf("store.lastLimit = %d, want %d (DefaultTopK) to have been passed through when topK<=0", store.lastLimit, DefaultTopK)
	}
}

// TestRetrieve_EmbedError covers the error path: an embedding failure must
// surface as a wrapped error, and the chunk store must never be queried.
func TestRetrieve_EmbedError(t *testing.T) {
	embedder := &fakeEmbedder{err: errors.New("embeddings api unavailable")}
	store := &fakeChunkStore{}

	_, _, err := Retrieve(context.Background(), embedder, store, "question", 5)
	if err == nil {
		t.Fatal("Retrieve() expected an error when embedding fails, got nil")
	}
	if store.calls != 0 {
		t.Errorf("store.calls = %d, want 0 (must not query chunks after an embedding failure)", store.calls)
	}
}

// TestRetrieve_StoreError covers the error path: a similarity-query failure
// must surface as a wrapped error, not a silent empty result.
func TestRetrieve_StoreError(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{err: errors.New("db unavailable")}

	_, _, err := Retrieve(context.Background(), embedder, store, "question", 5)
	if err == nil {
		t.Fatal("Retrieve() expected an error when the similarity query fails, got nil")
	}
}
