package qa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"

	"backend/internal/embeddings"
)

// fakeLLMClient is an in-memory LLMClient used so handler tests can run
// without a live OpenAI API key (none is available in this sandbox). It
// returns canned grounding/synthesis results or errors, and records how many
// times each method was called — the key assertion U6's tests need is that
// SynthesizeAnswer (and, in the zero-rows case, CheckGrounding too) is NEVER
// called on a no-match path, proving the short-circuits actually short-
// circuit rather than just returning the right text.
type fakeLLMClient struct {
	groundingCalls  int
	synthesizeCalls int

	groundingResult *GroundingResult
	groundingErr    error

	answer    string
	answerErr error
}

func (f *fakeLLMClient) CheckGrounding(_ context.Context, _ string, _ []string) (*GroundingResult, error) {
	f.groundingCalls++
	if f.groundingErr != nil {
		return nil, f.groundingErr
	}
	return f.groundingResult, nil
}

func (f *fakeLLMClient) SynthesizeAnswer(_ context.Context, _ string, _ []string) (string, error) {
	f.synthesizeCalls++
	if f.answerErr != nil {
		return "", f.answerErr
	}
	return f.answer, nil
}

var _ LLMClient = (*fakeLLMClient)(nil)

// groundedResult is a convenience fakeLLMClient that passes the grounding
// check and synthesizes answer.
func groundedResult(answer string) *fakeLLMClient {
	return &fakeLLMClient{
		groundingResult: &GroundingResult{Grounded: true, Reasoning: "excerpts directly answer the question"},
		answer:          answer,
	}
}

// doQuery POSTs a {question} body to h.Query and decodes the JSON response.
func doQuery(t *testing.T, h *Handler, question string) (queryResponse, int) {
	t.Helper()

	body, err := json.Marshal(queryRequest{Question: question})
	if err != nil {
		t.Fatalf("marshaling request body: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader(body))
	rec := httptest.NewRecorder()

	h.Query(rec, req)

	var resp queryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response body %q: %v", rec.Body.String(), err)
	}
	return resp, rec.Code
}

// TestQuery_HappyPath_SingleDocumentCitation covers: a question answerable
// by exactly one uploaded document (Covers AE4) returns an answer citing
// only that document.
func TestQuery_HappyPath_SingleDocumentCitation(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{
		chunks: []embeddings.SimilarChunk{
			{DocumentID: 42, Content: "the invoice total is $500", Distance: 0.02},
			{DocumentID: 42, Content: "invoice due date is 2026-09-01", Distance: 0.08},
		},
	}
	llm := groundedResult("The invoice total is $500, due 2026-09-01.")

	h := NewHandler(embedder, store, llm)
	resp, status := doQuery(t, h, "What is the invoice total and due date?")

	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d", status, http.StatusOK)
	}
	if !resp.Found {
		t.Fatalf("Found = false, want true; Answer = %q", resp.Answer)
	}
	if resp.Answer != "The invoice total is $500, due 2026-09-01." {
		t.Errorf("Answer = %q, want the synthesized answer", resp.Answer)
	}
	if want := []int64{42}; !equalInt64Slices(resp.Citations, want) {
		t.Errorf("Citations = %v, want %v", resp.Citations, want)
	}
	if llm.synthesizeCalls != 1 {
		t.Errorf("synthesizeCalls = %d, want 1", llm.synthesizeCalls)
	}
}

// TestQuery_HappyPath_MultiDocumentCitation covers (Covers R9, R10): a
// question answerable across multiple documents returns an answer citing
// all contributing documents, deduplicated.
func TestQuery_HappyPath_MultiDocumentCitation(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{
		chunks: []embeddings.SimilarChunk{
			{DocumentID: 7, Content: "contract A total value: $10,000", Distance: 0.03},
			{DocumentID: 3, Content: "contract B total value: $25,000", Distance: 0.06},
			{DocumentID: 7, Content: "contract A signed 2026-01-15", Distance: 0.10},
		},
	}
	llm := groundedResult("Contract A is worth $10,000 (signed 2026-01-15) and contract B is worth $25,000.")

	h := NewHandler(embedder, store, llm)
	resp, status := doQuery(t, h, "What are the total values of the contracts?")

	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d", status, http.StatusOK)
	}
	if !resp.Found {
		t.Fatalf("Found = false, want true; Answer = %q", resp.Answer)
	}
	want := []int64{3, 7}
	if !equalInt64Slices(resp.Citations, want) {
		t.Errorf("Citations = %v, want %v (deduplicated, sorted)", resp.Citations, want)
	}
}

// TestQuery_GroundingCheckFails_ReturnsNoMatch is the key test proving the
// small-corpus false-positive defense actually works (Covers AE2, R12): a
// question whose embedding lands within DistanceThreshold of an irrelevant
// chunk must be caught by the grounding check (which returns Grounded:
// false here) and produce the explicit "no relevant documents found"
// response instead of a fabricated answer — and SynthesizeAnswer must never
// be called, proving this is a real gate, not just correct response text.
func TestQuery_GroundingCheckFails_ReturnsNoMatch(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{
		chunks: []embeddings.SimilarChunk{
			// Coincidentally within DistanceThreshold despite being
			// unrelated to the question — the exact small-corpus scenario
			// the grounding check exists to catch.
			{DocumentID: 9, Content: "the weather forecast mentions clear skies", Distance: 0.20},
		},
	}
	llm := &fakeLLMClient{
		groundingResult: &GroundingResult{Grounded: false, Reasoning: "excerpt is about weather, not the question"},
	}

	h := NewHandler(embedder, store, llm)
	resp, status := doQuery(t, h, "What is the capital of France?")

	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d", status, http.StatusOK)
	}
	if resp.Found {
		t.Fatalf("Found = true, want false (grounding check failed)")
	}
	if resp.Answer != noRelevantDocumentsMessage {
		t.Errorf("Answer = %q, want %q", resp.Answer, noRelevantDocumentsMessage)
	}
	if len(resp.Citations) != 0 {
		t.Errorf("Citations = %v, want empty", resp.Citations)
	}
	if llm.groundingCalls != 1 {
		t.Errorf("groundingCalls = %d, want 1", llm.groundingCalls)
	}
	if llm.synthesizeCalls != 0 {
		t.Errorf("synthesizeCalls = %d, want 0 (must not synthesize an answer once grounding fails)", llm.synthesizeCalls)
	}
}

// TestQuery_EmptyCorpus_ShortCircuits_NeverCallsLLM covers the edge case
// (Covers R12): an empty document corpus (zero rows from retrieval) returns
// "no relevant documents" directly via the zero-rows short-circuit, and
// proves the short-circuit actually short-circuits — not just that it
// returns the right text — by asserting neither the grounding-check nor the
// synthesis LLM call ever happens.
func TestQuery_EmptyCorpus_ShortCircuits_NeverCallsLLM(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{chunks: nil}
	llm := &fakeLLMClient{}

	h := NewHandler(embedder, store, llm)
	resp, status := doQuery(t, h, "any question against an empty corpus")

	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d", status, http.StatusOK)
	}
	if resp.Found {
		t.Fatalf("Found = true, want false (empty corpus)")
	}
	if resp.Answer != noRelevantDocumentsMessage {
		t.Errorf("Answer = %q, want %q", resp.Answer, noRelevantDocumentsMessage)
	}
	if llm.groundingCalls != 0 {
		t.Errorf("groundingCalls = %d, want 0 (LLM must never be called for an empty corpus)", llm.groundingCalls)
	}
	if llm.synthesizeCalls != 0 {
		t.Errorf("synthesizeCalls = %d, want 0 (LLM must never be called for an empty corpus)", llm.synthesizeCalls)
	}
}

// TestQuery_AboveThreshold_NeverCallsLLM covers: a non-empty corpus whose
// closest chunk exceeds DistanceThreshold must also never reach the LLM —
// the plan is explicit this check happens "without an LLM synthesis call."
func TestQuery_AboveThreshold_NeverCallsLLM(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{
		chunks: []embeddings.SimilarChunk{
			{DocumentID: 1, Content: "completely unrelated content", Distance: DistanceThreshold + 1.0},
		},
	}
	llm := &fakeLLMClient{}

	h := NewHandler(embedder, store, llm)
	resp, _ := doQuery(t, h, "an out of domain question")

	if resp.Found {
		t.Fatalf("Found = true, want false (above distance threshold)")
	}
	if llm.groundingCalls != 0 || llm.synthesizeCalls != 0 {
		t.Errorf("groundingCalls=%d synthesizeCalls=%d, want 0/0 (LLM must never be called above the distance threshold)",
			llm.groundingCalls, llm.synthesizeCalls)
	}
}

// TestQuery_EmptyQuestion_Rejected covers request validation: a blank
// question is rejected with 400 before any retrieval/LLM work happens.
func TestQuery_EmptyQuestion_Rejected(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{}
	llm := &fakeLLMClient{}

	h := NewHandler(embedder, store, llm)
	_, status := doQuery(t, h, "   ")

	if status != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", status, http.StatusBadRequest)
	}
	if embedder.calls != 0 {
		t.Errorf("embedder.calls = %d, want 0 (must not embed an empty question)", embedder.calls)
	}
}

// TestQuery_SynthesisError_Returns500 covers the error path: a failure in
// the final synthesis call surfaces as a server error, not a silently wrong
// "no relevant documents" response (which would misrepresent a real failure
// as a no-match).
func TestQuery_SynthesisError_Returns500(t *testing.T) {
	embedder := &fakeEmbedder{}
	store := &fakeChunkStore{
		chunks: []embeddings.SimilarChunk{{DocumentID: 1, Content: "relevant content", Distance: 0.05}},
	}
	llm := &fakeLLMClient{
		groundingResult: &GroundingResult{Grounded: true},
		answerErr:       errors.New("openai timeout"),
	}

	h := NewHandler(embedder, store, llm)
	_, status := doQuery(t, h, "a valid question")

	if status != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", status, http.StatusInternalServerError)
	}
}

func equalInt64Slices(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	sortedA := append([]int64(nil), a...)
	sortedB := append([]int64(nil), b...)
	sort.Slice(sortedA, func(i, j int) bool { return sortedA[i] < sortedA[j] })
	sort.Slice(sortedB, func(i, j int) bool { return sortedB[i] < sortedB[j] })
	for i := range sortedA {
		if sortedA[i] != sortedB[i] {
			return false
		}
	}
	return true
}
