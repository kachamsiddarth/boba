package app

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"boba/internal/agent"
	"boba/internal/contextusage"
	"boba/internal/contextwindow"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
)

func TestContextUsageObservesSelectedRequest(t *testing.T) {
	selector, err := contextwindow.New(200, 20, contextwindow.ByteEstimator{})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	policy, err := permissions.NewPolicy(permissions.Config{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := newRunService(fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		calls++
		if len(req.Messages) != 2 || req.Messages[0].Role != llm.RoleSystem || req.Messages[1].Content != "current" {
			t.Fatal("expected selected system and active messages")
		}
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "answer"}, Usage: llm.Usage{PromptTokens: 25}}, nil
	}), "test", slog.New(slog.NewTextHandler(io.Discard, nil)), tools.NewRegistry(), tools.Authorization{Policy: policy}, agent.WithContextSelector(selector))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	history := []llm.Message{
		{Role: llm.RoleSystem, Content: "internal system text"},
		{Role: llm.RoleUser, Content: strings.Repeat("old context ", 500)},
		{Role: llm.RoleAssistant, Content: "old answer"},
	}
	var samples []contextusage.Snapshot
	ctx := contextusage.WithObserver(t.Context(), func(s contextusage.Snapshot) { samples = append(samples, s) })
	if _, _, err := service.Continue(ctx, history, "current"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(samples) != 2 || samples[0].Breakdown.History != 0 || samples[0].Breakdown.System <= 0 || samples[1].Reported != 25 {
		t.Fatalf("unexpected request counts: %+v", samples)
	}
}
