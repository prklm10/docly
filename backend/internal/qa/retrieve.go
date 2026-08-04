// Package qa implements the natural-language Q&A (RAG) endpoint: embed a
// question, retrieve the closest chunks via pgvector similarity search
// (embeddings.ChunkStore, built in U4), and either synthesize a cited answer
// or explicitly report that no relevant documents were found.
//
// The package is split per the plan: retrieve.go owns embedding the
// question and the retrieval-stage no-match checks (this file); synthesize.go
// owns the secondary LLM grounding check and answer synthesis; handler.go
// wires both into the POST /query HTTP handler.
package qa

import (
	"context"
	"fmt"
	"log"

	"backend/internal/embeddings"
)

// DefaultTopK is the number of nearest chunks retrieved per question, per
// the plan's "top-k, e.g. k=5" guidance.
const DefaultTopK = 5

// DistanceThreshold is the maximum cosine distance (pgvector's `<=>`
// operator, as used by embeddings.Store.SimilarChunks) the single closest
// retrieved chunk may have before the corpus is treated as having no
// relevant documents for the question (R12), short-circuiting before any
// LLM call.
//
// This value was originally carried over unchanged from the prior
// OpenAI-based client (text-embedding-3-small) at 0.35, and that turned out
// to be materially too tight for gemini-embedding-001: real-world testing
// after the Gemini migration showed short, legitimately-relevant questions
// (e.g. "What is the monthly retainer fee?" against a document that answers
// it) landing just above 0.35 and getting incorrectly rejected as
// out-of-corpus, while a more verbosely-phrased version of the identical
// question landed under it. gemini-embedding-001's distance distribution is
// evidently wider/shifted relative to text-embedding-3-small's.
//
// 0.75 is a deliberately loose value chosen to stop this threshold from
// being the thing that rejects legitimate questions: it now mostly exists
// to short-circuit obviously-nothing-in-the-corpus cases (an empty/tiny
// corpus, or a question embedding nowhere near anything stored) before
// spending an LLM call. The real semantic gate against actually-irrelevant
// questions that happen to embed within range is the secondary LLM
// grounding check in synthesize.go, not this constant — see Retrieve's
// caller in handler.go. Retrieve logs the closest chunk's actual distance
// for every query (see below) specifically so this value can be tightened
// again with real numbers instead of another guess, if the grounding check
// alone proves too permissive in practice.
const DistanceThreshold = 0.75

// NoMatchReason distinguishes why Retrieve found no usable candidate chunks,
// so callers (and tests) can tell the zero-rows short-circuit apart from the
// distance-threshold rejection — the plan is explicit that these are two
// distinct checks run in a fixed order, not one combined check.
type NoMatchReason string

const (
	// noMatchNone is the zero value, meaning Retrieve found a usable
	// candidate set and no-match handling does not apply.
	noMatchNone NoMatchReason = ""

	// NoMatchEmptyCorpus means the similarity query returned zero rows —
	// there were no chunks to compare against at all (e.g. no documents
	// have finished ingest yet). This check runs before any distance
	// comparison, since there is no closest-chunk distance to compare in
	// this case.
	NoMatchEmptyCorpus NoMatchReason = "empty_corpus"

	// NoMatchAboveThreshold means the corpus is non-empty but the closest
	// retrieved chunk's distance exceeded DistanceThreshold.
	NoMatchAboveThreshold NoMatchReason = "above_distance_threshold"
)

// RetrievalResult holds the chunks retrieved for a question that passed both
// retrieval-stage no-match checks (non-empty corpus, closest chunk within
// DistanceThreshold), ready for the grounding check and answer synthesis in
// synthesize.go. It intentionally carries no verdict of its own beyond
// that — the grounding check is a separate, LLM-backed decision.
type RetrievalResult struct {
	Chunks []embeddings.SimilarChunk
}

// Retrieve embeds question using embedder — the same embeddings.Client
// interface and model U4 uses for ingest, so query and chunk vectors are
// comparable — then runs the pgvector similarity search via
// store.SimilarChunks(ctx, questionVector, topK) and applies the two
// retrieval-stage checks from the plan, in order:
//
//  1. Zero rows returned: an empty corpus has no closest-chunk distance to
//     compare, so this short-circuits directly to NoMatchEmptyCorpus before
//     any threshold comparison.
//  2. Non-empty results, but the closest chunk's distance (chunks are
//     already ordered nearest-first by SimilarChunks) exceeds
//     DistanceThreshold: NoMatchAboveThreshold, without ever calling an LLM.
//
// If topK <= 0, DefaultTopK is used. On success (a non-nil *RetrievalResult,
// noMatchNone reason), the caller still owes the corpus a grounding check
// before synthesis — see synthesize.go — Retrieve's job ends at "there is a
// within-threshold candidate set to check."
func Retrieve(ctx context.Context, embedder embeddings.Client, store embeddings.ChunkStore, question string, topK int) (*RetrievalResult, NoMatchReason, error) {
	if topK <= 0 {
		topK = DefaultTopK
	}

	vectors, err := embedder.Embed(ctx, []string{question})
	if err != nil {
		return nil, noMatchNone, fmt.Errorf("qa: embedding question: %w", err)
	}
	if len(vectors) != 1 {
		return nil, noMatchNone, fmt.Errorf("qa: embedding call returned %d vectors for 1 input question", len(vectors))
	}

	chunks, err := store.SimilarChunks(ctx, vectors[0], topK)
	if err != nil {
		return nil, noMatchNone, fmt.Errorf("qa: querying similar chunks: %w", err)
	}

	if len(chunks) == 0 {
		return nil, NoMatchEmptyCorpus, nil
	}

	// Logged unconditionally (not just on rejection) so DistanceThreshold can
	// be tuned from real observed values rather than another guess -- see
	// the constant's doc comment.
	log.Printf("qa: closest chunk distance %.4f for question %q (threshold %.2f)", chunks[0].Distance, question, DistanceThreshold)

	if chunks[0].Distance > DistanceThreshold {
		return nil, NoMatchAboveThreshold, nil
	}

	return &RetrievalResult{Chunks: chunks}, noMatchNone, nil
}
