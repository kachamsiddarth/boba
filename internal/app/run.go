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
	registry     *tools.Registry
	policy       permissions.PolicyEngine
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
	definitions := policyDefinitions{registry: registry, policy: authorization.Policy}
	engine, err := agent.New(provider, definitions, observedExecutor{executor}, model, logger, opts...)
	if err != nil {
		return nil, fmt.Errorf("construct run agent: %w", err)
	}
	return &RunService{agent: engine, registry: registry, policy: authorization.Policy}, nil
}

// Run executes one bounded conversation.
func (s *RunService) Run(ctx context.Context, message string) (llm.Response, error) {
	return s.agent.Run(ctx, message)
}

// Continue returns the completed turn for an interface that owns its history.
func (s *RunService) Continue(ctx context.Context, history []llm.Message, message string) (llm.Response, []llm.Message, error) {
	return s.agent.Continue(ctx, history, message)
}

// ToolDefinitions lists definitions that are currently available for provider
// discovery. Approval-required tools are included; the executor still prompts.
func (s *RunService) ToolDefinitions() []llm.ToolDefinition {
	definitions, _ := s.registry.AvailableDefinitions(context.Background(), s.policy)
	return definitions
}

// ToolAvailability lists every registered tool, including those excluded from
// provider requests by the active permission policy.
func (s *RunService) ToolAvailability() ([]tools.ToolAvailability, error) {
	return s.registry.Availability(context.Background(), s.policy)
}

type policyDefinitions struct {
	registry *tools.Registry
	policy   permissions.PolicyEngine
}

func (d policyDefinitions) Definitions() []llm.ToolDefinition {
	definitions, _ := d.registry.AvailableDefinitions(context.Background(), d.policy)
	return definitions
}

func (d policyDefinitions) DefinitionsFor(ctx context.Context) ([]llm.ToolDefinition, error) {
	return d.registry.AvailableDefinitions(ctx, d.policy)
}

type toolObserverKey struct{}

// WithToolObserver reports each attempted tool call without its arguments.
// The observer runs synchronously and should return promptly.
func WithToolObserver(ctx context.Context, notify func(name string)) context.Context {
	return context.WithValue(ctx, toolObserverKey{}, notify)
}

type observedExecutor struct{ *tools.Executor }

func (e observedExecutor) Execute(ctx context.Context, call llm.ToolCall) (string, error) {
	if notify, ok := ctx.Value(toolObserverKey{}).(func(string)); ok && notify != nil {
		notify(call.Name)
	}
	return e.Executor.Execute(ctx, call)
}
