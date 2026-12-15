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
	"strconv"
	"strings"
	"time"

	"boba/internal/llm"
)

const maxResponseBytes = 4 << 20
const maxErrorBodyBytes = 16 << 10
const maxRateLimitRetries = 1
const maxAutomaticRetryAfter = 15 * time.Second
const maxDiscardedErrorBody = 4 << 10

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
		encoded, err := encodeMessage(message)
		if err != nil {
			return llm.Response{}, err
		}
		wire.Messages[i] = encoded
	}
	for _, definition := range req.Tools {
		tool := chatTool{Type: "function"}
		tool.Function.Name = definition.Name
		tool.Function.Description = definition.Description
		tool.Function.Parameters = definition.InputSchema
		wire.Tools = append(wire.Tools, tool)
	}
	if len(wire.Tools) > 0 {
		wire.ToolChoice = "auto"
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return llm.Response{}, invalid("could not encode request")
	}
	requestCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		httpReq, err := http.NewRequestWithContext(requestCtx, http.MethodPost, c.endpoint, bytes.NewReader(body))
		if err != nil {
			return llm.Response{}, invalid("could not construct request")
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
		resp, err = c.httpClient.Do(httpReq)
		if err != nil {
			return llm.Response{}, transportError(err)
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt >= maxRateLimitRetries {
			break
		}
		delay, ok := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		if !ok || delay > maxAutomaticRetryAfter || requestCtx.Err() != nil {
			break
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDiscardedErrorBody))
		_ = resp.Body.Close()
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-requestCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return llm.Response{}, transportError(requestCtx.Err())
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errorBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes+1))
		if len(errorBody) > maxErrorBodyBytes {
			errorBody = nil
		}
		return llm.Response{}, statusError(resp.StatusCode, errorBody, resp.Header, time.Now())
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
	if len(result.Choices) == 0 {
		return llm.Response{}, failure("response has no choices")
	}
	message, err := decodeMessage(result.Choices[0].Message)
	if err != nil {
		return llm.Response{}, err
	}
	return llm.Response{
		Message:      message,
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
	message := ""
	if category == llm.ErrUnavailable {
		message = "network request failed before a provider response was received; check connectivity and the configured endpoint"
	}
	return &llm.ProviderError{Category: category, Message: message}
}

func statusError(status int, body []byte, headers http.Header, now time.Time) error {
	category := llm.ErrProvider
	message := ""
	var rateLimitScope llm.RateLimitScope
	var retryAfter time.Duration
	switch {
	case status == 400:
		code, _, _ := providerErrorDetails(body)
		switch strings.ToLower(code) {
		case "invalid_api_key", "incorrect_api_key", "authentication_error", "unauthorized":
			category = llm.ErrAuthentication
			message = "check the configured API key and account permissions"
		case "rate_limit_exceeded", "insufficient_quota":
			category = llm.ErrRateLimited
			message = "check the provider's rate, quota, and usage limits"
		default:
			category = llm.ErrInvalidRequest
			message = invalidRequestDiagnostic(body)
		}
	case status == 401 || status == 403:
		category = llm.ErrAuthentication
		message = "check the configured API key and account or model permissions"
	case status == 429:
		category = llm.ErrRateLimited
		rateLimitScope = classifyRateLimit(body, headers)
		message = rateLimitMessage(rateLimitScope)
		retryAfter, _ = parseRetryAfter(headers.Get("Retry-After"), now)
		if retryAfter > maxAutomaticRetryAfter {
			message += "; provider requested a wait longer than Boba's automatic retry limit"
		} else if retryAfter > 0 {
			message += "; provider requested a wait of " + retryAfter.String()
		}
	case status >= 500 && status <= 599:
		category = llm.ErrUnavailable
		message = "the provider returned a server error; try again later"
	default:
		message = "the provider rejected the request with an unexpected status"
	}
	return &llm.ProviderError{Category: category, StatusCode: status, Message: message, RetryAfter: retryAfter, RateLimitScope: rateLimitScope}
}

// invalidRequestDiagnostic extracts only recognized error codes. Provider
// messages are arbitrary text and can echo prompts, arguments, or credentials.
func invalidRequestDiagnostic(body []byte) string {
	code, typ, _ := providerErrorDetails(body)
	switch strings.ToLower(code) {
	case "failed_generation", "tool_use_failed":
		return "the model could not produce a valid response or tool call; retry or check model tool support"
	case "context_length_exceeded", "maximum_context_length_exceeded":
		return "the request exceeds the model context limit; shorten the conversation or reduce the context budget"
	case "model_not_found", "model_decommissioned":
		return "the configured model is unavailable; check llm.model and the provider endpoint"
	}
	switch strings.ToLower(typ) {
	case "invalid_request_error":
		return "the provider rejected the request format; check model compatibility and tool schemas"
	}
	return "the provider rejected the request; check the model, request size, and tool compatibility"
}

func providerErrorDetails(body []byte) (code, typ, message string) {
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if len(body) > 0 {
		_ = json.Unmarshal(body, &envelope)
	}
	return envelope.Error.Code, envelope.Error.Type, envelope.Error.Message
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds < 0 {
			return 0, false
		}
		maxSeconds := int64(time.Duration(1<<63-1) / time.Second)
		if seconds > maxSeconds {
			return time.Duration(1<<63 - 1), true
		}
		return time.Duration(seconds) * time.Second, true
	}
	date, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	delay := date.Sub(now)
	if delay < 0 {
		delay = 0
	}
	return delay, true
}

func classifyRateLimit(body []byte, headers http.Header) llm.RateLimitScope {
	_, _, message := providerErrorDetails(body)
	message = strings.ToLower(message)
	switch {
	case strings.Contains(message, "tokens per minute"), strings.Contains(message, "token per minute"), strings.Contains(message, "(tpm)"):
		return llm.RateLimitTokensPerMinute
	case strings.Contains(message, "requests per minute"), strings.Contains(message, "request per minute"), strings.Contains(message, "(rpm)"):
		return llm.RateLimitRequestsPerMinute
	case strings.Contains(message, "tokens per day"), strings.Contains(message, "token per day"), strings.Contains(message, "(tpd)"):
		return llm.RateLimitTokensPerDay
	case strings.Contains(message, "requests per day"), strings.Contains(message, "request per day"), strings.Contains(message, "(rpd)"):
		return llm.RateLimitRequestsPerDay
	case strings.TrimSpace(headers.Get("X-RateLimit-Remaining-Tokens")) == "0":
		return llm.RateLimitTokensPerMinute
	case strings.TrimSpace(headers.Get("X-RateLimit-Remaining-Requests")) == "0":
		// Groq documents this header as requests per day, not per minute.
		return llm.RateLimitRequestsPerDay
	default:
		return llm.RateLimitUnknown
	}
}

func rateLimitMessage(scope llm.RateLimitScope) string {
	switch scope {
	case llm.RateLimitRequestsPerMinute:
		return "the provider's request-per-minute limit was reached; wait for the reset"
	case llm.RateLimitTokensPerMinute:
		return "the provider's token-per-minute limit was reached; reduce request size or wait for the reset"
	case llm.RateLimitRequestsPerDay:
		return "the provider's request-per-day quota was reached; wait for the daily reset or check account limits"
	case llm.RateLimitTokensPerDay:
		return "the provider's token-per-day quota was reached; wait for the daily reset or check account limits"
	default:
		return "the provider rate limit was reached; check request, token, and daily quotas"
	}
}
