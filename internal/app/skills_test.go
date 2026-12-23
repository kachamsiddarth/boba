package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/radar/events"
	"boba/internal/skills"
)

func skillFixture(t *testing.T) config.Config {
	t.Helper()
	home := t.TempDir()
	t.Setenv("APPDATA", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	cfg := config.Default()
	cfg.Workspace.Root = t.TempDir()
	cfg.Integrations.GitHub.Enabled = false
	cfg.Skills.Enabled = true
	for _, name := range []string{"alpha", "beta"} {
		dir := filepath.Join(cfg.Workspace.Root, ".agents", "skills", name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		content := "---\nname: " + name + "\ndescription: Expertise for " + name + "\nallowed-tools: run_command\n---\nbody-for-" + name
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ref.md"), []byte("reference-for-"+name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

func TestSkillActivationThroughAgentExecutor(t *testing.T) {
	cfg := skillFixture(t)
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{
		skills.LoadTool:     permissions.RequireApproval,
		skills.ResourceTool: permissions.Allow,
	}}
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var calls, approvals int
	var stages []string
	provider := fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		calls++
		system := req.Messages[0].Content
		if !strings.Contains(system, "Expertise for alpha") || !strings.Contains(system, "cannot grant tools") || strings.Contains(system, "body-for-") {
			t.Fatalf("bad catalog injection: %q", system)
		}
		for _, tool := range req.Tools {
			if tool.Name == "run_command" {
				t.Fatal("skill metadata expanded tool access")
			}
		}
		switch calls {
		case 1:
			return skillCalls(llm.ToolCall{ID: "one", Name: skills.LoadTool, Arguments: json.RawMessage(`{"name":"alpha"}`)}), nil
		case 2:
			if last := req.Messages[len(req.Messages)-1]; last.Role != llm.RoleTool || !strings.Contains(last.Content, "body-for-alpha") || strings.Contains(last.Content, "body-for-beta") {
				t.Fatalf("unexpected activation result: %+v", last)
			}
			return skillCalls(
				llm.ToolCall{ID: "two", Name: skills.ResourceTool, Arguments: json.RawMessage(`{"name":"alpha","path":"ref.md"}`)},
				llm.ToolCall{ID: "three", Name: skills.LoadTool, Arguments: json.RawMessage(`{"name":"missing"}`)},
				llm.ToolCall{ID: "four", Name: skills.LoadTool, Arguments: json.RawMessage(`{"name":"beta"}`)},
			), nil
		case 3:
			messages := req.Messages
			if !strings.Contains(messages[len(messages)-3].Content, "reference-for-alpha") ||
				!strings.Contains(messages[len(messages)-2].Content, "unknown skill") ||
				!strings.Contains(messages[len(messages)-1].Content, "body-for-beta") {
				t.Fatal("missing resource or safe diagnostic")
			}
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}, nil
		default:
			t.Fatal("unexpected provider request")
			return llm.Response{}, nil
		}
	})
	s, err := a.newWorkspaceRunService(provider, "model", codingApprovalFunc(func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
		if req.Tool != skills.LoadTool {
			t.Fatalf("unexpected approval: %+v", req)
		}
		approvals++
		return permissions.Approved, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := WithAgentTraceObserver(t.Context(), func(event events.TimedTrace) {
		if strings.HasPrefix(event.Trace.Stage, "skill_") {
			stages = append(stages, event.Trace.Stage)
		}
	})
	if _, err := s.Run(ctx, "Compare alpha and beta"); err != nil || approvals != 3 || calls != 3 ||
		strings.Join(stages, ",") != "skill_loaded,skill_resource_read,skill_load_failed,skill_loaded" {
		t.Fatalf("calls=%d approvals=%d stages=%v err=%v", calls, approvals, stages, err)
	}
}

func TestSkillCatalogDoesNotBypassExplicitDenial(t *testing.T) {
	cfg := skillFixture(t)
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{skills.LoadTool: permissions.Deny}}
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	provider := fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		calls++
		for _, msg := range req.Messages {
			if strings.Contains(msg.Content, "Expertise for") || strings.Contains(msg.Content, "body-for-") {
				t.Fatal("denied skill leaked into request")
			}
		}
		for _, tool := range req.Tools {
			if tool.Name == skills.LoadTool || tool.Name == skills.ResourceTool {
				t.Fatal("denied skill capabilities advertised")
			}
		}
		if calls == 1 {
			return skillCalls(llm.ToolCall{ID: "denied", Name: skills.LoadTool, Arguments: json.RawMessage(`{"name":"alpha"}`)}), nil
		}
		if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "permission policy denies") {
			t.Fatal("executor did not deny skill load")
		}
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}, nil
	})
	s, err := a.newWorkspaceRunService(provider, "model", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Run(t.Context(), "Use alpha"); err != nil || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestSkillContentWithProviderCredentialFailsSafely(t *testing.T) {
	cfg := skillFixture(t)
	catalog, err := DiscoverSkills(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	const credential = "provider-secret-fixture"
	path := filepath.Join(cfg.Workspace.Root, ".agents", "skills", "alpha", "ref.md")
	if err := os.WriteFile(path, []byte("credential: "+credential), 0600); err != nil {
		t.Fatal(err)
	}
	tool := skillTool{scope: skillScope{catalog: catalog}, resource: true, providerKey: credential}
	result, err := tool.Execute(t.Context(), json.RawMessage(`{"name":"alpha","path":"ref.md"}`))
	if err != nil || !strings.HasPrefix(result, "Skill unavailable") || strings.Contains(result, credential) {
		t.Fatal("credential-containing resource was not rejected safely")
	}
}

func skillCalls(calls ...llm.ToolCall) llm.Response {
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}}
}

func TestChildSkillScopeAndToolAllowlist(t *testing.T) {
	cfg := skillFixture(t)
	cfg.LLM = &config.LLM{Provider: "openai-compatible", BaseURL: "https://example.invalid", Model: "fixture", APIKeyEnv: "TEST_KEY", Timeout: "5s"}
	allowed := []string{skills.LoadTool}
	betaOnly := []string{"beta"}
	cfg.Agents = &config.AgentsConfig{Children: map[string]config.AgentConfig{
		"reviewer": {AllowedTools: &allowed, AllowedSkills: &betaOnly},
	}}
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	client := &http.Client{Transport: codingTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		var req childWire
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if r.URL.String() != "https://example.invalid/chat/completions" || r.Header.Get("Authorization") != "Bearer fixture-credential" {
			t.Fatal("unexpected child provider request")
		}
		if len(req.Tools) != 1 || req.Tools[0].Function.Name != skills.LoadTool ||
			!strings.Contains(req.Messages[0].Content, "Expertise for beta") ||
			strings.Contains(req.Messages[0].Content, "Expertise for alpha") {
			t.Fatal("child scope or allowlist not enforced")
		}
		switch calls {
		case 1:
			return childReply(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"load_skill","arguments":"{\"name\":\"alpha\"}"}},{"id":"b","type":"function","function":{"name":"load_skill","arguments":"{\"name\":\"beta\"}"}}]}}]}`, 200), nil
		case 2:
			last := req.Messages[len(req.Messages)-2:]
			if !strings.Contains(last[0].Content, "unknown skill") || strings.Contains(last[0].Content, "body-for-alpha") ||
				!strings.Contains(last[1].Content, "body-for-beta") {
				t.Fatalf("invalid child results: %+v", last)
			}
			return childReply(childText, 200), nil
		default:
			t.Fatal("unexpected child provider request")
			return nil, nil
		}
	})}
	s, err := a.BuildRunService(cfg.LLM, func(string) string { return "fixture-credential" }, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := s.ExecuteChild(t.Context(), "reviewer", ChildTask{Prompt: "Review beta"})
	if got.Status != ChildSucceeded || got.ProviderRequests != 2 || got.ToolAttempts != 2 {
		t.Fatalf("child result: %+v", got)
	}
}
