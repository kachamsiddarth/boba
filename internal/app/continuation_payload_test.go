package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
)

func TestGroqToolContinuationRecoversOnceWithoutReexecuting(t *testing.T) {
	const fileText = "temporary repository source\n"
	const prompt = "Explain the agent loop."
	firstArgs, err := json.Marshal(map[string]string{"path": `internal\agent.go`})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		deny      bool
		rejection string
		repeat    bool
		requests  int32
		wantErr   error
	}{
		{name: "generation retry", rejection: `{"error":{"type":"invalid_request_error","failed_generation":{"attempted_arguments":"mock-private-generation"}}}`, requests: 3},
		{name: "generation retry exhausted", rejection: `{"error":{"code":"tool_use_failed","failed_generation":"mock-private-generation"}}`, repeat: true, requests: 3, wantErr: llm.ErrToolGeneration},
		{name: "unrelated bad request", rejection: `{"error":{"type":"invalid_request_error","message":"mock-private-generation"}}`, requests: 2, wantErr: llm.ErrInvalidRequest},
		{name: "denied tool remains denied", deny: true, requests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "internal"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "internal", "agent.go"), []byte(fileText), 0600); err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			var rejectedRequest continuationRequest
			wantResult := fileText
			if tc.deny {
				wantResult = "Tool error: " + tools.ErrPermissionDenied.Error()
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(500)
					return
				}
				var request continuationRequest
				if err := json.Unmarshal(data, &request); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				switch n := requests.Add(1); n {
				case 1:
					hasRead := definitionNamesContain(request.Tools, "read_file")
					if request.Model != "openai/gpt-oss-120b" || hasRead == tc.deny ||
						hasRead && !strings.Contains(string(request.Tools), `"required":["path"]`) {
						t.Errorf("incorrect model or read_file definition: %+v", request)
					}
					_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[
						{"id":"call_read","type":"function","function":{"name":"read_file","arguments":%q}},
						{"id":"call_unknown","type":"function","function":{"name":"unknown_tool","arguments":"{}"}},
						{"id":"call_bad","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}
					]},"finish_reason":"tool_calls"}]}`, string(firstArgs))
				case 2, 3:
					if n == 3 {
						if len(request.Messages) == 0 || request.Messages[0].Role != "system" ||
							!strings.Contains(request.Messages[0].Content, "Do not repeat completed operations") {
							t.Error("generation retry omitted the corrective instruction")
						} else {
							request.Messages = request.Messages[1:]
						}
					}
					want := []continuationMessage{
						{Role: "tool", ToolCallID: "call_read", Content: wantResult},
						{Role: "tool", ToolCallID: "call_unknown", Content: "Tool error: " + tools.ErrUnknownTool.Error()},
						{Role: "tool", ToolCallID: "call_bad", Content: "Tool error: " + tools.ErrInvalidArguments.Error()},
					}
					if len(request.Messages) != 5 || request.Messages[1].Role != "assistant" || len(request.Messages[1].ToolCalls) != 3 {
						t.Errorf("incorrect continuation: %+v", request.Messages)
					} else {
						calls := request.Messages[1].ToolCalls
						if calls[0].Function.Arguments != string(firstArgs) || calls[2].Function.Arguments != "{}" {
							t.Errorf("incorrect replayed calls: %+v", calls)
						}
						for i, result := range request.Messages[2:] {
							if result.Role != want[i].Role || result.ToolCallID != want[i].ToolCallID || result.Content != want[i].Content ||
								calls[i].ID != result.ToolCallID {
								t.Errorf("result %d mismatch: %+v", i, result)
							}
						}
					}
					if n == 3 {
						retry, _ := json.Marshal(request)
						original, _ := json.Marshal(rejectedRequest)
						if !bytes.Equal(retry, original) {
							t.Error("generation retry changed more than the corrective instruction")
						}
					}
					if tc.rejection != "" && (n == 2 || tc.repeat) {
						rejectedRequest = request
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, tc.rejection)
						return
					}
					_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Finished."},"finish_reason":"stop"}]}`)
				default:
					t.Error("uncontrolled provider request")
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer server.Close()
			cfg := config.Default()
			cfg.Workspace.Root = root
			cfg.Workspace.Filesystem.Enabled = true
			cfg.Integrations.GitHub.Enabled = false
			cfg.LLM = &config.LLM{Provider: "openai-compatible", BaseURL: server.URL + "/openai/v1", Model: "openai/gpt-oss-120b", APIKeyEnv: "BOBA_TEST_KEY", Timeout: "5s"}
			if tc.deny {
				cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{"read_file": permissions.Deny}}
			}
			application, err := New(cfg, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			service, err := application.BuildRunService(cfg.LLM, func(string) string { return "test-key" }, server.Client(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			attempts := 0
			ctx := WithToolObserver(t.Context(), func(string) { attempts++ })
			response, turn, err := service.Continue(ctx, nil, prompt)
			if !errors.Is(err, tc.wantErr) || requests.Load() != tc.requests || attempts != 3 {
				t.Fatalf("error %v; provider requests %d; tool attempts %d", err, requests.Load(), attempts)
			}
			if tc.wantErr != nil {
				if len(turn) != 0 || strings.Contains(err.Error(), "mock-private-generation") {
					t.Fatalf("failed request leaked data or returned a partial turn: %v", err)
				}
				return
			}
			if response.Message.Content != "Finished." || llm.ValidateCompletedTurn(turn) != nil {
				t.Fatalf("invalid completed turn: %+v", turn)
			}
			if _, err := json.Marshal(turn); err != nil {
				t.Fatalf("completed turn cannot be stored: %v", err)
			}
		})
	}
}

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
