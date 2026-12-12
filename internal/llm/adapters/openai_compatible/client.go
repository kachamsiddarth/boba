// Package openai_compatible adapts non-streaming chat completions to llm.Provider.
package openai_compatible

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"boba/internal/llm"
)

const maxResponseBytes = 4 << 20

type Config struct {
	BaseURL string
	Model   string
	APIKey  string
	Timeout time.Duration
}

type Client struct {
	endpoint   string
	model      string
	apiKey     string
	timeout    time.Duration
	httpClient *http.Client
}

var _ llm.Provider = (*Client)(nil)

func NewClient(cfg Config, httpClient *http.Client) (*Client, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(cfg.BaseURL, "#") || u.Opaque != "" {
		return nil, invalid("base URL must be HTTP(S), without credentials, query, or fragment")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, invalid("model is required")
	}
	if strings.TrimSpace(cfg.APIKey) == "" || strings.ContainsAny(cfg.APIKey, "\r\n") {
		return nil, &llm.ProviderError{Category: llm.ErrAuthentication, Message: "a valid API key is required"}
	}
	if cfg.Timeout <= 0 {
		return nil, invalid("request timeout must be positive")
	}
	// Copy the client: changing timeout/redirect policy must not mutate the caller.
	client := http.Client{}
	if httpClient != nil {
		client = *httpClient
	}
	// Disable redirects even on the same host: credentials and prompts must only
	// reach the configured endpoint, and POST requests must not turn into GETs.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if client.Timeout == 0 || client.Timeout > cfg.Timeout {
		client.Timeout = cfg.Timeout
	}
	endpoint := strings.TrimRight(u.String(), "/")
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}
	return &Client{endpoint: endpoint, model: cfg.Model, apiKey: cfg.APIKey, timeout: cfg.Timeout, httpClient: &client}, nil
}

func (c *Client) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return llm.Response{}, transportError(err)
	}
	model := req.Model
	if model == "" {
		model = c.model
	}
	if strings.TrimSpace(model) == "" || len(req.Messages) == 0 {
		return llm.Response{}, invalid("model and messages are required")
	}
	wire := chatRequest{Model: model, Messages: make([]chatMessage, len(req.Messages))}
	for i, message := range req.Messages {
		if message.Role != llm.RoleSystem && message.Role != llm.RoleUser && message.Role != llm.RoleAssistant {
			return llm.Response{}, invalid("unsupported message role")
		}
		if strings.TrimSpace(message.Content) == "" {
			return llm.Response{}, invalid("message content is required")
		}
		wire.Messages[i] = chatMessage{Role: string(message.Role), Content: message.Content}
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return llm.Response{}, invalid("could not encode request")
	}
	requestCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(requestCtx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return llm.Response{}, invalid("could not construct request")
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return llm.Response{}, transportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return llm.Response{}, statusError(resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return llm.Response{}, transportError(err)
	}
	if len(data) > maxResponseBytes {
		return llm.Response{}, failure("response exceeds the 4 MiB limit")
	}
	var result chatResponse
	if err := json.Unmarshal(data, &result); err != nil {
		return llm.Response{}, failure("malformed response JSON")
	}
	if len(result.Choices) == 0 || result.Choices[0].Message.Role != "assistant" || strings.TrimSpace(result.Choices[0].Message.Content) == "" {
		return llm.Response{}, failure("response must contain an assistant message with text")
	}
	return llm.Response{
		Message:      llm.Message{Role: llm.RoleAssistant, Content: result.Choices[0].Message.Content},
		FinishReason: result.Choices[0].FinishReason,
		Usage:        llm.Usage{PromptTokens: result.Usage.PromptTokens, CompletionTokens: result.Usage.CompletionTokens, TotalTokens: result.Usage.TotalTokens},
	}, nil
}

func invalid(message string) error {
	return &llm.ProviderError{Category: llm.ErrInvalidRequest, Message: message}
}
func failure(message string) error {
	return &llm.ProviderError{Category: llm.ErrProvider, Message: message}
}

func transportError(err error) error {
	category := llm.ErrProvider
	var timeout net.Error
	switch {
	case errors.Is(err, context.Canceled):
		category = llm.ErrCanceled
	case errors.Is(err, context.DeadlineExceeded):
		category = llm.ErrTimeout
	case errors.As(err, &timeout) && timeout.Timeout():
		category = llm.ErrTimeout
	default:
		category = llm.ErrUnavailable
	}
	// Transport errors may contain URLs, headers, or injected secrets. Do not wrap them.
	return &llm.ProviderError{Category: category}
}

func statusError(status int) error {
	category := llm.ErrProvider
	switch {
	case status == 400:
		category = llm.ErrInvalidRequest
	case status == 401 || status == 403:
		category = llm.ErrAuthentication
	case status == 429:
		category = llm.ErrRateLimited
	case status >= 500 && status <= 599:
		category = llm.ErrUnavailable
	}
	return &llm.ProviderError{Category: category, StatusCode: status}
}
