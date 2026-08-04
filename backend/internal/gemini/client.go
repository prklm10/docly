// Package gemini holds the Gemini generateContent wire types and the
// low-level request/response plumbing shared by every package in this
// backend that talks to that endpoint (currently extraction — qa and
// embeddings are migrated in later batches and may end up using this
// package too, or a different endpoint/response shape for embeddings).
//
// This package deliberately owns only the transport-level concern: building
// and sending the HTTP request, decoding the response envelope, and mapping
// non-2xx responses and model declines/blocks to typed errors. It has no
// opinion on what a caller's system/user prompts say, whether a
// responseSchema is used, or how a caller interprets the returned content
// string — that business logic belongs in the calling package (see
// extraction/client.go).
package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
)

// defaultTimeout is used when NewClient is given a nil *http.Client.
// Gemini's generation latency is genuinely variable in practice — Google's
// own guidance and community reports describe intermittent 20-30s+
// time-to-first-token even in normal operation, occasionally exceeding 90s
// for a single call with no error until the client gives up. 150s leaves
// headroom for that variance rather than treating a slow-but-real response
// as a hard failure.
const defaultTimeout = 150 * time.Second

// stopFinishReason and maxTokensFinishReason are the two candidates[].
// finishReason values that do NOT indicate a decline. STOP is normal
// completion. MAX_TOKENS is truncation (the model ran out of output budget)
// — it still returns whatever partial content it generated, so it is
// treated as a (possibly incomplete) success, not a refusal.
const (
	stopFinishReason      = "STOP"
	maxTokensFinishReason = "MAX_TOKENS"
)

// RefusalError is returned when the model declines to comply with a
// generateContent request instead of returning normal content. Unlike
// OpenAI's Chat Completions API, Gemini has no single `refusal` field —
// a decline is inferred from one of two places in the response:
//
//   - promptFeedback.blockReason is present and non-empty: the input itself
//     was rejected before generation started (candidates is typically
//     empty).
//   - candidates[0].finishReason is present and is neither "STOP" nor
//     "MAX_TOKENS": generation started but was cut short for a reason other
//     than normal completion or truncation (e.g. SAFETY, RECITATION,
//     PROHIBITED_CONTENT, BLOCKLIST, IMAGE_SAFETY, OTHER).
//
// Callers across packages share this exact type (kept under the same
// name/field the prior shared client used) so they can all use errors.As to
// distinguish a decline from any other failure, rather than each package
// collapsing it into an opaque error independently.
type RefusalError struct {
	Reason string
}

func (e *RefusalError) Error() string {
	return fmt.Sprintf("gemini: model declined to respond: %s", e.Reason)
}

// RateLimitError is returned when Gemini rejects a generateContent request
// because a per-model quota (RPM or RPD) has been exhausted. It is detected
// from either of two signals in the response, checked independently of one
// another:
//
//   - HTTP status 429 (Too Many Requests) — the primary, most realistic
//     signal in practice.
//   - The response body's error envelope has Error.Status ==
//     "RESOURCE_EXHAUSTED", regardless of the paired HTTP status — a
//     defensive check in case Gemini ever reports quota exhaustion under a
//     different status code (e.g. a 503 during backend overload).
//
// This is intentionally a distinct, more specific error than the generic
// non-2xx handling in GenerateContent: callers that want to retry against a
// different model's quota bucket (see FallbackClient — each model name is a
// separate quota bucket, so retrying the same model gains nothing but
// switching models gains real capacity) need to distinguish "this exact
// request will never succeed" (bad request, refusal) from "this model is
// out of quota right now, try another" (rate limit) via errors.As.
type RateLimitError struct {
	Message string
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("gemini: rate limited: %s", e.Message)
}

// part is a single content part. This backend only ever sends/receives the
// text variant (no inline data, function calls, etc.).
type part struct {
	Text string `json:"text"`
}

// content is a single contents/systemInstruction entry in the
// generateContent request body.
type content struct {
	Parts []part `json:"parts"`
}

// generationConfig controls structured output. ResponseMIMEType and
// ResponseSchema are only set on the request when a caller actually wants
// JSON-constrained output — see GenerateContent.
type generationConfig struct {
	ResponseMIMEType string         `json:"responseMimeType,omitempty"`
	ResponseSchema   map[string]any `json:"responseSchema,omitempty"`
}

// generateContentRequest is the subset of Gemini's generateContent request
// body used by this backend.
type generateContentRequest struct {
	Contents          []content         `json:"contents"`
	SystemInstruction *content          `json:"systemInstruction,omitempty"`
	GenerationConfig  *generationConfig `json:"generationConfig,omitempty"`
}

// generateContentResponse is the subset of Gemini's generateContent response
// body used by this backend. Unexported: callers only ever see the decoded
// text string (or a typed error) via GenerateContent.
type generateContentResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Error *struct {
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// Client is a thin wrapper around Gemini's generateContent API. It holds no
// business logic — construction of prompts and schemas is entirely up to
// callers (extraction.GeminiClient today; qa and embeddings in later
// batches).
type Client struct {
	apiKey     string
	model      string
	baseURL    string
	httpClient *http.Client
}

// NewClient builds a Client for baseURL (e.g.
// "https://generativelanguage.googleapis.com/v1beta" in production, or an
// httptest.Server's URL in tests) targeting model, using apiKey for auth via
// the x-goog-api-key header. If httpClient is nil, a client with a generous
// default timeout is used.
//
// model is a required constructor parameter rather than a constant baked
// into this package: this package is shared by every Gemini caller in the
// backend, and different callers (extraction vs. a later qa/embeddings
// migration) may reasonably want different model strings.
func NewClient(apiKey, model, baseURL string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	return &Client{
		apiKey:     apiKey,
		model:      model,
		baseURL:    baseURL,
		httpClient: httpClient,
	}
}

// GenerateContent sends systemPrompt and userContent to the generateContent
// endpoint and returns the first candidate's text.
//
// systemPrompt is sent via the top-level systemInstruction field (Gemini's
// equivalent of a system role message) rather than being folded into the
// user turn. userContent becomes the single contents[0] user part.
//
// responseSchema, when non-nil, is sent as generationConfig.responseSchema
// with responseMimeType "application/json" to constrain the model to JSON
// output shaped by that schema. When nil, generationConfig is omitted from
// the request entirely (a plain free-text generation call).
//
// On a model decline (see RefusalError), it returns a *RefusalError
// carrying the reason. On a rate-limited request (see RateLimitError), it
// returns a *RateLimitError. Callers that care about distinguishing either
// of these from any other failure can use errors.As. On any other
// transport/status/decode failure, or a response with neither content nor a
// decline reason, it returns a plain wrapped error.
func (c *Client) GenerateContent(ctx context.Context, systemPrompt, userContent string, responseSchema map[string]any) (string, error) {
	req := generateContentRequest{
		Contents: []content{{Parts: []part{{Text: userContent}}}},
	}
	if systemPrompt != "" {
		req.SystemInstruction = &content{Parts: []part{{Text: systemPrompt}}}
	}
	if responseSchema != nil {
		req.GenerationConfig = &generationConfig{
			ResponseMIMEType: "application/json",
			ResponseSchema:   responseSchema,
		}
	}

	body, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("gemini: encoding request body: %w", err)
	}

	url := fmt.Sprintf("%s/models/%s:generateContent", c.baseURL, c.model)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("gemini: building request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("gemini: calling generateContent: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("gemini: reading response body: %w", err)
	}

	var parsed generateContentResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("gemini: decoding response (status %d): %w", resp.StatusCode, err)
	}

	if resp.StatusCode == http.StatusTooManyRequests || (parsed.Error != nil && parsed.Error.Status == "RESOURCE_EXHAUSTED") {
		msg := "rate limit exceeded"
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return "", &RateLimitError{Message: msg}
	}

	if resp.StatusCode != http.StatusOK {
		msg := "unknown error"
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return "", fmt.Errorf("gemini: api error (status %d): %s", resp.StatusCode, msg)
	}

	if parsed.PromptFeedback != nil && parsed.PromptFeedback.BlockReason != "" {
		return "", &RefusalError{Reason: parsed.PromptFeedback.BlockReason}
	}

	if len(parsed.Candidates) == 0 {
		return "", fmt.Errorf("gemini: response contained no candidates")
	}

	candidate := parsed.Candidates[0]
	if candidate.FinishReason != "" && candidate.FinishReason != stopFinishReason && candidate.FinishReason != maxTokensFinishReason {
		return "", &RefusalError{Reason: candidate.FinishReason}
	}

	if len(candidate.Content.Parts) == 0 || candidate.Content.Parts[0].Text == "" {
		return "", fmt.Errorf("gemini: response contained neither content nor a decline reason")
	}

	return candidate.Content.Parts[0].Text, nil
}

// Generator is the interface satisfied by anything that can perform a
// Gemini generateContent call. It is exactly Client's GenerateContent
// method signature, extracted so callers can substitute a different
// implementation — notably FallbackClient — without changing their own
// field types or call sites.
type Generator interface {
	GenerateContent(ctx context.Context, systemPrompt, userContent string, responseSchema map[string]any) (string, error)
}

var _ Generator = (*Client)(nil)

// FallbackClient implements Generator by trying a prioritized list of
// models, in order, against one Gemini API key and base URL. Each Gemini
// model name is a separate quota bucket (RPM/RPD are tracked per model), so
// on a *RateLimitError from one model, FallbackClient moves on to the next
// model in the list — that yields real additional daily capacity, not a
// retry of the same exhausted quota. Any other error (bad request, refusal,
// network failure, ...) is returned immediately without trying further
// models, since those failures are not model-quota-specific: they would
// fail identically against every model in the list, so there is no point
// spending additional calls to confirm that.
type FallbackClient struct {
	clients []*Client
	models  []string
}

var _ Generator = (*FallbackClient)(nil)

// NewFallbackClient builds a FallbackClient that tries models, in the given
// priority order, against baseURL using apiKey (one *Client is built per
// model). If httpClient is nil, each underlying Client applies its own
// default timeout (see NewClient).
//
// models should be non-empty — GenerateContent returns a clear
// misconfiguration error rather than panicking if it is empty, since
// NewFallbackClient itself has no error return to reject that case at
// construction time. A single-element models list behaves identically to
// calling NewClient directly: this lets callers always construct a
// FallbackClient uniformly, regardless of whether they have one or several
// models configured.
func NewFallbackClient(apiKey, baseURL string, models []string, httpClient *http.Client) *FallbackClient {
	clients := make([]*Client, len(models))
	for i, model := range models {
		clients[i] = NewClient(apiKey, model, baseURL, httpClient)
	}
	return &FallbackClient{clients: clients, models: models}
}

// GenerateContent implements Generator. It tries each configured model in
// order: on success, it returns immediately. On a *RateLimitError from a
// given model (checked via errors.As), it logs which model was rate
// limited and moves on to the next. On any other error, it returns that
// error immediately without trying further models. If every configured
// model is rate limited, it returns a wrapped error naming the last
// model's failure and noting that all models were exhausted.
func (f *FallbackClient) GenerateContent(ctx context.Context, systemPrompt, userContent string, responseSchema map[string]any) (string, error) {
	if len(f.clients) == 0 {
		return "", fmt.Errorf("gemini: FallbackClient misconfigured: no models given")
	}

	var lastErr error
	for i, client := range f.clients {
		content, err := client.GenerateContent(ctx, systemPrompt, userContent, responseSchema)
		if err == nil {
			return content, nil
		}

		var rateLimitErr *RateLimitError
		if !errors.As(err, &rateLimitErr) {
			return "", err
		}

		log.Printf("gemini: model %q rate limited, falling back to next model", f.models[i])
		lastErr = err
	}

	return "", fmt.Errorf("gemini: all %d configured model(s) are rate limited, last error (model %q): %w", len(f.clients), f.models[len(f.models)-1], lastErr)
}
