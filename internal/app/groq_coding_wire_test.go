package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
)

type codingTransport func(*http.Request) (*http.Response, error)

func (f codingTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGroqFirstCodingRequestWithAllAvailableSchemas(t *testing.T) {
	const prompt = "Build a Go Task Manager. private-prompt-fixture"
	const model = "openai/gpt-oss-120b"
	for _, tc := range []struct {
		name, body string
		want       error
		requests   int
	}{
		{"rejected generation retries once", `{"error":{"code":"tool_use_failed","failed_generation":"private-generation-fixture"}}`, llm.ErrToolGeneration, 2},
		{"invalid request never retried", `{"error":{"code":"invalid_value","type":"invalid_request_error","message":"private-generation-fixture"}}`, llm.ErrInvalidRequest, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configHome := t.TempDir()
			t.Setenv("APPDATA", configHome)
			t.Setenv("XDG_CONFIG_HOME", configHome)
			// The wire fixture expects only the built-in coding instructions.
			// A workspace config can add an orchestrator prompt or change tool availability.
			cfg := config.Default()
			cfg.Logging.Level = "debug"
			_, gitErr := exec.LookPath("git")
			cfg.Workspace = config.Workspace{
				Root:       t.TempDir(),
				Filesystem: config.Category{Enabled: true},
				Git:        config.Category{Enabled: gitErr == nil},
			}
			cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{
				"calculator":       permissions.RequireApproval,
				"list_directory":   permissions.Allow,
				"read_file":        permissions.Allow,
				"file_info":        permissions.Allow,
				"search_files":     permissions.Allow,
				"write_file":       permissions.RequireApproval,
				"create_directory": permissions.RequireApproval,
				"edit_file":        permissions.RequireApproval,
				"run_tests":        permissions.RequireApproval,
				"run_build":        permissions.RequireApproval,
				"run_command":      permissions.RequireApproval,
				"git_status":       permissions.Allow,
				"git_branches":     permissions.Allow,
				"git_log":          permissions.Allow,
				"git_diff":         permissions.Allow,
			}}
			cfg.Integrations.GitHub.Enabled = false
			cfg.LLM = &config.LLM{Provider: "openai-compatible", BaseURL: "https://api.groq.com/openai/v1", Model: model, APIKeyEnv: "BOBA_TEST_KEY", Timeout: "5s"}
			var logs bytes.Buffer
			application, err := New(cfg, &logs)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			var want map[string]any
			client := &http.Client{Transport: codingTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != "https://api.groq.com/openai/v1/chat/completions" || r.Method != "POST" {
					t.Fatal("unexpected completion endpoint")
				}
				var actual map[string]any
				if err := json.NewDecoder(r.Body).Decode(&actual); err != nil {
					t.Fatal(err)
				}
				if calls == 2 {
					messages, ok := actual["messages"].([]any)
					if !ok || len(messages) != 3 {
						t.Fatal("expected one corrective system message on retry")
					}
					hint, ok := messages[0].(map[string]any)
					content, _ := hint["content"].(string)
					if !ok || hint["role"] != "system" || !strings.Contains(content, "Continue the user's task") {
						t.Fatal("missing corrective instruction")
					}
					actual["messages"] = messages[1:]
				}
				if !reflect.DeepEqual(actual, want) {
					t.Fatal("provider payload differed from the model, messages, and registered tool schemas")
				}
				header := make(http.Header)
				header.Set("X-Request-Id", "req_01codingfixture")
				return &http.Response{StatusCode: 400, Header: header, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			service, err := application.BuildRunService(cfg.LLM, func(string) string { return "fixture-api-key" }, client,
				codingApprovalFunc(func(context.Context, permissions.ApprovalRequest) (permissions.Outcome, error) {
					t.Fatal("provider rejection cannot request approval")
					return permissions.Rejected, nil
				}))
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()

			definitions := service.ToolDefinitions()
			wantTools := make([]any, 0, len(definitions))
			names := make(map[string]bool)
			for _, tool := range definitions {
				var schema map[string]any
				if err := json.Unmarshal(tool.InputSchema, &schema); err != nil || schema["type"] != "object" {
					t.Fatalf("bad schema for %s", tool.Name)
				}
				names[tool.Name] = true
				wantTools = append(wantTools, map[string]any{"type": "function", "function": map[string]any{
					"name": tool.Name, "description": tool.Description, "parameters": schema,
				}})
				if tool.Name == "run_tests" {
					properties, ok := schema["properties"].(map[string]any)
					if !ok || properties["target"] == nil || schema["required"] != nil || schema["additionalProperties"] != false {
						t.Fatal("run_tests target must be optional and retain the closed object schema")
					}
				}
			}
			for _, name := range []string{"list_directory", "read_file", "file_info", "search_files", "write_file", "create_directory", "edit_file", "run_tests", "run_build", "run_command"} {
				if !names[name] {
					t.Fatalf("missing coding tool %s", name)
				}
			}
			if cfg.Workspace.Git.Enabled && (!names["git_status"] || !names["git_diff"]) {
				t.Fatal("missing configured Git tools")
			}
			want = map[string]any{
				"model": model, "tool_choice": "auto", "parallel_tool_calls": false, "include_reasoning": false,
				"tools": wantTools, "messages": []any{
					map[string]any{"role": "system", "content": codingInstructions},
					map[string]any{"role": "user", "content": prompt},
				},
			}
			attempts := 0
			_, turn, err := service.Continue(WithToolObserver(t.Context(), func(string) { attempts++ }), nil, prompt)
			if !errors.Is(err, tc.want) || calls != tc.requests || attempts != 0 || len(turn) != 0 {
				t.Fatalf("requests=%d attempts=%d turn=%d err=%v", calls, attempts, len(turn), err)
			}
			if strings.Count(logs.String(), `"http_status":400`) != tc.requests ||
				!strings.Contains(logs.String(), "req_01codingfixture") {
				t.Fatal("failed requests were not logged through the application logger")
			}
			for _, sensitive := range []string{"private-prompt-fixture", "private-generation-fixture", "fixture-api-key"} {
				if strings.Contains(logs.String(), sensitive) || strings.Contains(err.Error(), sensitive) {
					t.Fatal("provider diagnostics exposed private content")
				}
			}
		})
	}
}
