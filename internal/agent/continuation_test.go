package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"boba/internal/llm"
)

type continuationDefinitions struct{}

func (continuationDefinitions) Definitions() []llm.ToolDefinition {
	return []llm.ToolDefinition{{Name: "fake"}}
}

func TestResumeRejectsCompletedIDButAcceptsNewCallWithSameArguments(t *testing.T) {
	call := llm.ToolCall{ID: "completed", Name: "fake", Arguments: json.RawMessage(`{}`)}
	calls := 0
	provider := providerFunc(func(_ context.Context, request llm.Request) (llm.Response, error) {
		calls++
		if calls >= 2 {
			messages := request.Messages
			if messages[0].Role == llm.RoleSystem {
				messages = messages[1:]
			}
			if len(messages) < 3 || llm.ValidateActiveTurn(messages) != nil ||
				messages[1].ToolCalls[0].ID != call.ID || messages[2].ToolCallID != call.ID {
				t.Fatal("provider did not receive the completed tool exchange")
			}
		}
		switch calls {
		case 1:
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}}, nil
		case 2:
			return llm.Response{}, llm.ErrUnavailable
		case 3:
			// Reject the whole batch before executing either entry.
			newCall := call
			newCall.ID = "new"
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{newCall, call}}}, nil
		case 4:
			newCall := call
			newCall.ID = "new"
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{newCall}}}, nil
		default:
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "Done."}}, nil
		}
	})
	var executed []string
	runtime, err := New(provider, continuationDefinitions{}, executorFunc(func(_ context.Context, call llm.ToolCall) (string, error) {
		executed = append(executed, call.ID)
		return "ok", nil
	}), "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = runtime.Continue(t.Context(), nil, "Test")
	var paused *PausedTurn
	if !errors.As(err, &paused) {
		t.Fatalf("wanted paused turn, got %v", err)
	}
	reply, turn, err := runtime.Resume(t.Context(), paused)
	if err != nil || reply.Message.Content != "Done." || llm.ValidateCompletedTurn(turn) != nil ||
		calls != 5 || !reflect.DeepEqual(executed, []string{"completed", "new"}) {
		t.Fatalf("calls=%d executed=%v err=%v", calls, executed, err)
	}
}

func TestPausedTurnPreservesProviderBudgetAndRateTiming(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    *llm.ProviderError
		limit  int
		usable bool
		wait   time.Duration
	}{
		{"turn limit reached", &llm.ProviderError{Category: llm.ErrUnavailable}, 2, false, 0},
		{"provider delay", &llm.ProviderError{Category: llm.ErrRateLimited, RetryAfter: 20 * time.Second}, 3, true, 20 * time.Second},
		{"TPM with no retry hint", &llm.ProviderError{Category: llm.ErrRateLimited, RateLimitScope: llm.RateLimitTokensPerMinute}, 3, true, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			runtime, err := New(providerFunc(func(_ context.Context, _ llm.Request) (llm.Response, error) {
				calls++
				if calls == 1 {
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
						{ID: "a", Name: "fake", Arguments: json.RawMessage(`{}`)},
					}}}, nil
				}
				return llm.Response{}, tc.err
			}), continuationDefinitions{}, executorFunc(func(context.Context, llm.ToolCall) (string, error) {
				return "ok", nil
			}), "test", slog.New(slog.NewTextHandler(io.Discard, nil)), WithProviderRequestLimit(tc.limit))
			if err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			_, _, err = runtime.Continue(t.Context(), nil, "Test")
			var paused *PausedTurn
			if !errors.As(err, &paused) || paused.CanResume() != tc.usable {
				t.Fatalf("unexpected pause: %v", err)
			}
			if tc.wait > 0 && (paused.RetryAt().Before(started.Add(tc.wait)) ||
				paused.RetryAt().After(time.Now().Add(tc.wait))) {
				t.Fatal("wrong retry deadline")
			}
			_, _, err = runtime.Resume(t.Context(), paused)
			if err != paused || calls != 2 || paused.CanResume() != tc.usable {
				t.Fatalf("early or exhausted resume made a request: calls=%d error=%v", calls, err)
			}
		})
	}
}
