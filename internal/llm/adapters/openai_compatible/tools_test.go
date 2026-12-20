package openai_compatible

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/llm"
)

func TestToolWireRoundTrip(t *testing.T) {
	const arguments = `{"text": "test"}`
	const toolResponse = `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"fake","arguments":"{\"text\": \"test\"}"}},{"id":"call_2","type":"function","function":{"name":"fake","arguments":"{bad"}}]},"finish_reason":"tool_calls"}],"usage":{"total_tokens":15}}`
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire chatRequest
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if len(wire.Tools) != 1 || wire.ToolChoice != "auto" {
			t.Errorf("tool definitions = %+v, choice = %q", wire.Tools, wire.ToolChoice)
		} else {
			tool := wire.Tools[0]
			if tool.Type != "function" || tool.Function.Name != "fake" || tool.Function.Description != "Test tool" || string(tool.Function.Parameters) != `{"type":"object"}` {
				t.Errorf("wire tool=%+v", tool)
			}
		}
		switch requests.Add(1) {
		case 1:
			io.WriteString(w, toolResponse)
		case 2:
			if len(wire.Messages) != 4 || len(wire.Messages[1].ToolCalls) != 2 {
				t.Errorf("wire history=%+v", wire.Messages)
			} else {
				first, second := wire.Messages[1].ToolCalls[0], wire.Messages[1].ToolCalls[1]
				if first.ID != "call_1" || first.Function.Arguments == nil || *first.Function.Arguments != arguments || second.ID != "call_2" || second.Function.Arguments == nil || *second.Function.Arguments != "{}" {
					t.Errorf("wire calls=%+v", wire.Messages[1].ToolCalls)
				}
				for i, want := range []string{"call_1", "call_2"} {
					if msg := wire.Messages[i+2]; msg.Role != "tool" || msg.ToolCallID != want || msg.Content != "result" {
						t.Errorf("wire result=%+v", msg)
					}
				}
			}
			io.WriteString(w, successJSON)
		default:
			t.Error("unexpected provider request")
		}
	}))
	defer server.Close()
	client, err := NewClient(testConfig(server.URL), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	req := testRequest()
	req.Tools = []llm.ToolDefinition{{Name: "fake", Description: "Test tool", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	response, err := client.Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	calls := response.Message.ToolCalls
	if response.Message.Content != "" || response.FinishReason != "tool_calls" || response.Usage.TotalTokens != 15 || len(calls) != 2 {
		t.Fatalf("response=%+v", response)
	}
	if calls[0].ID != "call_1" || calls[0].Name != "fake" || string(calls[0].Arguments) != arguments || calls[1].ID != "call_2" || string(calls[1].Arguments) != "{bad" {
		t.Fatalf("calls=%+v", calls)
	}
	req.Messages = append(req.Messages, response.Message)
	for _, call := range calls {
		req.Messages = append(req.Messages, llm.Message{Role: llm.RoleTool, Content: "result", ToolCallID: call.ID})
	}
	if _, err := client.Complete(t.Context(), req); !errors.Is(err, llm.ErrInvalidRequest) || requests.Load() != 1 {
		t.Fatalf("invalid arguments sent to provider: %v", err)
	}
	// The agent makes this replacement only after the executor rejects the original call.
	req.Messages[1].ToolCalls[1].Arguments = json.RawMessage(`{}`)
	final, err := client.Complete(context.Background(), req)
	if err != nil || final.Message.Content != "Go uses implicit interfaces." || requests.Load() != 2 {
		t.Fatalf("final=%+v error=%v", final, err)
	}
}

func TestGroqGPTOSSToolOptions(t *testing.T) {
	for _, test := range []struct {
		endpoint, model string
		serial          bool
	}{
		{"https://api.groq.com/openai/v1", "openai/gpt-oss-120b", true},
		{"https://api.groq.com/openai/v1", "openai/gpt-oss-20b", true},
		{"https://api.groq.com/openai/v1", "another-model", false},
		{"https://other.example/v1", "openai/gpt-oss-120b", false},
	} {
		client, err := NewClient(testConfig(test.endpoint), &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var wire chatRequest
			if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
				t.Fatal(err)
			}
			if wire.ToolChoice != "auto" || (wire.ParallelToolCalls != nil) != test.serial ||
				wire.ParallelToolCalls != nil && *wire.ParallelToolCalls ||
				(wire.IncludeReasoning != nil) != test.serial ||
				wire.IncludeReasoning != nil && *wire.IncludeReasoning {
				t.Fatalf("unexpected tool options for %+v: %+v", test, wire)
			}
			const response = `{"choices":[{"message":{"role":"assistant","content":null,"reasoning":"unconsumed","tool_calls":[{"id":"call_groq","type":"function","function":{"name":"fake","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
		})})
		if err != nil {
			t.Fatal(err)
		}
		req := testRequest()
		req.Model = test.model
		req.Tools = []llm.ToolDefinition{{Name: "fake", InputSchema: json.RawMessage(`{"type":"object"}`)}}
		reply, err := client.Complete(t.Context(), req)
		if err != nil || reply.FinishReason != "tool_calls" || reply.Message.Content != "" ||
			len(reply.Message.ToolCalls) != 1 || reply.Message.ToolCalls[0].ID != "call_groq" {
			t.Fatalf("unexpected tool reply: %+v, %v", reply, err)
		}
	}
}

func TestInconsistentToolFinishReason(t *testing.T) {
	for _, test := range []struct{ reason, calls string }{
		{"tool_calls", `[]`},
		{"length", `[{"id":"call_1","type":"function","function":{"name":"fake","arguments":"{}"}}]`},
		{"content_filter", `[{"id":"call_1","type":"function","function":{"name":"fake","arguments":"{}"}}]`},
		{"function_call", `[]`},
		{"unsupported", `[{"id":"call_1","type":"function","function":{"name":"fake","arguments":"{}"}}]`},
	} {
		client, err := NewClient(testConfig("https://example.invalid"), &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			body := `{"choices":[{"message":{"role":"assistant","content":"partial","tool_calls":` + test.calls + `},"finish_reason":"` + test.reason + `"}]}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Complete(t.Context(), testRequest()); !errors.Is(err, llm.ErrProvider) {
			t.Fatalf("%s: %v", test.reason, err)
		}
	}
}

func TestMalformedWireToolCalls(t *testing.T) {
	for _, raw := range []string{
		`{"type":"function","function":{"name":"secret","arguments":"{}"}}`,
		`{"id":"one","type":"other","function":{"name":"secret","arguments":"{}"}}`,
		`{"id":"one","type":"function","function":{"name":"secret","arguments":null}}`,
		`{"id":"one","type":"function","function":{"name":"","arguments":"{}"}}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"text","tool_calls":[`+raw+`]}}]}`)
		}))
		client, err := NewClient(testConfig(server.URL), server.Client())
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		_, err = client.Complete(context.Background(), testRequest())
		server.Close()
		if !errors.Is(err, llm.ErrProvider) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("error=%v", err)
		}
	}
}

func TestHTTPDeadlineRespectsParent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	want, _ := ctx.Deadline()
	client, err := NewClient(testConfig("https://example.invalid"), &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if got, ok := r.Context().Deadline(); !ok || !got.Equal(want) {
			t.Errorf("HTTP deadline=%v, want %v", got, want)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(successJSON))}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Complete(ctx, testRequest()); err != nil {
		t.Fatal(err)
	}
}
