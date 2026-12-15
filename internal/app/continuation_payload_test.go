package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"boba/internal/config"
)

type continuationRequest struct {
	Model      string                `json:"model"`
	Messages   []continuationMessage `json:"messages"`
	Tools      json.RawMessage       `json:"tools,omitempty"`
	ToolChoice string                `json:"tool_choice,omitempty"`
}

type continuationMessage struct {
	Role       string                 `json:"role"`
	Content    string                 `json:"content"`
	ToolCalls  []continuationToolCall `json:"tool_calls,omitempty"`
	ToolCallID string                 `json:"tool_call_id,omitempty"`
}

type continuationToolCall struct {
	ID       string                   `json:"id"`
	Type     string                   `json:"type"`
	Function continuationFunctionCall `json:"function"`
}

type continuationFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

func TestReadFileContinuationUsesValidOpenAIChatPayloadForAnyPath(t *testing.T) {
	actualAgent, err := os.ReadFile(filepath.Join("..", "agent", "agent.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		path    string
		content []byte
	}{
		{name: "agent source", path: "internal/agent/agent.go", content: actualAgent},
		{name: "nested file", path: "nested/readme.txt", content: []byte("first line\nsecond line\n")},
		{name: "space and unicode path", path: "nested/notes ü.txt", content: []byte("Unicode contents: café\n")},
		{name: "larger file", path: "larger.txt", content: []byte(strings.Repeat("a line of file content\n", 400))},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspaceRoot := t.TempDir()
			fullPath := filepath.Join(workspaceRoot, filepath.FromSlash(test.path))
			if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fullPath, test.content, 0o600); err != nil {
				t.Fatal(err)
			}

			const (
				callID = "call_read_file_regression"
				prompt = "Read the requested file and summarize it."
			)
			arguments, err := json.Marshal(struct {
				Path string `json:"path"`
			}{Path: test.path})
			if err != nil {
				t.Fatal(err)
			}

			var requests atomic.Int32
			var firstTools json.RawMessage
			var continuationBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
					t.Errorf("provider request = %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read provider request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var request continuationRequest
				if err := json.Unmarshal(body, &request); err != nil {
					t.Errorf("decode provider request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				requestNumber := requests.Add(1)
				switch requestNumber {
				case 1:
					if request.Model != "fixture-model" || len(request.Messages) != 1 ||
						request.Messages[0].Role != "user" || request.Messages[0].Content != prompt {
						t.Errorf("initial provider messages = %+v", request.Messages)
					}
					if request.ToolChoice != "auto" || !definitionNamesContain(request.Tools, "read_file") {
						t.Errorf("initial request omitted read_file definition or tool_choice: %+v", request)
					}
					firstTools = append(json.RawMessage(nil), request.Tools...)
					_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"read_file","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, callID, string(arguments))
				case 2:
					continuationBody = append([]byte(nil), body...)
					t.Logf("read_file result bytes=%d; continuation request JSON bytes=%d", len(test.content), len(continuationBody))
					if !bytes.Equal(request.Tools, firstTools) {
						t.Errorf("tool definitions changed between requests: first=%s second=%s", firstTools, request.Tools)
					}
					want := continuationRequest{
						Model: "fixture-model",
						Messages: []continuationMessage{
							{Role: "user", Content: prompt},
							{Role: "assistant", Content: "", ToolCalls: []continuationToolCall{{
								ID: callID, Type: "function", Function: continuationFunctionCall{Name: "read_file", Arguments: string(arguments)},
							}}},
							{Role: "tool", Content: string(test.content), ToolCallID: callID},
						},
						Tools: append(json.RawMessage(nil), firstTools...), ToolChoice: "auto",
					}
					wantBody, err := json.Marshal(want)
					if err != nil {
						t.Errorf("marshal expected continuation: %v", err)
					}
					if !bytes.Equal(continuationBody, wantBody) {
						t.Errorf("continuation JSON mismatch\n got: %s\nwant: %s", continuationBody, wantBody)
					}
					if !definitionNamesContain(request.Tools, "read_file") {
						t.Error("continuation request omitted read_file definition")
					}
					_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"File contents received."},"finish_reason":"stop"}]}`)
				default:
					t.Errorf("unexpected provider request %d", requestNumber)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()

			cfg := config.Default()
			cfg.LLM = &config.LLM{Provider: "openai-compatible", BaseURL: server.URL + "/v1", Model: "fixture-model", APIKeyEnv: "BOBA_TEST_KEY", Timeout: "5s"}
			cfg.Workspace.Root = workspaceRoot
			cfg.Workspace.Filesystem.Enabled = true
			cfg.Integrations.GitHub.Enabled = false
			application, err := New(cfg, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			service, err := application.BuildRunService(cfg.LLM, func(string) string { return "test-key" }, server.Client(), nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := service.Run(context.Background(), prompt)
			if err != nil || response.Message.Content != "File contents received." || requests.Load() != 2 {
				t.Fatalf("response=%+v error=%v provider requests=%d", response, err, requests.Load())
			}
		})
	}
}

func definitionNamesContain(raw json.RawMessage, expected string) bool {
	var definitions []struct {
		Type     string `json:"type"`
		Function struct {
			Name       string          `json:"name"`
			Parameters json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &definitions) != nil {
		return false
	}
	for _, definition := range definitions {
		if definition.Type == "function" && definition.Function.Name == expected && len(definition.Function.Parameters) > 0 {
			return true
		}
	}
	return false
}
