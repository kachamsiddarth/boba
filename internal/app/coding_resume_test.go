package app

import (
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

	"boba/internal/agent"
	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
)

func TestCodingContinuationKeepsApprovedDirectoryAcrossProviderFailures(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("APPDATA", configHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	const id = "call_create_directory"
	const args = `{"path":"boba-test"}`
	const prompt = "Create boba-test."
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		requests int32
		want     error
	}{
		{"success", 0, "", 2, nil},
		{"server unavailable", 503, `{"error":{"message":"private-fixture"}}`, 2, llm.ErrUnavailable},
		{"rejected generation", 400, `{"error":{"code":"tool_use_failed","failed_generation":"private-fixture"}}`, 3, llm.ErrToolGeneration},
		{"empty assistant", 200, `{"choices":[{"message":{"role":"assistant","content":null}}]}`, 3, llm.ErrInvalidResponse},
		{"malformed JSON", 200, `{"private-fixture":`, 3, llm.ErrInvalidResponse},
		{"incomplete tool call", 200, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"create_directory"}}]}}]}`, 3, llm.ErrInvalidResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request continuationRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error("could not decode test request")
					w.WriteHeader(500)
					return
				}
				n := requests.Add(1)
				if request.ToolChoice != "auto" || !definitionNamesContain(request.Tools, "create_directory") {
					t.Error("missing authorized create_directory definition")
				}
				if n == 1 {
					_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":%q,"type":"function","function":{"name":"create_directory","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, id, args)
					return
				}
				messages := request.Messages
				for len(messages) > 0 && messages[0].Role == "system" {
					messages = messages[1:]
				}
				if len(messages) != 3 || messages[0].Role != "user" || messages[0].Content != prompt ||
					messages[1].Role != "assistant" || len(messages[1].ToolCalls) != 1 ||
					messages[1].ToolCalls[0].ID != id || messages[1].ToolCalls[0].Function.Arguments != args ||
					messages[2].Role != "tool" || messages[2].ToolCallID != id ||
					!strings.Contains(messages[2].Content, `"status":"ok"`) {
					t.Error("continuation did not carry the original successful exchange")
				}
				if tc.status != 0 && n <= tc.requests {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Directory created."},"finish_reason":"stop"}]}`)
			}))
			defer server.Close()

			cfg := config.Default()
			cfg.Workspace.Root = workspace
			cfg.Workspace.Filesystem.Enabled = true
			cfg.Integrations.GitHub.Enabled = false
			cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{"create_directory": permissions.RequireApproval}}
			cfg.LLM = &config.LLM{Provider: "openai-compatible", BaseURL: server.URL, Model: "openai/gpt-oss-120b", APIKeyEnv: "BOBA_TEST_KEY", Timeout: "5s"}
			application, err := New(cfg, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			approvals, executions := 0, 0
			service, err := application.BuildRunService(cfg.LLM, func(string) string { return "fixture-key" }, server.Client(),
				codingApprovalFunc(func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
					approvals++
					if req.Tool != "create_directory" {
						t.Error("unexpected tool approval")
					}
					return permissions.Approved, nil
				}))
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			ctx := WithToolObserver(t.Context(), func(string) { executions++ })
			reply, turn, err := service.Continue(ctx, nil, prompt)
			if !errors.Is(err, tc.want) || requests.Load() != tc.requests {
				t.Fatalf("error=%v, requests=%d", err, requests.Load())
			}
			if tc.want != nil {
				var paused *agent.PausedTurn
				if !errors.As(err, &paused) || !paused.CanResume() || len(turn) != 0 || strings.Contains(err.Error(), "private-fixture") {
					t.Fatalf("unexpected pause: %v", err)
				}
				info, statErr := os.Stat(filepath.Join(workspace, "boba-test"))
				if statErr != nil || !info.IsDir() {
					t.Fatalf("directory was not created before pausing: %v", statErr)
				}
				reply, turn, err = service.Resume(ctx, paused)
				if requests.Load() != tc.requests+1 || paused.CanResume() {
					t.Fatal("continuation did not consume the paused turn exactly once")
				}
				if _, _, replayErr := service.Resume(ctx, paused); replayErr == nil || requests.Load() != tc.requests+1 {
					t.Fatal("previous continuation was reusable")
				}
			}
			if err != nil || reply.Message.Content != "Directory created." || llm.ValidateCompletedTurn(turn) != nil ||
				approvals != 1 || executions != 1 {
				t.Fatalf("error=%v, approvals=%d, executions=%d, messages=%d", err, approvals, executions, len(turn))
			}
		})
	}
}
