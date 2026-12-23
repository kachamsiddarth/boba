package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"boba/internal/config"
	"boba/internal/permissions"
	"boba/internal/radar/events"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPThroughMOMAndScopedChild(t *testing.T) {
	var upstream atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "echo", Description: "Echo the provided value"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Value string `json:"value"`
	}) (*mcp.CallToolResult, struct {
		Echo string `json:"echo"`
	}, error) {
		upstream.Add(1)
		return nil, struct {
			Echo string `json:"echo"`
		}{in.Value}, nil
	})
	host := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer host.Close()
	home := t.TempDir()
	t.Setenv("APPDATA", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	cfg := config.Default()
	cfg.Integrations.GitHub.Enabled = false
	cfg.MCP = config.MCP{Enabled: true, Servers: map[string]config.MCPServer{"fixture": {Transport: "streamable_http", URL: host.URL}}}
	cfg.LLM = &config.LLM{Provider: "openai-compatible", BaseURL: "https://provider.invalid", Model: "mom", APIKeyEnv: "TEST_KEY", Timeout: "5s"}
	yes, no := []string{"mcp_fixture__echo"}, []string{}
	cfg.Agents = &config.AgentsConfig{Children: map[string]config.AgentConfig{
		"allowed": {AllowedTools: &yes, Model: "allowed"}, "blocked": {AllowedTools: &no, Model: "blocked"},
	}}
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{"mcp_fixture__echo": permissions.RequireApproval}}
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	requests := map[string]int{}
	client := &http.Client{Transport: codingTransport(func(r *http.Request) (*http.Response, error) {
		var request childWire
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		requests[request.Model]++
		if requests[request.Model] == 1 {
			if request.Model == "blocked" {
				if len(request.Tools) != 0 {
					t.Fatal("child escaped its allowlist")
				}
			} else if len(request.Tools) != 1 || request.Tools[0].Function.Name != "mcp_fixture__echo" {
				t.Fatal("eligible agent did not discover MCP tool")
			}
			return childReply(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"echo-1","type":"function","function":{"name":"mcp_fixture__echo","arguments":"{\"value\":\"round-trip\"}"}}]}}]}`, 200), nil
		}
		last := request.Messages[len(request.Messages)-1]
		if last.Role != "tool" || last.ToolCallID != "echo-1" {
			t.Fatalf("unexpected continuation: %+v", last)
		}
		if request.Model == "blocked" && !strings.Contains(last.Content, "unknown or invalid") ||
			request.Model != "blocked" && !strings.Contains(last.Content, `"echo":"round-trip"`) {
			t.Fatalf("wrong MCP tool result: %+v", last)
		}
		return childReply(childText, 200), nil
	})}
	approvals := 0
	service, err := a.BuildRunServiceContext(t.Context(), cfg.LLM, func(string) string { return "provider-fixture-key" }, client, codingApprovalFunc(
		func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
			approvals++
			if len(req.Preview.Details) != 3 || req.Preview.Details[0].Value != "fixture" {
				t.Fatal("missing trusted MCP preview")
			}
			return permissions.Approved, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if statuses := service.MCPStatuses(); len(statuses) != 1 || statuses[0].Protocol != "2025-11-25" {
		t.Fatalf("legacy Streamable HTTP negotiation failed: %+v", statuses)
	}
	completions := map[string]int{}
	ctx := WithAgentTraceObserver(t.Context(), func(event events.TimedTrace) {
		if event.Trace.Stage == "mcp_completed" {
			completions[event.Trace.AgentID]++
		}
	})
	if _, err := service.Run(ctx, "Use the echo tool"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"allowed", "blocked"} {
		got := service.ExecuteChild(ctx, id, ChildTask{Prompt: "Try the fixture capability"})
		if got.Status != ChildSucceeded || got.ToolAttempts != 1 || got.ProviderRequests != 2 {
			t.Fatalf("%+v", got)
		}
	}
	if approvals != 2 || upstream.Load() != 2 || completions["orchestrator"] != 1 || completions["allowed"] != 1 || completions["blocked"] != 0 {
		t.Fatalf("approvals=%d upstream=%d trace=%v", approvals, upstream.Load(), completions)
	}
}
