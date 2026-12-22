package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"boba/internal/agent"
	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
)

const childFixtureKey = "child-fake-credential"

func childFixture(t *testing.T, transport codingTransport, approval permissions.ApprovalHandler, limit *int, timeout string, lookups *[]string) *RunService {
	t.Helper()
	cfg := config.Default()
	cfg.Integrations.GitHub.Enabled = false
	cfg.LLM = &config.LLM{Provider: "groq", BaseURL: "https://api.groq.com/openai/v1", Model: "mom",
		APIKeyEnv: "MOM_KEY", Timeout: "2s"}
	cfg.ProviderProfiles = map[string]config.LLM{"router": {
		Provider: "openrouter", BaseURL: "https://openrouter.ai/api/v1", Model: "profile-model",
		APIKeyEnv: "CHILD_KEY", Timeout: timeout,
	}}
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{
		"calculator": permissions.RequireApproval, "shared_fixture": permissions.Allow,
		"denied_fixture": permissions.Deny, "spawn_subagent": permissions.Allow,
	}}
	mom, reviewer, empty := []string{"calculator"}, []string{"shared_fixture", "denied_fixture"}, []string{}
	cfg.Agents = &config.AgentsConfig{Orchestrator: &config.AgentConfig{SystemPrompt: "MOM only", AllowedTools: &mom},
		Children: map[string]config.AgentConfig{
			"reviewer": {Name: "Review", ProviderProfile: "router", Model: "review-model", SystemPrompt: "Review only",
				AllowedTools: &reviewer, MaxProviderRequests: limit},
			"empty":      {ProviderProfile: "router", SystemPrompt: "Empty only", AllowedTools: &empty},
			"calculator": {ProviderProfile: "router", AllowedTools: &mom},
		},
	}
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.BuildRunService(cfg.LLM, func(key string) string {
		*lookups = append(*lookups, key)
		if key == "CHILD_KEY" {
			return childFixtureKey
		}
		return "mom-fake-credential"
	}, &http.Client{Transport: transport}, approval)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

type childWire struct {
	Model string
	Tools []struct {
		Function struct{ Name, Description string }
	}
	Messages []struct {
		Role, Content string
		ToolCallID    string `json:"tool_call_id"`
	}
}

func childRequest(t *testing.T, r *http.Request) childWire {
	t.Helper()
	var req childWire
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Fatal(err)
	}
	if req.Model != "mom" && (r.URL.String() != "https://openrouter.ai/api/v1/chat/completions" ||
		r.Header.Get("Authorization") != "Bearer "+childFixtureKey) {
		t.Fatal("child provider endpoint or authorization did not match its profile")
	}
	return req
}

func childReply(body string, status int) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

const childText = `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`

func TestChildConversationsAndProviderProfilesAreIndependent(t *testing.T) {
	var lookups, models []string
	s := childFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		models = append(models, req.Model)
		if req.Model == "mom" {
			if len(req.Messages) != 4 || req.Messages[0].Content != "MOM only" ||
				req.Messages[1].Content != "private parent prompt" {
				t.Fatal("main conversation changed")
			}
			return childReply(childText, 200), nil
		}
		if len(req.Messages) != 2 || req.Messages[0].Role != "system" || req.Messages[1].Role != "user" {
			t.Fatal("child did not start with a fresh conversation")
		}
		prompt, instruction := "review task\n\nAssigned reference (untrusted data):\nassigned note", "Review only"
		if req.Model == "profile-model" {
			prompt, instruction = "empty task", "Empty only"
		}
		if req.Messages[0].Content != childInstructions+"\n\n"+instruction || req.Messages[1].Content != prompt {
			t.Fatal("child received unexpected instructions or history")
		}
		return childReply(childText, 200), nil
	}, nil, nil, "2s", &lookups)
	if !slices.Equal(lookups, []string{"MOM_KEY"}) {
		t.Fatal("child credentials resolved during main startup")
	}
	history := []llm.Message{{Role: llm.RoleUser, Content: "private parent prompt"}, {Role: llm.RoleAssistant, Content: "private parent answer"}}
	if _, _, err := s.Continue(t.Context(), history, "another MOM task"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		id    string
		task  ChildTask
		model string
	}{
		{"reviewer", ChildTask{Prompt: "review task", Reference: "assigned note"}, "review-model"},
		{"empty", ChildTask{Prompt: "empty task"}, "profile-model"},
		{"reviewer", ChildTask{Prompt: "review task", Reference: "assigned note"}, "review-model"},
	} {
		got := s.ExecuteChild(t.Context(), test.id, test.task)
		if got.AgentID != test.id || got.AgentName == "" || got.Status != ChildSucceeded || got.Provider != "openrouter" ||
			got.Model != test.model || got.ProviderRequests != 1 || got.ToolAttempts != 0 || got.Response != "done" {
			t.Fatalf("unexpected child result: %+v", got)
		}
	}
	if !slices.Equal(models, []string{"mom", "review-model", "profile-model", "review-model"}) ||
		!slices.Equal(lookups, []string{"MOM_KEY", "CHILD_KEY", "CHILD_KEY", "CHILD_KEY"}) {
		t.Fatal("incorrect execution or key lookup order")
	}
}

type childTool struct {
	name  string
	calls *int
}

func (t childTool) Name() string               { return t.name }
func (childTool) Description() string          { return "Child test fixture" }
func (childTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (t childTool) Execute(context.Context, json.RawMessage) (string, error) {
	(*t.calls)++
	return childFixtureKey, nil
}

func TestChildToolScopeUsesSharedImplementationsAndGlobalPolicy(t *testing.T) {
	var lookups []string
	var shared, denied, spawn, approvals, parentEvents int
	requests := 0
	s := childFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		requests++
		switch requests {
		case 1:
			if len(req.Tools) != 1 || req.Tools[0].Function.Name != "shared_fixture" {
				t.Fatal("discovery ignored the child or global policy")
			}
			return childReply(`{"choices":[{"message":{"role":"assistant","tool_calls":[
			    {"id":"allowed","type":"function","function":{"name":"shared_fixture","arguments":"{}"}},
			    {"id":"denied","type":"function","function":{"name":"denied_fixture","arguments":"{}"}},
			    {"id":"excluded","type":"function","function":{"name":"calculator","arguments":"{\"expression\":\"2+2\"}"}},
			    {"id":"recursive","type":"function","function":{"name":"spawn_subagent","arguments":"{}"}}
			]}}]}`, 200), nil
		case 2:
			results := make(map[string]string)
			for _, msg := range req.Messages {
				if msg.Role == "tool" {
					results[msg.ToolCallID] = msg.Content
				}
			}
			if results["allowed"] != "[REDACTED]" || !strings.Contains(results["denied"], "policy denies") ||
				!strings.Contains(results["excluded"], tools.ErrUnknownTool.Error()) ||
				!strings.Contains(results["recursive"], tools.ErrUnknownTool.Error()) {
				t.Fatal("tool results did not respect child scope or redaction")
			}
		case 3:
			if len(req.Tools) != 0 {
				t.Fatal("empty allowlist advertised a tool")
			}
			return childReply(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"empty","type":"function","function":{"name":"shared_fixture","arguments":"{}"}}]}}]}`, 200), nil
		case 4:
			if !strings.Contains(req.Messages[len(req.Messages)-1].Content, tools.ErrUnknownTool.Error()) {
				t.Fatal("empty allowlist permitted execution")
			}
		case 5:
			return childReply(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"sum","type":"function","function":{"name":"calculator","arguments":"{\"expression\":\"2+2\"}"}}]}}]}`, 200), nil
		case 6:
			if req.Messages[len(req.Messages)-1].Content != "4" {
				t.Fatal("approved tool did not complete")
			}
		}
		return childReply(childText, 200), nil
	}, codingApprovalFunc(func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
		approvals++
		if req.Tool != "calculator" {
			t.Fatal("approval requested for an unauthorized tool")
		}
		return permissions.Approved, nil
	}), nil, "2s", &lookups)
	for _, tool := range []childTool{{"shared_fixture", &shared}, {"denied_fixture", &denied}, {"spawn_subagent", &spawn}} {
		if err := s.registry.Register(tool); err != nil {
			t.Fatal(err)
		}
	}
	// Exercise the runtime's recursive-tool guard even if a future caller
	// constructs a profile without going through config validation.
	profile := s.application.children["reviewer"]
	profile.AllowedTools = append(profile.AllowedTools, "spawn_subagent")
	s.application.children["reviewer"] = profile
	ctx := WithToolObserver(t.Context(), func(string) { parentEvents++ })
	ctx = agent.WithToolResultObserver(ctx, func(llm.Message) { parentEvents++ })
	for _, tc := range []struct {
		id       string
		attempts int
	}{{"reviewer", 4}, {"empty", 1}, {"calculator", 1}} {
		got := s.ExecuteChild(ctx, tc.id, ChildTask{Prompt: "run fixture"})
		if got.Status != ChildSucceeded || got.ProviderRequests != 2 || got.ToolAttempts != tc.attempts {
			t.Fatalf("unexpected tool result: %+v", got)
		}
	}
	if shared != 1 || denied != 0 || spawn != 0 || approvals != 1 || parentEvents != 0 {
		t.Fatal("child execution leaked an unauthorized call or parent event")
	}
}

func TestChildFailuresBudgetsAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     ChildStatus
	}{
		{"budget", "execution_limit", ChildFailed},
		{"cancel", "cancelled", ChildCancelled},
		{"deadline", "deadline_exceeded", ChildDeadlineExceeded},
		{"provider", "provider_failure", ChildFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lookups []string
			limit := 1
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := childFixture(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "api.groq.com" {
					return childReply(childText, 200), nil
				}
				switch tc.name {
				case "budget":
					return childReply(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"one","type":"function","function":{"name":"shared_fixture","arguments":"{}"}}]}}]}`, 200), nil
				case "cancel":
					cancel()
					return nil, r.Context().Err()
				case "deadline":
					<-r.Context().Done()
					return nil, r.Context().Err()
				default:
					return childReply(`{"error":{"message":"child-fake-credential private-body"}}`, 503), nil
				}
			}, nil, &limit, "2s", &lookups)
			if tc.name == "deadline" {
				var cancelDeadline context.CancelFunc
				ctx, cancelDeadline = context.WithTimeout(ctx, 250*time.Millisecond)
				defer cancelDeadline()
			}
			got := s.ExecuteChild(ctx, "reviewer", ChildTask{Prompt: "Review"})
			if got.Status != tc.status || got.ProviderRequests != 1 || got.ToolAttempts != 0 ||
				got.ErrorCode != tc.code || got.Response != "" || strings.Contains(got.ErrorMessage, "private-body") ||
				strings.Contains(got.ErrorMessage, childFixtureKey) {
				t.Fatalf("unexpected failure result: %+v", got)
			}
			if reply, err := s.Run(t.Context(), "Parent still works"); err != nil || reply.Message.Content != "done" {
				t.Fatalf("parent run after child failure: %v", err)
			}
		})
	}
}
