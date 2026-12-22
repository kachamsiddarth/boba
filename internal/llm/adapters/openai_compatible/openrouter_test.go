package openai_compatible

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"boba/internal/llm"
)

const openRouterBase = "https://openrouter.ai/api/v1"

func TestOpenRouterToolContinuation(t *testing.T) {
	for _, count := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			const args = `{"text": "test"}`
			definition := llm.ToolDefinition{Name: "fake", Description: "Test tool", InputSchema: json.RawMessage(`{"type":"object"}`)}
			calls := 0
			cfg := testConfig(openRouterBase)
			cfg.Model = "openai/gpt-oss-120b" // Exercise the same slug as Groq.
			client, err := NewClient(cfg, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "POST" || r.URL.String() != openRouterBase+"/chat/completions" ||
					r.Header.Get("Authorization") != "Bearer "+testKey || r.Header.Get("Content-Type") != "application/json" {
					t.Fatal("unexpected OpenRouter request metadata")
				}
				var wire chatRequest
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
					t.Fatal(err)
				}
				if wire.Model != cfg.Model || wire.ParallelToolCalls != nil || wire.IncludeReasoning != nil ||
					len(wire.Tools) != 1 || wire.ToolChoice != "auto" {
					t.Fatal("incorrect OpenRouter model or tool options")
				}
				if function := wire.Tools[0].Function; function.Name != definition.Name ||
					function.Description != definition.Description || string(function.Parameters) != string(definition.InputSchema) {
					t.Fatal("tool definition changed")
				}
				body := successJSON
				if count > 0 && calls == 1 {
					var batch []string
					for i := 1; i <= count; i++ {
						batch = append(batch, fmt.Sprintf(`{"id":"call_%d","type":"function","function":{"name":"fake","arguments":%q}}`, i, args))
					}
					body = `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[` +
						strings.Join(batch, ",") + `]},"finish_reason":"tool_calls"}]}`
				}
				if calls == 2 {
					if len(wire.Messages) != count+2 || wire.Messages[0].Role != "user" ||
						wire.Messages[1].Role != "assistant" || len(wire.Messages[1].ToolCalls) != count {
						t.Fatal("missing or reordered tool messages")
					}
					for i, call := range wire.Messages[1].ToolCalls {
						wantID := fmt.Sprintf("call_%d", i+1)
						result := wire.Messages[i+2]
						if call.ID != wantID || call.Function.Arguments == nil || *call.Function.Arguments != args ||
							result.Role != "tool" || result.ToolCallID != wantID || result.Content != "result" {
							t.Fatal("tool arguments, call ID, or result changed")
						}
					}
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})})
			if err != nil {
				t.Fatal(err)
			}
			req := llm.Request{Messages: testRequest().Messages, Tools: []llm.ToolDefinition{definition}}
			reply, err := client.Complete(t.Context(), req)
			if err != nil || len(reply.Message.ToolCalls) != count {
				t.Fatalf("tool count or initial completion: %v", err)
			}
			if count > 0 {
				req.Messages = append(req.Messages, reply.Message)
				for _, call := range reply.Message.ToolCalls {
					req.Messages = append(req.Messages, llm.Message{Role: llm.RoleTool, Content: "result", ToolCallID: call.ID})
				}
				reply, err = client.Complete(t.Context(), req)
			}
			if err != nil || reply.Message.Content != "Go uses implicit interfaces." || reply.Usage.TotalTokens != 10 {
				t.Fatalf("final completion failed: %v", err)
			}
		})
	}
}

func TestOpenRouterErrorsAndRetry(t *testing.T) {
	for _, tc := range []struct {
		name, body, hint, retryAfter string
		status, calls                int
		want                         error
	}{
		{"authentication", `{"error":{"code":401,"message":"credential-sentinel private-reasoning"}}`, "API key", "0", 401, 1, llm.ErrAuthentication},
		{"credits", `{"error":{"code":402,"message":"private-reasoning"}}`, "credit balance", "0", 402, 1, llm.ErrProvider},
		{"rate limit", `{"error":{"code":429,"message":"private-reasoning"}}`, "did not identify", "30", 429, 1, llm.ErrRateLimited},
		{"bounded retry", `{"error":{"code":429,"message":"private-reasoning"}}`, "", "0", 429, 2, nil},
		{"bad gateway", `{"error":{"code":502}}`, "server error", "0", 502, 1, llm.ErrUnavailable},
		{"unavailable", `{"error":{"code":503}}`, "server error", "0", 503, 1, llm.ErrUnavailable},
		{"malformed JSON", `{"private-reasoning":`, "malformed response", "", 200, 1, llm.ErrInvalidResponse},
		{"missing choices", `{}`, "no choices", "", 200, 1, llm.ErrInvalidResponse},
		{"missing call ID", `{"choices":[{"message":{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"fake","arguments":"{}"}}]}}]}`, "missing its ID", "", 200, 1, llm.ErrInvalidResponse},
		{"invalid argument type", `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"fake","arguments":{}}}]}}]}`, "unsupported field types", "", 200, 1, llm.ErrInvalidResponse},
		{"top-level error", `{"error":{"code":429,"message":"private-reasoning"},"choices":[{"message":{"role":"assistant","content":"partial"}}]}`, "rate limit", "0", 200, 1, llm.ErrRateLimited},
		{"choice error", `{"choices":[{"error":{"code":"503","message":"private-reasoning"},"message":{"role":"assistant","content":"partial"}}]}`, "server error", "", 200, 1, llm.ErrUnavailable},
		{"error finish", `{"choices":[{"finish_reason":"error","message":{"role":"assistant","content":"private-reasoning"}}]}`, "inside the completion", "", 200, 1, llm.ErrProvider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			cfg := testConfig(openRouterBase)
			cfg.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			calls := 0
			client, err := NewClient(cfg, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				header := http.Header{}
				header.Set("Retry-After", tc.retryAfter)
				header.Set("X-RateLimit-Remaining-Requests", "0")
				if tc.want == nil && calls == 2 {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(successJSON))}, nil
				}
				return &http.Response{StatusCode: tc.status, Header: header, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})})
			if err != nil {
				t.Fatal(err)
			}
			reply, err := client.Complete(t.Context(), testRequest())
			if !errors.Is(err, tc.want) || calls != tc.calls || !strings.Contains(fmt.Sprint(err), tc.hint) {
				t.Fatalf("unexpected result: error=%v calls=%d", err, calls)
			}
			if tc.want != nil && (reply.Message.Content != "" || len(reply.Message.ToolCalls) != 0) {
				t.Fatal("error returned a usable completion")
			}
			if tc.want != nil {
				var providerErr *llm.ProviderError
				if !errors.As(err, &providerErr) || providerErr.StatusCode != tc.status {
					t.Fatal("diagnostic lost the actual HTTP status")
				}
			}
			for _, sensitive := range []string{testKey, "private-reasoning", "Explain Go"} {
				if strings.Contains(logs.String()+fmt.Sprint(err), sensitive) {
					t.Fatal("provider error disclosed sensitive data")
				}
			}
		})
	}
}

func TestOpenRouterMalformedArgumentStringRemainsVisibleToExecutor(t *testing.T) {
	calls := 0
	client, err := NewClient(testConfig(openRouterBase), &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		const body = `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_bad","type":"function","function":{"name":"fake","arguments":"{bad"}}]},"finish_reason":"tool_calls"}]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	req := testRequest()
	reply, err := client.Complete(t.Context(), req)
	if err != nil || len(reply.Message.ToolCalls) != 1 ||
		reply.Message.ToolCalls[0].ID != "call_bad" || string(reply.Message.ToolCalls[0].Arguments) != "{bad" {
		t.Fatal("adapter discarded or modified the malformed tool request")
	}
	req.Messages = append(req.Messages, reply.Message)
	if _, err := client.Complete(t.Context(), req); !errors.Is(err, llm.ErrInvalidRequest) || calls != 1 {
		t.Fatal("adapter replayed malformed JSON without executor-side normalization")
	}
}

func TestOpenRouterDeadlineAndCancellation(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		cfg := testConfig(openRouterBase)
		cfg.Timeout = 50 * time.Millisecond
		ctx, cancel := context.WithCancel(t.Context())
		client, err := NewClient(cfg, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if canceled {
				cancel()
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		})})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		want := llm.ErrTimeout
		if canceled {
			want = llm.ErrCanceled
		}
		_, err = client.Complete(ctx, testRequest())
		cancel()
		if !errors.Is(err, want) {
			t.Fatalf("canceled=%t: error=%v", canceled, err)
		}
	}
}
