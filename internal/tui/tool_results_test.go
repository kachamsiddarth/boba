package tui

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"boba/internal/agent"
	"boba/internal/llm"
	"boba/internal/tools"
)

func TestCompletedToolResultsStayVisibleWhenProviderFails(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.history = []llm.Message{{Role: llm.RoleUser, Content: "previous turn"}, {Role: llm.RoleAssistant, Content: "previous reply"}}
	result := llm.Message{Role: llm.RoleTool, ToolCallID: "file", ToolName: "write_file", Content: `{"status":"ok","path":"calc.go"}`}
	m.Update(toolResultReceived(result))
	m.Update(turnDone{err: errors.New("provider unavailable")})
	if len(m.history) != 2 || len(m.entries) != 2 || m.entries[0].label != "Tool result" ||
		!strings.Contains(m.entries[0].text, "calc.go") || m.entries[1].label != "Error" {
		t.Fatalf("previous history or tool results lost: %+v, %+v", m.history, m.entries)
	}
}

func TestFailedGoToolDisplaysSavedCapsuleAndOriginalDiagnostic(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.Update(toolResultReceived{
		Role: llm.RoleTool, ToolName: "run_build", ToolCallID: "build",
		Content: `{"status":"failed","exit_code":1,"stderr":"undefined: fixture","radar_capsule_id":"CAPSULE123"}`,
	})
	if len(m.entries) != 1 || m.entries[0].label != "Tool error" ||
		!strings.Contains(m.entries[0].text, "Radar recorded Bug Capsule CAPSULE123.") ||
		!strings.Contains(m.entries[0].text, "undefined: fixture") {
		t.Fatalf("capture feedback or diagnostic was lost: %+v", m.entries)
	}
}

func TestRetryResumesTUITurnWithoutDuplicatingToolResult(t *testing.T) {
	requests, executions := 0, 0
	provider := tuiContinuationProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		requests++
		switch requests {
		case 1:
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "file", Name: "write_file", Arguments: []byte(`{}`)},
			}}}, nil
		case 2:
			return llm.Response{}, llm.ErrUnavailable
		default:
			if len(req.Messages) != 5 || req.Messages[0].Content != "prior question" ||
				req.Messages[2].Content != "write a file" || req.Messages[4].ToolCallID != "file" {
				t.Error("retry lost the conversation or tool result")
			}
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "File created."}}, nil
		}
	})
	executor := tuiContinuationExecutor(func(context.Context, llm.ToolCall) (string, error) {
		executions++
		return `{"status":"ok","path":"calc.go"}`, nil
	})
	runtime, err := agent.New(provider, tuiContinuationRuntime{}, executor, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(t.Context(), tuiContinuationRuntime{runtime}, Settings{}, NewApproval(time.Second), nil)
	m.history = []llm.Message{{Role: llm.RoleUser, Content: "prior question"}, {Role: llm.RoleAssistant, Content: "prior answer"}}
	finish := func() {
		t.Helper()
		for {
			select {
			case event := <-m.approval.events:
				m.Update(event)
				if _, done := event.(turnDone); done {
					m.worker.Wait()
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatal("turn did not complete")
			}
		}
	}
	submit(m, "write a file")
	finish()
	if len(m.history) != 2 || len(m.input) != 0 || m.pausedTurn == nil || m.status() != "Task paused" {
		t.Fatal("provider failure did not preserve a paused turn and previous history")
	}
	submit(m, "write a file")
	if m.cancelTurn != nil || requests != 2 {
		t.Fatal("a new prompt restarted the paused turn")
	}
	m.slash("/retry")
	finish()
	if requests != 3 || executions != 1 || m.pausedTurn != nil || len(m.history) != 6 ||
		llm.ValidateCompletedTurn(m.history[2:]) != nil || !slices.ContainsFunc(m.entries, func(e entry) bool {
		return e.label == "Boba" && e.text == "File created."
	}) {
		t.Fatalf("retry did not complete the original turn: requests=%d executions=%d", requests, executions)
	}
	results := 0
	for _, e := range m.entries {
		if e.label == "Tool result" {
			results++
		}
	}
	if results != 1 {
		t.Fatalf("rendered %d tool results, want one", results)
	}
}

type tuiContinuationRuntime struct{ *agent.Agent }

func (tuiContinuationRuntime) ToolAvailability() ([]tools.ToolAvailability, error) { return nil, nil }
func (tuiContinuationRuntime) Definitions() []llm.ToolDefinition {
	return []llm.ToolDefinition{{Name: "write_file"}}
}

type tuiContinuationProvider func(context.Context, llm.Request) (llm.Response, error)

func (f tuiContinuationProvider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	return f(ctx, req)
}

type tuiContinuationExecutor func(context.Context, llm.ToolCall) (string, error)

func (f tuiContinuationExecutor) Execute(ctx context.Context, call llm.ToolCall) (string, error) {
	return f(ctx, call)
}

func TestCompletedTurnDoesNotRepeatObservedToolResult(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	first := llm.Message{Role: llm.RoleTool, ToolCallID: "file", ToolName: "write_file", Content: `{"status":"ok"}`}
	second := llm.Message{Role: llm.RoleTool, ToolCallID: "test", ToolName: "run_tests", Content: "Tool error: approval was not granted"}
	final := llm.Message{Role: llm.RoleAssistant, Content: "File created. Tests require approval."}
	m.Update(toolResultReceived(first))
	m.Update(turnDone{response: llm.Response{Message: final}, turn: []llm.Message{first, second, final}})
	if len(m.entries) != 3 || m.entries[0].label != "Tool result" || m.entries[1].label != "Tool error" ||
		m.entries[2].label != "Boba" || m.shownToolResults != 0 {
		t.Fatalf("unexpected streamed or fallback display: %+v", m.entries)
	}
}
