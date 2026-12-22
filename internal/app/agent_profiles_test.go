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
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"boba/internal/agent"
	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
)

func TestOrchestratorProfileControlsProviderInstructionsAndTools(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace.Root = t.TempDir()
	cfg.Workspace.Filesystem.Enabled = true
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{
		"read_file": permissions.Allow, "list_directory": permissions.Deny,
		"calculator": permissions.RequireApproval, "run_tests": permissions.RequireApproval,
	}}
	cfg.LLM = &config.LLM{Provider: "groq", BaseURL: "https://api.groq.com/openai/v1",
		Model: "legacy", APIKeyEnv: "GROQ_API_KEY", Timeout: "2s"}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if r.URL.Path != "/api/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer mock-router-value" {
			t.Error("wrong provider endpoint or credential")
		}
		var req struct {
			Model    string
			Tools    []struct{ Function struct{ Name string } }
			Messages []struct {
				Role, Content string
				ToolCallID    string `json:"tool_call_id"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Model != "mom-model" || len(req.Tools) != 1 || req.Tools[0].Function.Name != "calculator" {
			t.Error("wrong orchestrator model or tool advertisement")
		}
		if len(req.Messages) == 0 || req.Messages[0].Role != "system" ||
			req.Messages[0].Content != codingInstructions+"\n\nCoordinate this task." {
			t.Error("missing composed orchestrator instruction")
		}
		switch n {
		case 1:
			io.WriteString(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
				{"id":"excluded","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"example.go\"}"}},
				{"id":"global-deny","type":"function","function":{"name":"list_directory","arguments":"{\"path\":\".\"}"}},
				{"id":"approved","type":"function","function":{"name":"calculator","arguments":"{\"expression\":\"2+2\"}"}}]}}]}`)
		case 2:
			got := make(map[string]string)
			for _, message := range req.Messages {
				if message.Role == "tool" {
					got[message.ToolCallID] = message.Content
				}
			}
			for _, id := range []string{"excluded", "global-deny"} {
				if !strings.Contains(got[id], "permission policy denies it") {
					t.Errorf("tool %s was not denied at execution", id)
				}
			}
			if got["approved"] != "4" {
				t.Errorf("approved calculator result: %q", got["approved"])
			}
			io.WriteString(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"over-budget","type":"function","function":{"name":"calculator","arguments":"{\"expression\":\"1+1\"}"}}]}}]}`)
		default:
			t.Error("orchestrator exceeded its provider request budget")
		}
	}))
	defer server.Close()
	cfg.ProviderProfiles = map[string]config.LLM{
		"router": {Provider: "openrouter", BaseURL: server.URL + "/api/v1", Model: "profile-model", APIKeyEnv: "OPENROUTER_API_KEY", Timeout: "2s"},
		"unused": {Provider: "openrouter", BaseURL: "https://example.invalid/v1", Model: "child-model", APIKeyEnv: "UNUSED_API_KEY", Timeout: "2s"},
	}
	allowed, childTools, limit := []string{"list_directory", "calculator"}, []string{"git_diff"}, 2
	cfg.Agents = &config.AgentsConfig{
		Orchestrator: &config.AgentConfig{ProviderProfile: "router", Model: "mom-model", SystemPrompt: "Coordinate this task.",
			AllowedTools: &allowed, MaxProviderRequests: &limit},
		Children: map[string]config.AgentConfig{"reviewer": {ProviderProfile: "unused", AllowedTools: &childTools}},
	}
	var logs bytes.Buffer
	a, err := New(cfg, &logs)
	if err != nil {
		t.Fatal(err)
	}
	var approvals int
	var lookups []string
	service, err := a.BuildRunService(cfg.LLM, func(key string) string {
		lookups = append(lookups, key)
		return "mock-router-value"
	}, server.Client(), codingApprovalFunc(func(_ context.Context, request permissions.ApprovalRequest) (permissions.Outcome, error) {
		approvals++
		if request.Tool != "calculator" {
			return permissions.Rejected, fmt.Errorf("unexpected tool %s", request.Tool)
		}
		return permissions.Approved, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if effective := a.OrchestratorLLM(cfg.LLM); effective.Provider != "openrouter" || effective.Model != "mom-model" ||
		a.radarCapture.ProviderKeyEnv != "OPENROUTER_API_KEY" || !slices.Equal(lookups, []string{"OPENROUTER_API_KEY"}) {
		t.Fatal("credential lookup, metadata, or capture redaction used the wrong profile")
	}
	if !strings.Contains(logs.String(), "child profile tool unavailable") {
		t.Fatal("disabled child tool was not reported against the composed registry")
	}
	_, err = service.Run(t.Context(), "Verify tooling")
	if !errors.Is(err, agent.ErrLimit) || requests.Load() != 2 || approvals != 1 {
		t.Fatalf("error=%v requests=%d approvals=%d", err, requests.Load(), approvals)
	}
}

func TestOrchestratorEmptyToolList(t *testing.T) {
	cfg := config.Default()
	cfg.LLM = &config.LLM{Provider: "openai-compatible", BaseURL: "https://example.invalid/v1", Model: "fake",
		APIKeyEnv: "KEY_ENV", Timeout: "2s"}
	empty := []string{}
	cfg.Agents = &config.AgentsConfig{Orchestrator: &config.AgentConfig{AllowedTools: &empty}}
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	service, err := a.newWorkspaceRunService(fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		if len(req.Tools) != 0 {
			t.Fatal("empty allowlist exposed tools")
		}
		calls++
		if calls == 1 {
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "blocked", Name: "calculator", Arguments: json.RawMessage(`{"expression":"2+2"}`)},
			}}}, nil
		}
		if result := req.Messages[len(req.Messages)-1]; !strings.Contains(result.Content, "permission policy denies it") {
			t.Fatalf("empty allowlist allowed execution: %+v", result)
		}
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}, nil
	}), "fake", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if _, err := service.Run(t.Context(), "Verify empty list"); err != nil || calls != 2 {
		t.Fatalf("error=%v calls=%d", err, calls)
	}
}
