package qa

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultSynthesisModel is the OpenAI chat model used for both the grounding
// check and answer synthesis. Same model family/tier as extraction.DefaultModel
// (gpt-4o-mini) — cheap and fast enough for a synchronous request-path call,
// and Structured Outputs-capable for the grounding check's constrained
// yes/no+reasoning shape.
const DefaultSynthesisModel = "gpt-4o-mini"

const defaultBaseURL = "https://api.openai.com/v1"

// LLMClient is the chat-completion dependency U6 needs: a lightweight
// grounding check (Approach step 5) and full answer synthesis (step 6).
// It is a distinct interface from extraction.Client (schema-constrained
// field extraction, U3) and embeddings.Client (vector embeddings, U4) —
// all three call OpenAI but against different endpoints/response shapes —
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

// groundingSchemaName identifies the grounding-check JSON Schema in
// OpenAI's Structured Outputs response_format.
const groundingSchemaName = "grounding_check"

// groundingJSONSchema constrains the grounding check's response to a
// boolean verdict plus a short string reasoning, via OpenAI's Structured
// Outputs (response_format: json_schema, strict: true) — the same
// mechanism extraction.Client uses for field extraction (see
// extraction/schema.go), applied here to a much smaller schema.
var groundingJSONSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"grounded": map[string]any{
			"type":        "boolean",
			"description": "true only if the excerpts genuinely contain information that answers or is directly relevant to the question",
		},
		"reasoning": map[string]any{
			"type":        "string",
			"description": "one brief sentence explaining the verdict",
		},
	},
	"required":             []string{"grounded", "reasoning"},
	"additionalProperties": false,
}

// OpenAIClient calls OpenAI's Chat Completions API for both the grounding
// check and answer synthesis. It implements LLMClient.
type OpenAIClient struct {
	apiKey     string
	model      string
	baseURL    string
	httpClient *http.Client
}

var _ LLMClient = (*OpenAIClient)(nil)

// NewOpenAIClient builds an OpenAIClient using DefaultSynthesisModel and the
// real OpenAI API base URL, with a timeout generous enough for a synchronous
// Q&A request that may make up to two sequential chat completion calls
// (grounding check, then synthesis).
func NewOpenAIClient(apiKey string) *OpenAIClient {
	return &OpenAIClient{
		apiKey:  apiKey,
		model:   DefaultSynthesisModel,
		baseURL: defaultBaseURL,
		httpClient: &http.Client{
			Timeout: 60 * time.Second,
		},
	}
}

// --- OpenAI Chat Completions wire types (request/response subset used) ---
//
// Package-local rather than reused from extraction.go: this is a distinct
// client for a distinct purpose (chat-completion Q&A calls vs. schema-bound
// field extraction), and extraction's wire types are unexported. Keeping
// qa's copy small and purpose-built (e.g. an optional ResponseFormat, since
// synthesis does not use Structured Outputs) avoids coupling the two
// packages together for a handful of struct definitions.

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type jsonSchemaSpec struct {
	Name   string `json:"name"`
	Strict bool   `json:"strict"`
	Schema any    `json:"schema"`
}

type responseFormat struct {
	Type       string          `json:"type"`
	JSONSchema *jsonSchemaSpec `json:"json_schema,omitempty"`
}

type chatCompletionsRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

type chatCompletionsResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
			Refusal string `json:"refusal"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// CheckGrounding implements LLMClient.
func (c *OpenAIClient) CheckGrounding(ctx context.Context, question string, chunks []string) (*GroundingResult, error) {
	content, err := c.complete(ctx, groundingSystemPrompt, buildContextPrompt(question, chunks), &responseFormat{
		Type: "json_schema",
		JSONSchema: &jsonSchemaSpec{
			Name:   groundingSchemaName,
			Strict: true,
			Schema: groundingJSONSchema,
		},
	})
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
func (c *OpenAIClient) SynthesizeAnswer(ctx context.Context, question string, chunks []string) (string, error) {
	content, err := c.complete(ctx, synthesisSystemPrompt, buildContextPrompt(question, chunks), nil)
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

// complete sends a single Chat Completions request with the given system
// prompt, user prompt, and optional response_format, and returns the
// response message's content. A model refusal (OpenAI's `refusal` field) is
// treated as an error — the same as any other failure to produce usable
// content — since qa has no separate refusal-handling path distinct from
// "this call failed."
func (c *OpenAIClient) complete(ctx context.Context, systemPrompt, userPrompt string, format *responseFormat) (string, error) {
	reqBody := chatCompletionsRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		ResponseFormat: format,
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("encoding request body: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("building request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("calling openai chat completions: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("reading openai response body: %w", err)
	}

	var parsed chatCompletionsResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("decoding openai response (status %d): %w", resp.StatusCode, err)
	}

	if resp.StatusCode != http.StatusOK {
		msg := "unknown error"
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return "", fmt.Errorf("openai api error (status %d): %s", resp.StatusCode, msg)
	}

	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("openai response contained no choices")
	}

	message := parsed.Choices[0].Message
	if message.Refusal != "" {
		return "", fmt.Errorf("model refused: %s", message.Refusal)
	}
	if message.Content == "" {
		return "", fmt.Errorf("openai response contained neither content nor a refusal")
	}

	return message.Content, nil
}
