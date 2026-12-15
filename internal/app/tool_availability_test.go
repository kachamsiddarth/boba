package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
)

type changingPolicy struct{ decision permissions.Decision }

func (p *changingPolicy) Evaluate(ctx context.Context, _ permissions.Request) (permissions.Decision, error) {
	if err := ctx.Err(); err != nil {
		return permissions.Deny, err
	}
	return p.decision, nil
}

type dynamicTool struct{ executions *int }

func (*dynamicTool) Name() string        { return "dynamic" }
func (*dynamicTool) Description() string { return "Permission change test tool" }
func (*dynamicTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`)
}
func (tool *dynamicTool) Execute(context.Context, json.RawMessage) (string, error) {
	*tool.executions = *tool.executions + 1
	return "executed", nil
}

func TestRunServiceFiltersToolsAndReevaluatesPermissionChanges(t *testing.T) {
	registry := tools.NewRegistry()
	executions := 0
	if err := registry.Register(&dynamicTool{executions: &executions}); err != nil {
		t.Fatal(err)
	}
	policy := &changingPolicy{decision: permissions.Allow}
	providerCalls := 0
	provider := fakeProvider(func(_ context.Context, request llm.Request) (llm.Response, error) {
		providerCalls++
		switch providerCalls {
		case 1:
			if len(request.Tools) != 1 || request.Tools[0].Name != "dynamic" {
				t.Fatalf("initial advertised tools = %+v", request.Tools)
			}
			// Revoke access after discovery but before executor authorization.
			policy.decision = permissions.Deny
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
				ID: "call_dynamic", Name: "dynamic", Arguments: json.RawMessage(`{"value":"x"}`),
			}}}}, nil
		case 2:
			if len(request.Tools) != 0 {
				t.Fatalf("denied tool was still advertised: %+v", request.Tools)
			}
			if len(request.Messages) != 3 || request.Messages[2].Role != llm.RoleTool ||
				request.Messages[2].ToolCallID != "call_dynamic" ||
				!strings.Contains(request.Messages[2].Content, "current permission policy denies it") {
				t.Fatalf("permission failure was not returned as a tool result: %+v", request.Messages)
			}
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "The tool is unavailable."}}, nil
		default:
			t.Fatalf("unexpected provider request %d", providerCalls)
			return llm.Response{}, nil
		}
	})
	service, err := newRunService(provider, "model", slog.New(slog.NewTextHandler(io.Discard, nil)), registry, tools.Authorization{Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	response, err := service.Run(context.Background(), "inspect")
	if err != nil || response.Message.Content != "The tool is unavailable." || providerCalls != 2 || executions != 0 {
		t.Fatalf("response=%+v error=%v provider calls=%d executions=%d", response, err, providerCalls, executions)
	}
	statuses, err := service.ToolAvailability()
	if err != nil || len(statuses) != 1 || statuses[0].Available || statuses[0].Reason != "denied by active permission policy" {
		t.Fatalf("tool availability=%+v error=%v", statuses, err)
	}
}
