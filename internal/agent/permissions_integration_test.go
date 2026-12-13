package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"testing"

	"boba/internal/contextwindow"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
)

type permissionTool struct {
	name     string
	executed *[]string
}

func (t permissionTool) Name() string        { return t.name }
func (t permissionTool) Description() string { return "Test operation" }
func (t permissionTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["label"],"properties":{"label":{"type":"string"}},"additionalProperties":false}`)
}
func (t permissionTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	*t.executed = append(*t.executed, t.name+":"+string(raw))
	return "executed", nil
}

type integrationApprover func(context.Context, permissions.ApprovalRequest) (permissions.Outcome, error)

func (f integrationApprover) RequestApproval(ctx context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
	return f(ctx, req)
}

func TestAgentAuthorizesEachCallIndependently(t *testing.T) {
	var executed []string
	registry := tools.NewRegistry()
	for _, name := range []string{"allow", "deny", "ask"} {
		if err := registry.Register(permissionTool{name, &executed}); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := permissions.NewPolicy(permissions.Config{Tools: map[string]permissions.Decision{
		"allow": permissions.Allow, "deny": permissions.Deny, "ask": permissions.RequireApproval,
	}})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var reviewed []string
	executor, err := tools.NewExecutor(registry, logger, tools.DefaultTimeout, tools.Authorization{
		Policy: policy,
		Preview: func(name, snapshot string) (permissions.Preview, error) {
			return permissions.Preview{Operation: snapshot}, nil
		},
		Approval: integrationApprover(func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
			reviewed = append(reviewed, req.Preview.Operation)
			if len(reviewed) == 1 {
				return permissions.Approved, nil
			}
			return permissions.Rejected, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := []llm.ToolCall{
		{ID: "a", Name: "deny", Arguments: json.RawMessage(`{"label":"blocked"}`)},
		{ID: "b", Name: "ask", Arguments: json.RawMessage(`{"label":"approved"}`)},
		{ID: "c", Name: "ask", Arguments: json.RawMessage(`{"label":"rejected"}`)},
		{ID: "d", Name: "allow", Arguments: json.RawMessage(`{"label":"allowed"}`)},
	}
	requests := 0
	selector, err := contextwindow.New(8192, 1024, contextwindow.ByteEstimator{})
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(providerFunc(func(_ context.Context, req llm.Request) (llm.Response, error) {
		requests++
		if requests == 1 {
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}}, nil
		}
		if requests != 2 || len(req.Messages) != 6 {
			t.Fatalf("unexpected transcript: %+v", req.Messages)
		}
		for i, want := range []string{"Tool error: " + tools.ErrPermissionDenied.Error(), "executed", "Tool error: " + tools.ErrApprovalRejected.Error(), "executed"} {
			got := req.Messages[2+i]
			if got.Role != llm.RoleTool || got.ToolCallID != calls[i].ID || got.Content != want {
				t.Fatalf("result %d = %+v", i, got)
			}
		}
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "finished"}}, nil
	}), registry, executor, "test", logger, WithContextSelector(selector))
	if err != nil {
		t.Fatal(err)
	}
	result, err := a.Run(context.Background(), "inspect workspace")
	if err != nil || result.Message.Content != "finished" || requests != 2 {
		t.Fatalf("response=%+v calls=%d error=%v", result, requests, err)
	}
	if !reflect.DeepEqual(reviewed, []string{`{"label":"approved"}`, `{"label":"rejected"}`}) ||
		!reflect.DeepEqual(executed, []string{`ask:{"label":"approved"}`, `allow:{"label":"allowed"}`}) {
		t.Fatalf("reviews=%v executions=%v", reviewed, executed)
	}
}
