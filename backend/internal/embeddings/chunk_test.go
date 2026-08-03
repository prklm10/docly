package embeddings

import (
	"strconv"
	"strings"
	"testing"
)

// TestChunkText_ShortDocument_ProducesExactlyOneChunk covers the edge case:
// a very short document (well below the ~500-word chunk target) must still
// produce exactly one chunk, never zero.
func TestChunkText_ShortDocument_ProducesExactlyOneChunk(t *testing.T) {
	chunks := ChunkText("Invoice #123. Total due: $42.00.")
	if len(chunks) != 1 {
		t.Fatalf("ChunkText() returned %d chunks, want exactly 1", len(chunks))
	}
	if chunks[0] == "" {
		t.Error("ChunkText() returned an empty chunk for non-empty input")
	}
}

// TestChunkText_EmptyText_ProducesExactlyOneChunk covers a further edge
// case: even empty/all-whitespace text must produce exactly one chunk (per
// the plan, a document must never produce zero chunks) rather than an empty
// slice.
func TestChunkText_EmptyText_ProducesExactlyOneChunk(t *testing.T) {
	for _, text := range []string{"", "   ", "\n\n\t  "} {
		chunks := ChunkText(text)
		if len(chunks) != 1 {
			t.Errorf("ChunkText(%q) returned %d chunks, want exactly 1", text, len(chunks))
		}
	}
}

// TestChunkText_MultiParagraphDocument_ProducesMultipleOverlappingChunks
// covers the happy path: a document with well over chunkSizeWords words
// produces multiple chunks.
func TestChunkText_MultiParagraphDocument_ProducesMultipleOverlappingChunks(t *testing.T) {
	// 1500 words: three times the chunkSizeWords target, so this must split
	// into more than one chunk.
	text := strings.Repeat("word ", 1500)

	chunks := ChunkText(text)
	if len(chunks) <= 1 {
		t.Fatalf("ChunkText() returned %d chunks for a 1500-word document, want >1", len(chunks))
	}

	for i, c := range chunks {
		if strings.TrimSpace(c) == "" {
			t.Errorf("chunk %d is empty", i)
		}
		wordCount := len(strings.Fields(c))
		if wordCount > chunkSizeWords {
			t.Errorf("chunk %d has %d words, want <= %d (chunkSizeWords)", i, wordCount, chunkSizeWords)
		}
	}
}

// TestChunkText_ConsecutiveChunksOverlap verifies consecutive chunks share
// the configured word overlap, so retrieval doesn't lose context at a chunk
// boundary — the plan's "~50-token overlap" requirement, approximated here
// via chunkOverlapWords.
func TestChunkText_ConsecutiveChunksOverlap(t *testing.T) {
	// Build text of distinct, numbered words so we can identify exactly
	// which words land in each chunk.
	words := make([]string, 1200)
	for i := range words {
		words[i] = "w" + strconv.Itoa(i)
	}
	text := strings.Join(words, " ")

	chunks := ChunkText(text)
	if len(chunks) < 2 {
		t.Fatalf("ChunkText() returned %d chunks, want >= 2 to verify overlap", len(chunks))
	}

	for i := 0; i < len(chunks)-1; i++ {
		firstWords := strings.Fields(chunks[i])
		secondWords := strings.Fields(chunks[i+1])

		tailStart := len(firstWords) - chunkOverlapWords
		if tailStart < 0 {
			t.Fatalf("chunk %d has only %d words, shorter than the overlap window (%d)", i, len(firstWords), chunkOverlapWords)
		}
		tail := firstWords[tailStart:]
		head := secondWords[:min(len(secondWords), chunkOverlapWords)]

		if len(tail) != len(head) {
			t.Fatalf("chunk %d tail (%d words) and chunk %d head (%d words) have mismatched overlap lengths", i, len(tail), i+1, len(head))
		}
		for j := range tail {
			if tail[j] != head[j] {
				t.Errorf("chunk %d/%d overlap mismatch at word %d: %q != %q", i, i+1, j, tail[j], head[j])
			}
		}
	}
}
