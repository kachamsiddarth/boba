package app

import (
	"context"
	"fmt"
	"log/slog"

	"boba/internal/agent"
	"boba/internal/integrations"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
)

// RunService exposes the agent through the application's run entry point.
type RunService struct {
	agent        *agent.Agent
	integrations *integrations.Manager
}

// Close releases integrations after the caller finishes all runs.
func (s *RunService) Close() error { return s.integrations.Close() }

// NewRunService wires the agent and executor to an empty tool registry.
func NewRunService(provider llm.Provider, model string, logger *slog.Logger) (*RunService, error) {
	policy, err := permissions.NewPolicy(permissions.Config{})
	if err != nil {
		return nil, err
	}
	return newRunService(provider, model, logger, tools.NewRegistry(), tools.Authorization{Policy: policy})
}

func newRunService(provider llm.Provider, model string, logger *slog.Logger, registry *tools.Registry, authorization tools.Authorization, opts ...agent.Option) (*RunService, error) {
	executor, err := tools.NewExecutor(registry, logger, tools.DefaultTimeout, authorization)
	if err != nil {
		return nil, fmt.Errorf("construct tool executor: %w", err)
	}
	engine, err := agent.New(provider, registry, executor, model, logger, opts...)
	if err != nil {
		return nil, fmt.Errorf("construct run agent: %w", err)
	}
	return &RunService{agent: engine}, nil
}

// Run executes one bounded conversation.
func (s *RunService) Run(ctx context.Context, message string) (llm.Response, error) {
	return s.agent.Run(ctx, message)
}
