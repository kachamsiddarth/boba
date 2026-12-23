package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"boba/internal/agent"
	"boba/internal/config"
	"boba/internal/contextusage"
	"boba/internal/customtools"
	"boba/internal/integrations"
	"boba/internal/llm"
	"boba/internal/mcpclient"
	"boba/internal/permissions"
	"boba/internal/radar/events"
	"boba/internal/skills"
	"boba/internal/tools"
)

// RunService exposes the agent through the application's run entry point.
type RunService struct {
	mcp          *mcpclient.Manager
	skills       skills.Catalog
	mu           sync.RWMutex
	closed       bool
	agent        *agent.Agent
	integrations *integrations.Manager
	application  *Application
	githubTools  []string
	custom       *customtools.Group
	customStore  customtools.Store
	radarEvents  config.Radar
	radarCapture events.CaptureOptions
	registry     *tools.Registry
	policy       permissions.PolicyEngine
	childDeps    *childDependencies
}

// Close releases integrations after the caller finishes all runs.
func (s *RunService) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var sidecarErr error
	if s.application != nil && s.application.radarSidecar != nil {
		sidecarErr = s.application.radarSidecar.Shutdown(context.Background())
	}
	mcpErr := s.mcp.Close()
	_, flush := s.traceContext(context.Background())
	flush()
	return errors.Join(sidecarErr, mcpErr, s.custom.Close(), s.integrations.Close())
}

func (s *RunService) MCPStatuses() []mcpclient.Status { return s.mcp.Status() }

func (s *RunService) refreshMCP(ctx context.Context) {
	if !s.mcp.NeedsRefresh() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.mcp.Refresh(ctx)
	}
}

// RefreshCustomTools publishes the current registered servers between runs.
// A failed start or registration leaves the previous tools available.
func (s *RunService) RefreshCustomTools(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("run service closed")
	}
	var owned []string
	for _, tool := range s.custom.Tools() {
		owned = append(owned, tool.Name())
	}
	disable := func() {
		_ = s.registry.Replace(owned, nil)
		_ = s.custom.Close()
		s.custom = nil
	}
	next, err := customtools.StartGroup(ctx, s.customStore)
	if err != nil {
		disable()
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = next.Close()
		disable()
		return err
	}
	if err := s.registry.Replace(owned, next.Tools()); err != nil {
		_ = next.Close()
		disable()
		return err
	}
	previous := s.custom
	s.custom = next
	return previous.Close()
}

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
	if provider != nil {
		provider = contextusage.Observe(provider)
	}
	engine, err := agent.New(provider, definitions, observedExecutor{executor}, model, logger, opts...)
	if err != nil {
		return nil, fmt.Errorf("construct run agent: %w", err)
	}
	return &RunService{agent: engine, registry: registry, policy: authorization.Policy}, nil
}

// Run executes one bounded conversation.
func (s *RunService) Run(ctx context.Context, message string) (llm.Response, error) {
	s.refreshMCP(ctx)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return llm.Response{}, errors.New("run service closed")
	}
	ctx, flush := s.traceContext(ctx)
	defer flush()
	return s.agent.Run(ctx, message)
}

// Continue returns the completed turn for an interface that owns its history.
func (s *RunService) Continue(ctx context.Context, history []llm.Message, message string) (llm.Response, []llm.Message, error) {
	return s.ContinueWithReference(ctx, history, message, "")
}

// ContinueWithReference uses the same runtime and permissions as Continue.
func (s *RunService) ContinueWithReference(ctx context.Context, history []llm.Message, message, reference string) (llm.Response, []llm.Message, error) {
	s.refreshMCP(ctx)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return llm.Response{}, nil, errors.New("run service closed")
	}
	ctx, flush := s.traceContext(ctx)
	defer flush()
	return s.agent.ContinueWithReference(ctx, history, message, reference)
}

// Resume continues the same in-process turn after a provider failure.
func (s *RunService) Resume(ctx context.Context, paused *agent.PausedTurn) (llm.Response, []llm.Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return llm.Response{}, nil, errors.New("run service closed")
	}
	ctx, flush := s.traceContext(ctx)
	defer flush()
	return s.agent.Resume(ctx, paused)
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
	trace := traceFrom(ctx)
	invocation, _ := agent.ToolInvocationFromContext(ctx)
	if _, dispatch := invocation.RunState.(*dispatchRun); trace == nil || call.Name != spawnName || !dispatch {
		return e.Executor.Execute(ctx, call)
	}
	event := events.AgentTrace{ExecutionID: invocation.RunID, BatchID: invocation.CallFingerprint,
		AgentID: "orchestrator", Role: "mom", Stage: "delegation_requested"}
	trace.emit(event)
	result, err := e.Executor.Execute(ctx, call)
	event.Stage = "results_returned"
	if err != nil {
		event.Stage = "delegation_rejected"
	}
	trace.emit(event)
	return result, err
}
