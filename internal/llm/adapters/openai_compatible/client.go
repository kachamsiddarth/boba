// Package openai_compatible adapts non-streaming chat completions to llm.Provider.
package openai_compatible

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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

type Config struct {
	BaseURL string
	Model   string
	APIKey  string
	Timeout time.Duration
	Logger  *slog.Logger
}

type Client struct {
	endpoint   string
	model      string
	apiKey     string
	timeout    time.Duration
	httpClient *http.Client
	groq       bool
	logger     *slog.Logger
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
	groq := u.Scheme == "https" && strings.EqualFold(u.Hostname(), "api.groq.com") &&
		(u.Port() == "" || u.Port() == "443")
	return &Client{endpoint: endpoint, model: cfg.Model, apiKey: cfg.APIKey, timeout: cfg.Timeout, httpClient: &client, groq: groq, logger: cfg.Logger}, nil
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
		// Groq's Chat API defaults to parallel calls, which these models do not support.
		if c.groq && (model == "openai/gpt-oss-120b" || model == "openai/gpt-oss-20b") {
			disabled := false
			wire.ParallelToolCalls = &disabled
			// GPT-OSS uses include_reasoning rather than reasoning_format.
			// Boba only consumes the assistant answer and tool calls.
			wire.IncludeReasoning = &disabled
		}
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
			providerErr := transportError(err)
			c.logFailure(ctx, req.Tools, nil, providerErr, failureTrace{stage: "transport"})
			return llm.Response{}, providerErr
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			break
		}
		errorBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes+1))
		_ = resp.Body.Close()
		if readErr != nil || len(errorBody) > maxErrorBodyBytes {
			errorBody = nil
		}
		delay, ok := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		details, malformed := providerErrorDetails(errorBody)
		providerErr := c.statusError(resp.StatusCode, details, resp.Header, delay)
		trace := errorTrace(details, malformed || readErr != nil)
		trace.body = errorBody
		c.logFailure(ctx, req.Tools, resp, providerErr, trace)
		if resp.StatusCode != http.StatusTooManyRequests || providerErr.RateLimitScope.QuotaExhausted() ||
			attempt >= maxRateLimitRetries || !ok || delay > maxAutomaticRetryAfter || requestCtx.Err() != nil ||
			(providerErr.RateLimitScope == llm.RateLimitTokensPerMinute && delay == 0) {
			return llm.Response{}, providerErr
		}
		retryAt := time.Now().Add(delay)
		if deadline, ok := requestCtx.Deadline(); ok && !retryAt.Before(deadline) {
			return llm.Response{}, providerErr
		}
		llm.ReportRetry(requestCtx, llm.RetryNotice{Delay: delay, Scope: providerErr.RateLimitScope})
		timer := time.NewTimer(time.Until(retryAt))
		select {
		case <-timer.C:
		case <-requestCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			interrupted := transportError(requestCtx.Err())
			interrupted.RateLimitScope = providerErr.RateLimitScope
			interrupted.RetryAfter = max(0, time.Until(retryAt))
			return llm.Response{}, interrupted
		}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		providerErr := transportError(err)
		providerErr.StatusCode = resp.StatusCode
		c.logFailure(ctx, req.Tools, resp, providerErr, failureTrace{stage: "response_body"})
		return llm.Response{}, providerErr
	}
	reject := func(reason string, trace failureTrace) (llm.Response, error) {
		err := failure(reason)
		err.StatusCode = resp.StatusCode
		if len(data) <= maxResponseBytes {
			trace.body = data
		}
		c.logFailure(ctx, req.Tools, resp, err, trace)
		return llm.Response{}, err
	}
	if len(data) > maxResponseBytes {
		return reject("response exceeds the 4 MiB limit", failureTrace{stage: "response_body"})
	}
	var result chatResponse
	if err := json.Unmarshal(data, &result); err != nil {
		trace := failureTrace{stage: "response_json", parseFailed: true}
		if len(result.Choices) > 0 {
			trace.choice = &result.Choices[0]
		}
		return reject("malformed response JSON or unsupported field types", trace)
	}
	if result.Error != nil {
		return c.embeddedError(ctx, req.Tools, resp, result.Error, nil)
	}
	if len(result.Choices) == 0 {
		return reject("response has no choices", failureTrace{stage: "response_message", parseFailed: true})
	}
	choice := result.Choices[0]
	if choice.Error != nil || choice.FinishReason == "error" {
		return c.embeddedError(ctx, req.Tools, resp, choice.Error, &choice)
	}
	message, decodeErr := decodeMessage(choice.Message)
	if decodeErr != nil {
		decodeErr.StatusCode = resp.StatusCode
		c.logFailure(ctx, req.Tools, resp, decodeErr, failureTrace{stage: "response_message", choice: &choice, parseFailed: true, body: data})
		return llm.Response{}, decodeErr
	}
	trace := failureTrace{stage: "finish_reason", choice: &choice}
	switch choice.FinishReason {
	case "", "stop": // Some compatible providers omit the reason or use stop for tool calls.
	case "tool_calls":
		if len(message.ToolCalls) == 0 {
			return reject("response ended with tool_calls but contained no calls", trace)
		}
	case "length":
		if len(message.ToolCalls) != 0 {
			return reject("provider reached the output limit before completing the tool call batch", trace)
		}
	case "content_filter":
		if len(message.ToolCalls) != 0 {
			return reject("provider filtered the response before completing the tool call batch", trace)
		}
	default:
		return reject("provider returned an unsupported completion finish reason", trace)
	}
	return llm.Response{
		Message:      message,
		FinishReason: choice.FinishReason,
		Usage:        llm.Usage{PromptTokens: result.Usage.PromptTokens, CompletionTokens: result.Usage.CompletionTokens, TotalTokens: result.Usage.TotalTokens},
	}, nil
}

func (c *Client) embeddedError(ctx context.Context, tools []llm.ToolDefinition, resp *http.Response, details *errorDetails, choice *chatChoice) (llm.Response, error) {
	err := &llm.ProviderError{Category: llm.ErrProvider, Message: "the provider reported an error inside the completion; check model availability or try again later"}
	trace := failureTrace{stage: "response_error", choice: choice}
	if details != nil {
		// Only recognized status codes influence classification. The transport
		// status stays 2xx, and this path never enters the HTTP retry loop.
		switch status, _ := strconv.Atoi(details.code()); status {
		case 400, 401, 402, 403, 404, 429, 500, 502, 503, 504:
			delay, _ := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			err = c.statusError(status, *details, resp.Header, delay)
		}
		trace = errorTrace(*details, false)
		trace.stage, trace.choice = "response_error", choice
	}
	err.StatusCode = resp.StatusCode
	c.logFailure(ctx, tools, resp, err, trace)
	return llm.Response{}, err
}

func invalid(message string) error {
	return &llm.ProviderError{Category: llm.ErrInvalidRequest, Message: message}
}
func failure(message string) *llm.ProviderError {
	return &llm.ProviderError{Category: llm.ErrInvalidResponse, Message: message}
}

func transportError(err error) *llm.ProviderError {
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

func (c *Client) statusError(status int, details errorDetails, headers http.Header, delay time.Duration) *llm.ProviderError {
	category := llm.ErrProvider
	message := ""
	var rateLimitScope llm.RateLimitScope
	var retryAfter time.Duration
	switch {
	case status == 400:
		switch strings.ToLower(details.code()) {
		case "invalid_api_key", "incorrect_api_key", "authentication_error", "unauthorized":
			category = llm.ErrAuthentication
			message = "check the configured API key and account permissions"
		case "rate_limit_exceeded":
			category = llm.ErrRateLimited
		case "failed_generation", "tool_use_failed":
			category = llm.ErrToolGeneration
		default:
			if usageQuotaExhausted(details) {
				category = llm.ErrRateLimited
			} else if strings.EqualFold(details.Type, "invalid_request_error") && details.FailedGeneration != nil {
				category = llm.ErrToolGeneration
			} else {
				category = llm.ErrInvalidRequest
				message = invalidRequestDiagnostic(details)
			}
		}
	case status == 401 || status == 403:
		category = llm.ErrAuthentication
		message = "check the configured API key and account or model permissions"
	case status == 402:
		message = "check the provider credit balance, API key spending limit, or account billing"
	case status == 404:
		message = "check the model slug, provider endpoint, and whether the model has a route that supports the requested tools"
	case status == 429:
		category = llm.ErrRateLimited
	case status >= 500 && status <= 599:
		category = llm.ErrUnavailable
		message = "the provider returned a server error; try again later"
	default:
		message = "the provider rejected the request with an unexpected status"
	}
	if category == llm.ErrToolGeneration {
		message = generationDiagnostic(details)
	}
	if category == llm.ErrRateLimited {
		rateLimitScope = classifyRateLimit(details, headers, c.groq)
		message = rateLimitMessage(rateLimitScope)
		if status == http.StatusTooManyRequests && !rateLimitScope.QuotaExhausted() {
			retryAfter = delay
			if retryAfter > maxAutomaticRetryAfter {
				message += "; provider requested a wait longer than Boba's automatic retry limit"
			} else if retryAfter > 0 {
				message += "; provider requested a wait of " + retryAfter.String()
			}
		}
	}
	return &llm.ProviderError{Category: category, StatusCode: status, Message: message, RetryAfter: retryAfter, RateLimitScope: rateLimitScope}
}

// invalidRequestDiagnostic extracts only recognized error codes. Provider
// messages are arbitrary text and can echo prompts, arguments, or credentials.
func invalidRequestDiagnostic(details errorDetails) string {
	switch strings.ToLower(details.code()) {
	case "context_length_exceeded", "maximum_context_length_exceeded":
		return "the request exceeds the model context limit; shorten the conversation or reduce the context budget"
	case "model_not_found", "model_decommissioned":
		return "the configured model is unavailable; check llm.model and the provider endpoint"
	}
	switch strings.ToLower(details.Type) {
	case "invalid_request_error":
		return "the provider rejected the request format; check model compatibility and tool schemas"
	}
	return "the provider rejected the request; check the model, request size, and tool compatibility"
}

type errorDetails struct {
	Code             json.RawMessage  `json:"code"`
	Type             string           `json:"type"`
	Message          string           `json:"message"`
	FailedGeneration *json.RawMessage `json:"failed_generation"`
}

func (e errorDetails) code() string {
	var name string
	if json.Unmarshal(e.Code, &name) == nil {
		return name
	}
	var number int
	if json.Unmarshal(e.Code, &number) == nil {
		return strconv.Itoa(number)
	}
	return ""
}

func providerErrorDetails(body []byte) (errorDetails, bool) {
	var envelope struct {
		Error *errorDetails `json:"error"`
	}
	if len(body) == 0 {
		return errorDetails{}, false
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Error == nil {
		return errorDetails{}, true
	}
	return *envelope.Error, false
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

func usageQuotaExhausted(details errorDetails) bool {
	switch strings.ToLower(details.code()) {
	case "insufficient_quota", "credit_balance_exhausted", "organization_spend_limit_exceeded",
		"project_spend_limit_exceeded", "api_key_spend_limit_exceeded", "organization_usage_limit_exceeded":
		return true
	default:
		return strings.EqualFold(details.Type, "insufficient_quota")
	}
}

func classifyRateLimit(details errorDetails, headers http.Header, groq bool) llm.RateLimitScope {
	message := strings.ToLower(details.Message)
	switch {
	case usageQuotaExhausted(details):
		return llm.RateLimitUsageQuota
	case strings.Contains(message, "tokens per day"), strings.Contains(message, "token per day"), strings.Contains(message, "(tpd)"):
		return llm.RateLimitTokensPerDay
	case strings.Contains(message, "requests per day"), strings.Contains(message, "request per day"), strings.Contains(message, "(rpd)"):
		return llm.RateLimitRequestsPerDay
	case strings.Contains(message, "daily quota"), strings.Contains(message, "daily usage limit"), strings.Contains(message, "daily rate limit"), strings.Contains(message, "daily limit exceeded"):
		return llm.RateLimitDailyQuota
	case strings.Contains(message, "tokens per minute"), strings.Contains(message, "token per minute"), strings.Contains(message, "(tpm)"):
		return llm.RateLimitTokensPerMinute
	case strings.Contains(message, "requests per minute"), strings.Contains(message, "request per minute"), strings.Contains(message, "(rpm)"):
		return llm.RateLimitRequestsPerMinute
	case groq && strings.TrimSpace(headers.Get("X-RateLimit-Remaining-Requests")) == "0":
		// Groq documents its request and token counters as RPD and TPM.
		return llm.RateLimitRequestsPerDay
	case groq && strings.TrimSpace(headers.Get("X-RateLimit-Remaining-Tokens")) == "0":
		return llm.RateLimitTokensPerMinute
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
	case llm.RateLimitDailyQuota:
		return "the provider's daily quota was reached; wait for the daily reset or check account limits"
	case llm.RateLimitUsageQuota:
		return "the provider's usage quota was exhausted; check account usage, billing, and limits"
	default:
		return "the provider did not identify which limit was reached; check the provider's usage limits before retrying"
	}
}
