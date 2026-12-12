package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"boba/internal/llm"
)

type RunService struct {
	provider llm.Provider
	model    string
	logger   *slog.Logger
}

func NewRunService(provider llm.Provider, model string, logger *slog.Logger) (*RunService, error) {
	if provider == nil || strings.TrimSpace(model) == "" || logger == nil {
		return nil, fmt.Errorf("run service requires a provider, model, and logger")
	}
	return &RunService{provider: provider, model: model, logger: logger}, nil
}

// Run makes exactly one provider call. Prompts and response text are not logged.
func (s *RunService) Run(ctx context.Context, message string) (llm.Response, error) {
	if strings.TrimSpace(message) == "" {
		return llm.Response{}, fmt.Errorf("%w: message must not be empty", llm.ErrInvalidRequest)
	}
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	start := time.Now()
	response, err := s.provider.Complete(ctx, llm.Request{
		Model:    s.model,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: message}},
	})
	s.logger.DebugContext(ctx, "model request completed", "duration", time.Since(start), "success", err == nil)
	if err != nil {
		return llm.Response{}, err
	}
	return response, nil
}
