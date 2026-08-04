package qa

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"backend/internal/gemini"
)

// DefaultSynthesisModels is the priority-ordered list of Gemini models
// tried for both the grounding check and answer synthesis. Same chain as
// extraction.DefaultModels -- switched from a single gemini-3.6-flash model
// after hitting free-tier rate limits in practice, then from a single
// gemini-3.1-flash-lite model to this fallback chain after discovering that
// one model alone still hit its daily quota. See
// extraction.DefaultModels's doc comment for the full rationale and the
// real Google AI Studio RPD dashboard this ordering is based on (each model
// name is a separate quota bucket, so falling back to a different model
// yields real additional daily capacity, not a retry of the same exhausted
// quota).
//
// All models here are still structured-output-capable, needed for the
// grounding check's constrained yes/no+reasoning shape. Override the whole
// chain via GEMINI_SYNTHESIS_MODEL (a comma-separated list; see
// config.Load) if needed.
var DefaultSynthesisModels = []string{
	"gemini-3.1-flash-lite",
	"gemini-3.5-flash-lite",
	"gemini-2.5-flash-lite",
	"gemini-3-flash",
	"gemini-3.5-flash",
	"gemini-2.5-flash",
}

const defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// LLMClient is the chat-completion dependency U6 needs: a lightweight
// grounding check (Approach step 5) and full answer synthesis (step 6).
// It is a distinct interface from extraction.Client (schema-constrained
// field extraction, U3) and embeddings.Client (vector embeddings, U4) —
// all three call Gemini but against different endpoints/response shapes —
// defined here, package-local, so qa's handler and tests can substitute a
// fake without real network calls, mirroring extraction.Client's
// interface+fake pattern (see extraction/client.go, extraction/client_test.go).
type LLMClient interface {
	// CheckGrounding asks the model whether the given chunks actually
	// support/answer question — a small, focused call run BEFORE the more
	// expensive synthesis call. This is the defense against the
	// small-corpus false-positive scenario where an out-of-domain
	// question's embedding coincidentally lands within DistanceThreshold of
	// an irrelevant chunk: a distance threshold alone can be fooled at this
	// scale (see the plan's Key Technical Decisions), so this check must
	// actually run, and its result must actually gate synthesis.
	CheckGrounding(ctx context.Context, question string, chunks []string) (*GroundingResult, error)

	// SynthesizeAnswer produces a natural-language answer to question using
	// only the given chunks as context — no outside knowledge.
	SynthesizeAnswer(ctx context.Context, question string, chunks []string) (string, error)
}

// GroundingResult is the outcome of a grounding check.
type GroundingResult struct {
	// Grounded is true only if the model judges the given chunks actually
	// support answering the question. If false, the caller (handler.go)
	// must return the "no relevant documents found" response instead of
	// proceeding to synthesis, even though retrieval's distance threshold
	// already passed.
	Grounded bool
	// Reasoning is the model's brief explanation for its verdict, useful
	// for debugging/logging why a borderline retrieval was accepted or
	// rejected. Not surfaced in the HTTP response.
	Reasoning string
}

// groundingSystemPrompt instructs the model to make a conservative,
// narrowly-scoped judgment: do the excerpts genuinely support answering the
// question, not just share superficial vocabulary with it.
const groundingSystemPrompt = `You are a strict fact-grounding checker for a document Q&A system.

You will be given a user's question and one or more excerpts retrieved from
a document corpus by similarity search. Similarity search can return
excerpts that are only superficially or coincidentally related to the
question (sharing a few words or a general topic) without actually
containing information that answers it.

Decide whether the excerpts genuinely contain information that answers or is
directly relevant to the question. Be conservative: if you are not
confident the excerpts support answering the question, say they are not
grounded rather than guessing.`

// synthesisSystemPrompt instructs the model to answer strictly from the
// provided excerpts, not from outside/general knowledge, and to keep the
// answer concise.
const synthesisSystemPrompt = `You are a document Q&A assistant. Answer the
user's question using ONLY the information in the provided excerpts — do
not use outside knowledge, and do not speculate beyond what the excerpts
say. Be concise and answer the question directly. If the excerpts only
partially answer the question, answer what they support and do not invent
the rest.`

// groundingJSONSchema constrains the grounding check's response to a
// boolean verdict plus a short string reasoning, via Gemini's structured
// output (generationConfig.responseSchema) — the same mechanism
// extraction.GeminiClient uses for field extraction (see
// extraction/schema.go), applied here to a much smaller schema.
//
// Note on "type" casing: Gemini's Schema object uses an uppercase Type enum
// (OBJECT, BOOLEAN, STRING, ...) rather than lowercase JSON-Schema-style
// type strings — mirroring extraction/schema.go's fieldExtractionJSONSchema
// conversion from the prior OpenAI Structured Outputs shape.
var groundingJSONSchema = map[string]any{
	"type": "OBJECT",
	"properties": map[string]any{
		"grounded": map[string]any{
			"type":        "BOOLEAN",
			"description": "true only if the excerpts genuinely contain information that answers or is directly relevant to the question",
		},
		"reasoning": map[string]any{
			"type":        "STRING",
			"description": "one brief sentence explaining the verdict",
		},
	},
	"required": []string{"grounded", "reasoning"},
}

// GeminiClient calls Gemini's generateContent API for both the grounding
// check and answer synthesis. It implements LLMClient.
type GeminiClient struct {
	llm gemini.Generator
}

var _ LLMClient = (*GeminiClient)(nil)

// NewGeminiClient builds a GeminiClient targeting models, in priority
// order, against the real Gemini API base URL — a rate limit on one model
// falls back to the next (see gemini.NewFallbackClient; each model name is
// a separate quota bucket). A single-element models list behaves
// identically to targeting one model directly. If httpClient is nil, a
// client with a timeout generous enough for a synchronous Q&A request that
// may make up to two sequential generateContent calls (grounding check,
// then synthesis) is used.
func NewGeminiClient(apiKey string, models []string, httpClient *http.Client) *GeminiClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 150 * time.Second}
	}
	return &GeminiClient{
		llm: gemini.NewFallbackClient(apiKey, defaultBaseURL, models, httpClient),
	}
}

// CheckGrounding implements LLMClient.
//
// A model decline (see gemini.RefusalError) is NOT collapsed into a generic
// error here: GenerateContent already returns a typed *gemini.RefusalError
// in that case, and this only wraps it, via %w, with call-site context, so
// callers can use errors.As to distinguish a refusal from any other failure
// — closing the gap qa's previous package-local OpenAI client had relative
// to extraction.Client's always-typed refusal handling.
func (c *GeminiClient) CheckGrounding(ctx context.Context, question string, chunks []string) (*GroundingResult, error) {
	content, err := c.llm.GenerateContent(ctx, groundingSystemPrompt, buildContextPrompt(question, chunks), groundingJSONSchema)
	if err != nil {
		return nil, fmt.Errorf("qa: grounding check call: %w", err)
	}

	var payload struct {
		Grounded  bool   `json:"grounded"`
		Reasoning string `json:"reasoning"`
	}
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		return nil, fmt.Errorf("qa: parsing grounding check response: %w", err)
	}

	return &GroundingResult{Grounded: payload.Grounded, Reasoning: payload.Reasoning}, nil
}

// SynthesizeAnswer implements LLMClient.
//
// Like CheckGrounding, a model decline surfaces as a wrapped
// *gemini.RefusalError (via GenerateContent), not a generic error — see
// CheckGrounding's doc comment.
func (c *GeminiClient) SynthesizeAnswer(ctx context.Context, question string, chunks []string) (string, error) {
	content, err := c.llm.GenerateContent(ctx, synthesisSystemPrompt, buildContextPrompt(question, chunks), nil)
	if err != nil {
		return "", fmt.Errorf("qa: answer synthesis call: %w", err)
	}
	if strings.TrimSpace(content) == "" {
		return "", fmt.Errorf("qa: answer synthesis call returned empty content")
	}
	return content, nil
}

// buildContextPrompt renders question plus its retrieved chunks as a single
// user-message prompt, numbering excerpts so both the grounding check and
// synthesis can refer to "excerpt N" consistently.
func buildContextPrompt(question string, chunks []string) string {
	var b strings.Builder
	b.WriteString("Question: ")
	b.WriteString(question)
	b.WriteString("\n\nExcerpts:\n")
	for i, chunk := range chunks {
		fmt.Fprintf(&b, "[%d] %s\n\n", i+1, chunk)
	}
	return b.String()
}
