package openai_compatible

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"boba/internal/llm"
)

var requestIDPattern = regexp.MustCompile(`(?i)^(req_[a-z0-9_-]{8,64}|[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12})$`)

type failedCall struct {
	Reason string `json:"reason"`
	ID     string `json:"tool_call_id"`
	Name   string `json:"tool_name"`
}

func (e errorDetails) failedCall() failedCall {
	var call failedCall
	if e.FailedGeneration != nil && json.Unmarshal(*e.FailedGeneration, &call) != nil {
		return failedCall{}
	}
	return call
}

func generationDiagnostic(details errorDetails) string {
	// Provider error text can contain the entire attempted generation.
	switch strings.ToLower(strings.TrimSpace(details.failedCall().Reason)) {
	case "tool call arguments are not valid json":
		return "provider reported that the generated tool arguments were not valid JSON"
	}
	switch strings.ToLower(strings.TrimSpace(details.Message)) {
	case "invalid tool call generated":
		return "provider reported an invalid tool call"
	default:
		return ""
	}
}

type failureTrace struct {
	stage, code string
	parseFailed bool
	choice      *chatChoice
	failed      failedCall
	body        []byte
}

func errorTrace(details errorDetails, malformed bool) failureTrace {
	code := strings.ToLower(details.code())
	switch code {
	case "", "failed_generation", "tool_use_failed", "invalid_api_key", "incorrect_api_key",
		"authentication_error", "unauthorized", "rate_limit_exceeded", "insufficient_quota",
		"credit_balance_exhausted", "organization_spend_limit_exceeded", "project_spend_limit_exceeded",
		"api_key_spend_limit_exceeded", "organization_usage_limit_exceeded", "context_length_exceeded",
		"maximum_context_length_exceeded", "model_not_found", "model_decommissioned",
		"invalid_request_error", "invalid_type", "invalid_value", "unsupported_value", "unknown_parameter":
	default:
		code = "unrecognized"
	}
	return failureTrace{stage: "http_status", code: code, parseFailed: malformed, failed: details.failedCall()}
}

func (c *Client) logFailure(ctx context.Context, tools []llm.ToolDefinition, resp *http.Response, err *llm.ProviderError, trace failureTrace) {
	if c.logger == nil || !c.logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	fields := []slog.Attr{
		slog.String("stage", trace.stage), slog.Int("http_status", err.StatusCode),
		slog.String("provider_code", trace.code), slog.String("diagnostic", err.Error()),
		slog.Bool("parse_failed", trace.parseFailed),
	}
	if resp != nil {
		ids := resp.Header.Values("X-Request-Id")
		requestID := ""
		switch {
		case len(ids) == 1:
			requestID = ids[0]
		case len(ids) == 0 && c.groq && len(trace.body) != 0:
			var metadata struct {
				Groq struct {
					ID string `json:"id"`
				} `json:"x_groq"`
			}
			if json.Unmarshal(trace.body, &metadata) == nil {
				requestID = metadata.Groq.ID
			}
		}
		if requestIDPattern.MatchString(requestID) && !strings.Contains(requestID, c.apiKey) {
			fields = append(fields, slog.String("request_id", requestID))
		}
	}
	type callDiagnostic struct {
		IDFingerprint string `json:"id_fingerprint,omitempty"`
		Name          string `json:"name,omitempty"`
	}
	var calls []callDiagnostic
	addCall := func(id, name string) {
		var call callDiagnostic
		// Fingerprint opaque response IDs to correlate logs without emitting
		// arbitrary provider output. Only names sent by Boba can appear here.
		if id != "" {
			sum := sha256.Sum256([]byte(id))
			call.IDFingerprint = hex.EncodeToString(sum[:8])
		}
		if name != "" && !strings.Contains(name, c.apiKey) &&
			slices.ContainsFunc(tools, func(tool llm.ToolDefinition) bool { return tool.Name == name }) {
			call.Name = name
		}
		if call.IDFingerprint != "" || call.Name != "" {
			calls = append(calls, call)
		}
	}
	switch {
	case trace.choice != nil:
		choice := trace.choice
		finish := choice.FinishReason
		switch finish {
		case "", "stop", "tool_calls", "length", "content_filter", "function_call", "error":
		default:
			finish = "unrecognized"
		}
		fields = append(fields, slog.String("finish_reason", finish), slog.Int("tool_call_count", len(choice.Message.ToolCalls)))
		for _, call := range choice.Message.ToolCalls[:min(8, len(choice.Message.ToolCalls))] {
			addCall(call.ID, call.Function.Name)
		}
	case trace.failed.ID != "" || trace.failed.Name != "":
		fields = append(fields, slog.Bool("attempted_tool_call", true))
		addCall(trace.failed.ID, trace.failed.Name)
	}
	if len(calls) > 0 {
		fields = append(fields, slog.Any("tool_calls", calls))
	}
	c.logger.LogAttrs(ctx, slog.LevelDebug, "provider request failed", fields...)
}
