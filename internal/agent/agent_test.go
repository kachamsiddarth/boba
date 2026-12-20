package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"testing"
	"time"

	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
)

type providerFunc func(context.Context, llm.Request) (llm.Response, error)

func (f providerFunc) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	return f(ctx, req)
}

type executorFunc func(context.Context, llm.ToolCall) (string, error)

func (f executorFunc) Execute(ctx context.Context, call llm.ToolCall) (string, error) {
	return f(ctx, call)
}

type fakeTool struct {
	executed *[]string
	err      error
}

func (f fakeTool) Name() string        { return "fake" }
func (f fakeTool) Description() string { return "Test tool" }
func (f fakeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["label"],"properties":{"label":{"type":"string"}},"additionalProperties":false}`)
}
func (f fakeTool) Execute(_ context.Context, input json.RawMessage) (string, error) {
	*f.executed = append(*f.executed, string(input))
	return "fake output", f.err
}

func TestAgentWithValidatedTools(t *testing.T) {
	for _, tt := range []struct {
		name       string
		calls      []llm.ToolCall
		toolErr    error
		wantOutput []string
		wantInputs []string
	}{
		{"single", []llm.ToolCall{{ID: "a", Name: "fake", Arguments: json.RawMessage(`{"label":"first"}`)}}, nil, []string{"fake output"}, []string{`{"label":"first"}`}},
		{"multiple and recoverable errors", []llm.ToolCall{
			{ID: "a", Name: "fake", Arguments: json.RawMessage(`{"label":"first"}`)},
			{ID: "b", Name: "unknown", Arguments: json.RawMessage(`{}`)},
			{ID: "c", Name: "fake", Arguments: json.RawMessage(`{"label":`)},
			{ID: "d", Name: "fake", Arguments: json.RawMessage(`{"label":"last"}`)},
		}, nil, []string{"fake output", "Tool error: " + tools.ErrUnknownTool.Error(), "Tool error: " + tools.ErrInvalidArguments.Error(), "fake output"}, []string{`{"label":"first"}`, `{"label":"last"}`}},
		{"tool failure", []llm.ToolCall{{ID: "a", Name: "fake", Arguments: json.RawMessage(`{"label":"first"}`)}}, errors.New("secret"), []string{"Tool error: " + tools.ErrToolFailed.Error()}, []string{`{"label":"first"}`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			r := tools.NewRegistry()
			var executed []string
			if err := r.Register(fakeTool{&executed, tt.toolErr}); err != nil {
				t.Fatal(err)
			}
			policy, err := permissions.NewPolicy(permissions.Config{Tools: map[string]permissions.Decision{"fake": permissions.Allow}})
			if err != nil {
				t.Fatal(err)
			}
			e, err := tools.NewExecutor(r, logger, tools.DefaultTimeout, tools.Authorization{Policy: policy})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			assistant := llm.Message{Role: llm.RoleAssistant, Content: "Working", ToolCalls: tt.calls}
			final := llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "Done"}, FinishReason: "stop", Usage: llm.Usage{TotalTokens: 8}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			wantDeadline, _ := ctx.Deadline()
			a, err := New(providerFunc(func(ctx context.Context, req llm.Request) (llm.Response, error) {
				calls++
				if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(wantDeadline) {
					t.Fatal("provider deadline exceeds caller deadline")
				}
				if req.Model != "model" || len(req.Tools) != 1 || req.Tools[0].Name != "fake" || req.Messages[0].Content != "user input" {
					t.Fatalf("request=%+v", req)
				}
				switch calls {
				case 1:
					if len(req.Messages) != 1 {
						t.Fatal("initial history contains more than the user message")
					}
					return llm.Response{Message: assistant}, nil
				case 2:
					wantAssistant := assistant
					wantAssistant.ToolCalls = append([]llm.ToolCall(nil), tt.calls...)
					for i, call := range wantAssistant.ToolCalls {
						if call.ID == "c" {
							wantAssistant.ToolCalls[i].Arguments = json.RawMessage(`{}`)
						}
					}
					if len(req.Messages) != 2+len(tt.calls) || !reflect.DeepEqual(req.Messages[1], wantAssistant) {
						t.Fatalf("history=%+v", req.Messages)
					}
					for i, result := range req.Messages[2:] {
						if result.Role != llm.RoleTool || result.ToolCallID != tt.calls[i].ID || result.ToolName != tt.calls[i].Name || result.Content != tt.wantOutput[i] {
							t.Fatalf("result %d=%+v", i, result)
						}
					}
					return final, nil
				default:
					t.Fatal("unexpected provider call")
					return llm.Response{}, nil
				}
			}), r, e, "model", logger)
			if err != nil {
				t.Fatal(err)
			}
			got, err := a.Run(ctx, "user input")
			if err != nil || !reflect.DeepEqual(got, final) || calls != 2 || !reflect.DeepEqual(executed, tt.wantInputs) {
				t.Fatalf("response=%+v error=%v provider calls=%d tool inputs=%v", got, err, calls, executed)
			}
		})
	}
}

func TestAgentStopsWithoutPartialBatchExecution(t *testing.T) {
	batch := make([]llm.ToolCall, MaxToolCalls)
	for i := range batch {
		batch[i] = llm.ToolCall{ID: fmt.Sprint(i), Name: "fake"}
	}
	for _, tt := range []struct {
		name                     string
		ids                      []llm.ToolCall
		want                     error
		providerCalls, toolCalls int
	}{
		{"missing ID", []llm.ToolCall{{ID: "one"}, {}}, llm.ErrProvider, 1, 0},
		{"duplicate ID", []llm.ToolCall{{ID: "one"}, {ID: "one"}}, llm.ErrProvider, 1, 0},
		{"empty response", nil, llm.ErrProvider, 1, 0},
		{"iteration limit", []llm.ToolCall{{ID: "one"}}, ErrLimit, MaxProviderRequests, MaxProviderRequests - 1},
		{"tool budget", batch, ErrLimit, 2, MaxToolCalls},
		{"infrastructure", []llm.ToolCall{{ID: "one"}, {ID: "two"}}, tools.ErrInfrastructure, 1, 1},
		{"cancel during batch", []llm.ToolCall{{ID: "one"}, {ID: "two"}}, context.Canceled, 1, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var p, e int
			a, err := New(providerFunc(func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				p++
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > RunTimeout {
					t.Fatal("run deadline missing")
				}
				calls := slices.Clone(tt.ids)
				if p > 1 {
					for i := range calls {
						calls[i].ID = fmt.Sprintf("%d-%s", p, calls[i].ID)
					}
				}
				return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}}, nil
			}), tools.NewRegistry(), executorFunc(func(context.Context, llm.ToolCall) (string, error) {
				e++
				switch tt.name {
				case "infrastructure":
					return "", tools.ErrInfrastructure
				case "cancel during batch":
					cancel()
				}
				return "ok", nil
			}), "model", slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			_, err = a.Run(ctx, "hello")
			if !errors.Is(err, tt.want) || p != tt.providerCalls || e != tt.toolCalls {
				t.Fatalf("error=%v provider calls=%d tool calls=%d", err, p, e)
			}
		})
	}
}
