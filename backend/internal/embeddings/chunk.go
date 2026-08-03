// Package embeddings implements U4's chunking + embedding + pgvector-ingest
// pipeline stage: splitting a document's extracted raw text into overlapping
// chunks, embedding them in a single batched OpenAI API call, and persisting
// each chunk + its vector into the chunks table for later retrieval (U6's
// Q&A similarity search).
package embeddings

import "strings"

const (
	// chunkSizeWords is the target chunk size, approximated via word count
	// rather than a real tokenizer dependency (per the plan's Key Technical
	// Decisions: "approximate via word/character count if you don't want a
	// tokenizer dependency"). English prose averages roughly 0.75 words per
	// GPT-style token (~1.3 tokens/word), so 500 words is a deliberately
	// slightly-larger approximation of the plan's "~500 tokens" target —
	// acceptable slack for chunk sizing, and documented here so the
	// approximation is explicit rather than silently inaccurate.
	chunkSizeWords = 500

	// chunkOverlapWords approximates the plan's "~50 token" overlap target
	// using the same word-count approximation as chunkSizeWords.
	chunkOverlapWords = 50
)

// ChunkText splits text into overlapping chunks of approximately
// chunkSizeWords words each, with chunkOverlapWords of overlap between
// consecutive chunks, approximating the plan's ~500-token/~50-token-overlap
// target via whitespace-delimited word count (see chunkSizeWords doc).
//
// Chunking is whitespace-based: text is split into words via strings.Fields
// (which also collapses runs of whitespace/newlines), and chunks are
// reconstructed by joining consecutive words with a single space. This means
// original formatting (newlines, multiple spaces) is not preserved in chunk
// content — an accepted trade-off, since chunks exist to be embedded for
// semantic search, not rendered back to a user.
//
// ChunkText always returns at least one chunk for any input, including
// empty or all-whitespace text (a single chunk with empty/short content) —
// per the plan, a document must never produce zero chunks, since the
// embeddings pipeline treats zero chunks as a failure to be caught upstream,
// not silently skipped here.
func ChunkText(text string) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		// No words at all (empty or all-whitespace text): still produce
		// exactly one chunk so the pipeline has something to embed and
		// persist, per the plan's "never zero chunks" requirement.
		return []string{strings.TrimSpace(text)}
	}

	step := chunkSizeWords - chunkOverlapWords
	if step <= 0 {
		// Defensive: only reachable if the constants above are misconfigured
		// (overlap >= size), which would otherwise loop forever or re-emit
		// the same window. Fall back to non-overlapping chunks.
		step = chunkSizeWords
	}

	var chunks []string
	for start := 0; start < len(words); start += step {
		end := start + chunkSizeWords
		if end > len(words) {
			end = len(words)
		}

		chunks = append(chunks, strings.Join(words[start:end], " "))

		if end == len(words) {
			break
		}
	}

	return chunks
}
