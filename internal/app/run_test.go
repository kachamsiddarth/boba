package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"boba/internal/llm"
)

type fakeProvider func(context.Context, llm.Request) (llm.Response, error)

func (f fakeProvider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	return f(ctx, req)
}

func TestRunService(t *testing.T) {
	var logs bytes.Buffer
	want := llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "answer"}, FinishReason: "stop", Usage: llm.Usage{TotalTokens: 3}}
	type contextKey struct{}
	ctx := context.WithValue(context.Background(), contextKey{}, "context-marker")
	calls := 0
	provider := fakeProvider(func(gotCtx context.Context, req llm.Request) (llm.Response, error) {
		calls++
		if gotCtx.Value(contextKey{}) != ctx.Value(contextKey{}) {
			t.Error("caller context value was not preserved")
		}
		if _, ok := gotCtx.Deadline(); !ok {
			t.Error("agent did not propagate a run deadline")
		}
		if !reflect.DeepEqual(req, llm.Request{Model: "test-model", Messages: []llm.Message{{Role: llm.RoleUser, Content: "prompt-sentinel"}}}) {
			t.Errorf("request = %+v", req)
		}
		return want, nil
	})
	service, err := NewRunService(provider, "test-model", slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	got, err := service.Run(ctx, "prompt-sentinel")
	if err != nil || !reflect.DeepEqual(got, want) || calls != 1 {
		t.Fatalf("response=%+v error=%v calls=%d", got, err, calls)
	}
	if strings.Contains(logs.String(), "prompt-sentinel") || strings.Contains(logs.String(), "answer") {
		t.Fatal("content leaked to logs")
	}
}

func TestRunServiceErrors(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	providerErr := &llm.ProviderError{Category: llm.ErrRateLimited, StatusCode: 429}
	calls := 0
	service, err := NewRunService(fakeProvider(func(ctx context.Context, req llm.Request) (llm.Response, error) {
		calls++
		return llm.Response{}, providerErr
	}), "model", logger)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"", " \t\n"} {
		if _, err := service.Run(context.Background(), message); !errors.Is(err, llm.ErrInvalidRequest) {
			t.Fatalf("error = %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := service.Run(ctx, "hello"); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if calls != 0 {
		t.Fatal("provider called for invalid/canceled request")
	}
	if _, err := service.Run(context.Background(), "hello"); err != providerErr || !errors.Is(err, llm.ErrRateLimited) {
		t.Fatalf("error identity lost: %v", err)
	}
}

func TestRunServiceActiveCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service, err := NewRunService(fakeProvider(func(ctx context.Context, req llm.Request) (llm.Response, error) {
		cancel()
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}), "model", slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Run(ctx, "hello"); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
}

func TestRunServiceDependencies(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	provider := fakeProvider(func(context.Context, llm.Request) (llm.Response, error) { return llm.Response{}, nil })
	for _, tt := range []struct {
		provider llm.Provider
		model    string
		logger   *slog.Logger
	}{
		{nil, "model", logger}, {provider, " ", logger}, {provider, "model", nil},
	} {
		if _, err := NewRunService(tt.provider, tt.model, tt.logger); err == nil {
			t.Fatal("accepted invalid dependencies")
		}
	}
}
