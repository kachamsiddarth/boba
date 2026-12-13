package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"boba/internal/contextwindow"
	"boba/internal/llm"
	"boba/internal/tools"
)

type contentEstimator struct{}

func (contentEstimator) RequestCost(string, []llm.ToolDefinition) (int, error) { return 0, nil }
func (contentEstimator) MessageCost(_ string, m llm.Message) (int, error)      { return len(m.Content), nil }

func TestContextRecomputesAfterToolExecution(t *testing.T) {
	for _, tc := range []struct {
		name          string
		budget        int
		enabled, fail bool
		secondHistory int
	}{
		{"shrinks after a result", 12, true, false, 2},
		{"mandatory result does not fit", 9, true, true, 0},
		{"disabled preserves all history", 0, false, false, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := []llm.Message{
				{Role: llm.RoleUser, Content: "a"},
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "previous", Name: "fake"}}},
				{Role: llm.RoleTool, ToolCallID: "previous", ToolName: "fake"},
				{Role: llm.RoleAssistant, Content: "b"},
				{Role: llm.RoleUser, Content: "c"}, {Role: llm.RoleAssistant, Content: "d"},
			}
			user := llm.Message{Role: llm.RoleUser, Content: "go"}
			call := llm.ToolCall{ID: "new", Name: "fake", Arguments: json.RawMessage("{}")}
			assistant := llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}
			result := llm.Message{Role: llm.RoleTool, ToolCallID: "new", ToolName: "fake", Content: strings.Repeat("x", 8)}
			final := llm.Message{Role: llm.RoleAssistant, Content: "done"}
			calls, executes := 0, 0
			var opts []Option
			if tc.enabled {
				selector, err := contextwindow.New(tc.budget+1, 1, contentEstimator{})
				if err != nil {
					t.Fatal(err)
				}
				opts = append(opts, WithContextSelector(selector))
			}
			a, err := New(providerFunc(func(_ context.Context, req llm.Request) (llm.Response, error) {
				calls++
				switch calls {
				case 1:
					if !reflect.DeepEqual(req.Messages, append(append([]llm.Message{}, history...), user)) {
						t.Fatalf("initial request=%+v", req.Messages)
					}
					return llm.Response{Message: assistant}, nil
				case 2:
					if tc.fail {
						t.Fatal("budget failure made another provider call")
					}
					want := append(append([]llm.Message{}, history[len(history)-tc.secondHistory:]...), user, assistant, result)
					if !reflect.DeepEqual(req.Messages, want) {
						t.Fatalf("second request=%+v; want %+v", req.Messages, want)
					}
					return llm.Response{Message: final}, nil
				default:
					t.Fatal("unexpected provider call")
					return llm.Response{}, nil
				}
			}), tools.NewRegistry(), executorFunc(func(_ context.Context, got llm.ToolCall) (string, error) {
				executes++
				if !reflect.DeepEqual(got, call) {
					t.Fatalf("unexpected or historical call executed: %+v", got)
				}
				return result.Content, nil
			}), "model", slog.New(slog.NewTextHandler(io.Discard, nil)), opts...)
			if err != nil {
				t.Fatal(err)
			}
			_, turn, err := a.Continue(context.Background(), history, user.Content)
			if tc.fail {
				var budgetErr *contextwindow.BudgetError
				if !errors.As(err, &budgetErr) || turn != nil || calls != 1 || executes != 1 {
					t.Fatalf("turn=%+v error=%v calls=%d executions=%d", turn, err, calls, executes)
				}
			} else if err != nil || calls != 2 || executes != 1 || !reflect.DeepEqual(turn, []llm.Message{user, assistant, result, final}) {
				t.Fatalf("turn=%+v error=%v calls=%d executions=%d", turn, err, calls, executes)
			}
		})
	}
}
