package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"boba/internal/llm"
	"boba/internal/permissions"
)

type evaluatorFunc func(context.Context, permissions.Request) (permissions.Decision, error)

func (f evaluatorFunc) Evaluate(ctx context.Context, request permissions.Request) (permissions.Decision, error) {
	return f(ctx, request)
}

type approvalFunc func(context.Context, permissions.ApprovalRequest) (permissions.Outcome, error)

func (f approvalFunc) RequestApproval(ctx context.Context, request permissions.ApprovalRequest) (permissions.Outcome, error) {
	return f(ctx, request)
}

func TestExecutorAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		decision               permissions.Decision
		outcome                permissions.Outcome
		want                   error
		calls, checks, prompts int
		reason                 string
	}{
		{"allow", permissions.Allow, 0, nil, 1, 1, 0, "policy_allowed"},
		{"deny", permissions.Deny, 0, ErrPermissionDenied, 0, 1, 0, "policy_denied"},
		{"approved", permissions.RequireApproval, permissions.Approved, nil, 1, 1, 1, "approval_granted"},
		{"rejected", permissions.RequireApproval, permissions.Rejected, ErrApprovalRejected, 0, 1, 1, "approval_rejected"},
		{"unavailable", permissions.RequireApproval, permissions.Unavailable, ErrApprovalUnavailable, 0, 1, 1, "approval_unavailable"},
		{"missing handler", permissions.RequireApproval, 0, ErrApprovalUnavailable, 0, 1, 0, "approval_unavailable"},
		{"handler failure", permissions.RequireApproval, permissions.Approved, ErrApprovalUnavailable, 0, 1, 1, "approval_error"},
		{"unsafe preview", permissions.RequireApproval, 0, ErrApprovalUnavailable, 0, 1, 0, "preview_unavailable"},
		{"canceled approval", permissions.RequireApproval, permissions.Approved, context.Canceled, 0, 1, 1, "approval_canceled"},
		{"policy failure", permissions.Allow, 0, ErrInfrastructure, 0, 1, 0, "policy_error"},
		{"unknown decision", "private-value", 0, ErrInfrastructure, 0, 1, 0, "invalid_policy_decision"},
		{"schema violation", permissions.Allow, 0, ErrInvalidArguments, 0, 0, 0, ""},
		{"unknown tool", permissions.Allow, 0, ErrUnknownTool, 0, 0, 0, "unknown_tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			registry := NewRegistry()
			calls, checks, prompts := 0, 0, 0
			if err := registry.Register(&fakeTool{name: "fake", raw: json.RawMessage(schema),
				run: func(context.Context, json.RawMessage) (string, error) { calls++; return "ok", nil }}); err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			auth := Authorization{
				Policy: evaluatorFunc(func(_ context.Context, req permissions.Request) (permissions.Decision, error) {
					checks++
					if req.Tool != "fake" {
						t.Fatal("policy received an unresolved tool")
					}
					if tc.name == "policy failure" {
						return tc.decision, errors.New("private-value")
					}
					return tc.decision, nil
				}),
				Preview: func(tool, snapshot string) (permissions.Preview, error) {
					if tc.name == "unsafe preview" {
						return permissions.Preview{}, errors.New("private-value")
					}
					return permissions.Preview{Operation: "Inspect", Details: []permissions.Detail{{Label: "Value", Value: "private-value"}}}, nil
				},
				Approval: approvalFunc(func(_ context.Context, _ permissions.ApprovalRequest) (permissions.Outcome, error) {
					prompts++
					if tc.name == "handler failure" {
						return tc.outcome, errors.New("private-value")
					}
					if tc.name == "canceled approval" {
						cancel()
					}
					return tc.outcome, nil
				}),
			}
			if tc.name == "missing handler" {
				auth.Approval = nil
			}
			e, err := NewExecutor(registry, slog.New(slog.NewJSONHandler(&log, nil)), DefaultTimeout, auth)
			if err != nil {
				t.Fatal(err)
			}
			call := llm.ToolCall{Name: "fake", Arguments: json.RawMessage(validArguments)}
			if tc.name == "schema violation" {
				call.Arguments = json.RawMessage(`{"private-value":123}`)
			}
			if tc.name == "unknown tool" {
				call.Name = "private-value"
			}
			_, err = e.Execute(ctx, call)
			if !errors.Is(err, tc.want) || calls != tc.calls || checks != tc.checks || prompts != tc.prompts {
				t.Fatalf("error=%v calls=%d checks=%d prompts=%d", err, calls, checks, prompts)
			}
			if tc.reason != "" && !strings.Contains(log.String(), `"reason":"`+tc.reason+`"`) {
				t.Fatalf("missing audit outcome: %s", log.String())
			}
			if strings.Contains(log.String(), "private-value") || (err != nil && strings.Contains(err.Error(), "private-value")) {
				t.Fatal("authorization diagnostics exposed untrusted data")
			}
		})
	}
}

func TestPermissionAwareAvailability(t *testing.T) {
	registry := NewRegistry()
	for _, name := range []string{"allowed", "approval", "denied"} {
		if err := registry.Register(&fakeTool{name: name, raw: json.RawMessage(schema)}); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := permissions.NewPolicy(permissions.Config{Tools: map[string]permissions.Decision{
		"allowed": permissions.Allow, "approval": permissions.RequireApproval,
	}})
	if err != nil {
		t.Fatal(err)
	}
	statuses, err := registry.Availability(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 3 {
		t.Fatalf("statuses = %d, want all registered tools", len(statuses))
	}
	want := map[string]struct {
		available bool
		reason    string
	}{
		"allowed":  {true, "permitted by active policy"},
		"approval": {true, "requires interactive approval"},
		"denied":   {false, "denied by active permission policy"},
	}
	for _, status := range statuses {
		expected, ok := want[status.Definition.Name]
		if !ok || status.Available != expected.available || status.Reason != expected.reason {
			t.Errorf("status for %q = %+v", status.Definition.Name, status)
		}
	}
	definitions, err := registry.AvailableDefinitions(context.Background(), policy)
	if err != nil {
		t.Fatal(err)
	}
	if len(definitions) != 2 || definitions[0].Name != "allowed" || definitions[1].Name != "approval" {
		t.Fatalf("available definitions = %+v", definitions)
	}
}

func TestAvailabilityFailsClosedOnPolicyError(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&fakeTool{name: "fake", raw: json.RawMessage(schema)}); err != nil {
		t.Fatal(err)
	}
	policy := evaluatorFunc(func(context.Context, permissions.Request) (permissions.Decision, error) {
		return permissions.Allow, errors.New("secret policy detail")
	})
	if definitions, err := registry.AvailableDefinitions(context.Background(), policy); !errors.Is(err, ErrInfrastructure) || len(definitions) != 0 {
		t.Fatalf("definitions=%+v error=%v; expected fail-closed empty result", definitions, err)
	}
}

func TestApprovedSnapshotExecutesOnceAndCannotBeSubstituted(t *testing.T) {
	registry := NewRegistry()
	executions, prompts := 0, 0
	if err := registry.Register(&fakeTool{name: "fake", raw: json.RawMessage(schema), run: func(_ context.Context, data json.RawMessage) (string, error) {
		executions++
		if string(data) != validArguments {
			t.Fatal("tool did not receive the validated snapshot")
		}
		return "ok", nil
	}}); err != nil {
		t.Fatal(err)
	}
	input := json.RawMessage(` { "items" : [ { "\u0063ount" : 1 } ] } `)
	policy, err := permissions.NewPolicy(permissions.Config{Tools: map[string]permissions.Decision{"fake": permissions.RequireApproval}})
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewExecutor(registry, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), DefaultTimeout, Authorization{
		Policy: policy,
		Preview: func(_, snapshot string) (permissions.Preview, error) {
			return permissions.Preview{Operation: snapshot}, nil
		},
		Approval: approvalFunc(func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
			prompts++
			if req.Preview.Operation != validArguments {
				t.Fatal("preview did not use the validated snapshot")
			}
			input[0] = '!'
			if prompts == 1 {
				return permissions.Approved, nil
			}
			return permissions.Rejected, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"tasks":[{"agent_id":"reviewer","task":"hidden","context":"private-fixture"}],"tasks":[{"agent_id":"reviewer","task":"visible"}]}`,
		`{"items":[{"count":1,"\u0063ount":2}]}`,
		`{"items":[{"count":1}],"items":[{"count":2}]}`,
		`{"items":[{"count":1,"nested":{"reference":"a","reference":"b"}}]}`,
		`{"items":[{"count":1}],}`,
		`{"items":[{"count":1}]} true`,
	} {
		_, err := e.Execute(t.Context(), llm.ToolCall{ID: "bad", Name: "fake", Arguments: json.RawMessage(raw)})
		if !errors.Is(err, ErrMalformedArguments) || strings.Contains(err.Error(), "private-fixture") {
			t.Fatalf("malformed argument was not safely rejected: %v", err)
		}
	}
	if executions != 0 || prompts != 0 {
		t.Fatal("ambiguous arguments reached preview, approval, or execution")
	}
	if _, err := e.Execute(context.Background(), llm.ToolCall{ID: "one", Name: "fake", Arguments: input}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(context.Background(), llm.ToolCall{ID: "two", Name: "fake", Arguments: json.RawMessage(validArguments)}); !errors.Is(err, ErrApprovalRejected) {
		t.Fatal(err)
	}
	if executions != 1 || prompts != 2 {
		t.Fatalf("executions=%d prompts=%d", executions, prompts)
	}
}
