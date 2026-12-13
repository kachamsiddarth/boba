package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"testing"

	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
)

func TestRunSessionPersistsAndResumesDeniedCall(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.Storage.Path = filepath.Join(t.TempDir(), "transcript.db")
	cfg.Permissions = &permissions.Config{}
	store, closeStore, err := OpenSessions(ctx, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeStore() })
	if _, err := store.Create(ctx, "example"); err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	call := llm.ToolCall{ID: "one", Name: "calculator", Arguments: json.RawMessage(`{"expression":"25+75"}`)}
	history := []llm.Message{
		{Role: llm.RoleUser, Content: "first"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
		{Role: llm.RoleTool, ToolCallID: "one", ToolName: "calculator", Content: "Tool error: " + tools.ErrPermissionDenied.Error()},
		{Role: llm.RoleAssistant, Content: "denied"},
	}
	requests := 0
	service, err := a.newWorkspaceRunService(fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		requests++
		switch requests {
		case 1:
			return llm.Response{Message: history[1]}, nil
		case 2:
			if !reflect.DeepEqual(req.Messages, history[:3]) {
				t.Fatalf("tool exchange=%+v", req.Messages)
			}
			return llm.Response{Message: history[3]}, nil
		case 3:
			want := append(append([]llm.Message(nil), history...), llm.Message{Role: llm.RoleUser, Content: "next"})
			if !reflect.DeepEqual(req.Messages, want) {
				t.Fatalf("resume=%+v", req.Messages)
			}
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "continued"}}, nil
		default:
			t.Fatal("unexpected provider call")
			return llm.Response{}, nil
		}
	}), "fake", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range []struct{ prompt, answer string }{{"first", "denied"}, {"next", "continued"}} {
		response, err := service.RunSession(ctx, store, "example", run.prompt)
		if err != nil || response.Message.Content != run.answer {
			t.Fatalf("response=%+v error=%v", response, err)
		}
	}
	s, stored, err := store.Load(ctx, "example")
	if err != nil || s.Revision != 2 || len(stored) != 6 || !reflect.DeepEqual(stored[:4], history) || requests != 3 {
		t.Fatalf("session=%+v history=%+v requests=%d error=%v", s, stored, requests, err)
	}
}

func TestRunSessionFailureLeavesHistoryUnchanged(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.Path = filepath.Join(t.TempDir(), "transcript.db")
	store, closeStore, err := OpenSessions(context.Background(), cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore()
	session, err := store.Create(context.Background(), "example")
	if err != nil {
		t.Fatal(err)
	}
	history := []llm.Message{{Role: llm.RoleUser, Content: "saved"}, {Role: llm.RoleAssistant, Content: "answer"}}
	if err := store.Append(context.Background(), session, history); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want error
	}{
		{"provider", llm.ErrUnavailable}, {"cancellation", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			a, err := New(cfg, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			service, err := a.newWorkspaceRunService(fakeProvider(func(_ context.Context, _ llm.Request) (llm.Response, error) {
				calls++
				if calls == 1 {
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
						{ID: "one", Name: "calculator", Arguments: json.RawMessage(`{"expression":"1+1"}`)},
					}}}, nil
				}
				if tc.want == context.Canceled {
					cancel()
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "late"}}, nil
				}
				return llm.Response{}, tc.want
			}), "fake", nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.RunSession(ctx, store, "example", "discard"); !errors.Is(err, tc.want) || calls != 2 {
				t.Fatalf("calls=%d error=%v", calls, err)
			}
			actual, got, err := store.Load(context.Background(), "example")
			if err != nil || actual.Revision != 1 || !reflect.DeepEqual(got, history) {
				t.Fatalf("revision=%d history=%+v error=%v", actual.Revision, got, err)
			}
		})
	}
}
