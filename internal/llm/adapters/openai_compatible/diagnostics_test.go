package openai_compatible

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"boba/internal/llm"
)

func TestProviderFailureDiagnosticsDoNotExposeResponses(t *testing.T) {
	const safeRequestID = "req_01fixture1234"
	for _, tc := range []struct {
		name, body, stage, code, finish, requestID string
		status, calls                              int
		parseFailed, knownTool                     bool
		category                                   error
	}{
		{"Groq invalid arguments", `{"error":{"code":"tool_use_failed","message":"Authorization: Bearer credential-sentinel","failed_generation":{"reason":"Tool call arguments are not valid JSON","tool_name":"read_file","tool_call_id":"private-call-id","attempted_arguments":"private-input"}}}`,
			"http_status", "tool_use_failed", "", safeRequestID, 400, -1, false, true, llm.ErrToolGeneration},
		{"opaque generation", `{"error":{"code":"failed_generation","failed_generation":"private-input"},"x_groq":{"id":"` + safeRequestID + `"}}`,
			"http_status", "failed_generation", "", "", 400, -1, false, false, llm.ErrToolGeneration},
		{"unknown HTTP error", `{"error":{"code":"private-input","message":"private-input"}}`,
			"http_status", "unrecognized", "", "private-input", 400, -1, false, false, llm.ErrInvalidRequest},
		{"malformed HTTP error", `{"error":["private-input"]}`,
			"http_status", "", "", safeRequestID, 502, -1, true, false, llm.ErrUnavailable},
		{"unsupported response structure", `{"output":[{"text":"private-input"}]}`,
			"response_message", "", "", safeRequestID, 200, -1, true, false, llm.ErrInvalidResponse},
		{"invalid JSON", `{"choices":[private-input}`,
			"response_json", "", "", safeRequestID, 200, -1, true, false, llm.ErrInvalidResponse},
		{"missing tool ID", `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"read_file","arguments":"private-input"}}]}}]}`,
			"response_message", "", "tool_calls", safeRequestID, 200, 1, true, true, llm.ErrInvalidResponse},
		{"empty assistant", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":null}}]}`,
			"response_message", "", "stop", safeRequestID, 200, 0, true, false, llm.ErrInvalidResponse},
		{"unknown finish reason", `{"choices":[{"finish_reason":"private-input","message":{"role":"assistant","content":"private-input","tool_calls":[{"id":"private-call-id","type":"function","function":{"name":"private-input","arguments":"{}"}}]}}]}`,
			"finish_reason", "", "unrecognized", safeRequestID, 200, 1, false, false, llm.ErrInvalidResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			cfg := testConfig("https://api.groq.com/openai/v1")
			cfg.Logger = slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
			client, err := NewClient(cfg, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				header := make(http.Header)
				if tc.requestID != "" {
					header.Set("X-Request-Id", tc.requestID)
				}
				return &http.Response{StatusCode: tc.status, Header: header, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})})
			if err != nil {
				t.Fatal(err)
			}
			req := testRequest()
			req.Tools = []llm.ToolDefinition{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}}
			_, err = client.Complete(t.Context(), req)
			var providerErr *llm.ProviderError
			if !errors.Is(err, tc.category) || !errors.As(err, &providerErr) || providerErr.StatusCode != tc.status {
				t.Fatalf("provider error classification: %v", err)
			}
			if tc.name == "Groq invalid arguments" && !strings.Contains(err.Error(), "not valid JSON") {
				t.Fatal("missing sanitized generation detail")
			}
			for _, sensitive := range []string{"private-input", "private-call-id", testKey, "Authorization", "Bearer"} {
				if strings.Contains(output.String(), sensitive) || strings.Contains(err.Error(), sensitive) {
					t.Fatalf("provider supplied content leaked: %q", sensitive)
				}
			}
			var log struct {
				Status      int    `json:"http_status"`
				Code        string `json:"provider_code"`
				Diagnostic  string `json:"diagnostic"`
				Stage       string `json:"stage"`
				Finish      string `json:"finish_reason"`
				RequestID   string `json:"request_id"`
				ParseFailed bool   `json:"parse_failed"`
				CallCount   *int   `json:"tool_call_count"`
				Calls       []struct {
					Name        string `json:"name"`
					Fingerprint string `json:"id_fingerprint"`
				} `json:"tool_calls"`
			}
			if err := json.Unmarshal(output.Bytes(), &log); err != nil {
				t.Fatal(err)
			}
			wantsSafeID := tc.requestID == safeRequestID || strings.Contains(tc.body, `"x_groq"`)
			if log.Status != tc.status || log.Code != tc.code || log.Diagnostic != providerErr.Error() || log.Stage != tc.stage ||
				log.Finish != tc.finish || log.ParseFailed != tc.parseFailed ||
				(log.RequestID == safeRequestID) != wantsSafeID ||
				(log.CallCount == nil) != (tc.calls < 0) || (log.CallCount != nil && *log.CallCount != tc.calls) {
				t.Fatalf("unexpected diagnostic: %+v", log)
			}
			if (len(log.Calls) > 0 && log.Calls[0].Name == "read_file") != tc.knownTool {
				t.Fatalf("unexpected tool metadata: %+v", log.Calls)
			}
			if strings.Contains(tc.body, "private-call-id") && (len(log.Calls) == 0 || log.Calls[0].Fingerprint == "") {
				t.Fatal("tool call association was not recorded")
			}
		})
	}
}
