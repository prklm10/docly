// Package openai holds the OpenAI Chat Completions wire types and the
// low-level request/response plumbing shared by every package in this
// backend that talks to that endpoint (currently extraction and qa —
// embeddings calls a different endpoint/response shape and is not part of
// this).
//
// This package deliberately owns only the transport-level concern: building
// and sending the HTTP request, decoding the response envelope, mapping
// non-2xx responses and model refusals to typed errors. It has no opinion on
// what a caller's system/user prompts say, whether a response_format is
// used, or how a caller interprets the returned content string — that
// business logic belongs in the calling package (see extraction/client.go
// and qa/synthesize.go).
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// defaultTimeout is used when NewClient is given a nil *http.Client.
const defaultTimeout = 60 * time.Second

// RefusalError is returned when the model declines to comply with a chat
// completions request (OpenAI's `refusal` field on the response message —
// e.g. for policy reasons) instead of returning normal content. Callers
// across packages share this exact type so they can all use errors.As to
// distinguish a refusal from any other failure, rather than each package
// collapsing it into an opaque error independently.
type RefusalError struct {
	Reason string
}

func (e *RefusalError) Error() string {
	return fmt.Sprintf("openai: model refused to respond: %s", e.Reason)
}

// ChatMessage is a single Chat Completions message.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// JSONSchemaSpec is the json_schema payload of a Structured Outputs
// response_format.
type JSONSchemaSpec struct {
	Name   string `json:"name"`
	Strict bool   `json:"strict"`
	Schema any    `json:"schema"`
}

// ResponseFormat is the Chat Completions response_format field. Callers that
// don't need Structured Outputs (e.g. qa's free-text answer synthesis) omit
// it by leaving the request's ResponseFormat nil.
type ResponseFormat struct {
	Type       string         `json:"type"`
	JSONSchema JSONSchemaSpec `json:"json_schema"`
}

// ChatCompletionsRequest is the subset of OpenAI's Chat Completions request
// body used by this backend.
type ChatCompletionsRequest struct {
	Model          string          `json:"model"`
	Messages       []ChatMessage   `json:"messages"`
	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`
}

// chatCompletionsResponse is the subset of OpenAI's Chat Completions response
// body used by this backend. Unexported: callers only ever see the decoded
// content string (or a typed error) via CreateChatCompletion.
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

// Client is a thin wrapper around OpenAI's Chat Completions API. It holds no
// business logic — construction of prompts, schemas, and response_format
// choices is entirely up to callers (extraction.OpenAIClient,
// qa.OpenAIClient).
type Client struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
}

// NewClient builds a Client for baseURL (e.g. "https://api.openai.com/v1" in
// production, or an httptest.Server's URL in tests) using apiKey for bearer
// auth. If httpClient is nil, a client with a generous default timeout is
// used.
func NewClient(apiKey, baseURL string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	return &Client{
		apiKey:     apiKey,
		baseURL:    baseURL,
		httpClient: httpClient,
	}
}

// CreateChatCompletion sends req to the Chat Completions endpoint and
// returns the first choice's message content.
//
// On a model refusal, it returns a *RefusalError carrying the refusal
// reason — callers that care about distinguishing a refusal from any other
// failure (as opposed to treating both the same way) can use errors.As. On
// any other transport/status/decode failure, or a response with neither
// content nor a refusal, it returns a plain wrapped error.
func (c *Client) CreateChatCompletion(ctx context.Context, req ChatCompletionsRequest) (string, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("openai: encoding request body: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("openai: building request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("openai: calling chat completions: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("openai: reading response body: %w", err)
	}

	var parsed chatCompletionsResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("openai: decoding response (status %d): %w", resp.StatusCode, err)
	}

	if resp.StatusCode != http.StatusOK {
		msg := "unknown error"
		if parsed.Error != nil && parsed.Error.Message != "" {
			msg = parsed.Error.Message
		}
		return "", fmt.Errorf("openai: api error (status %d): %s", resp.StatusCode, msg)
	}

	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("openai: response contained no choices")
	}

	message := parsed.Choices[0].Message
	if message.Refusal != "" {
		return "", &RefusalError{Reason: message.Refusal}
	}

	if message.Content == "" {
		return "", fmt.Errorf("openai: response contained neither content nor a refusal")
	}

	return message.Content, nil
}
