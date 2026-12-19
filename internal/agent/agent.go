// Package agent orchestrates bounded model requests and sequential tool calls.
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"boba/internal/llm"
	"boba/internal/tools"
)

const (
	// MaxProviderRequests bounds model requests per run.
	MaxProviderRequests = 8
	// MaxToolCalls bounds attempted calls, including rejected calls.
	MaxToolCalls = 16
	// RunTimeout bounds the entire conversation.
	RunTimeout = 2 * time.Minute
)

// ErrLimit identifies an exhausted request or call budget.
var ErrLimit = errors.New("agent execution limit reached")

// Definitions supplies the tools advertised at the start of a run.
type Definitions interface{ Definitions() []llm.ToolDefinition }

// ContextualDefinitions can re-evaluate currently available tools before each
// provider request. Implementations should fail closed if authorization cannot
// be evaluated. The executor still checks policy independently at execution.
type ContextualDefinitions interface {
	DefinitionsFor(context.Context) ([]llm.ToolDefinition, error)
}

// Executor validates and invokes individual tool calls.
type Executor interface {
	Execute(context.Context, llm.ToolCall) (string, error)
}

// ContextSelector selects messages for one provider request.
type ContextSelector interface {
	Select(ctx context.Context, model string, tools []llm.ToolDefinition, history, active []llm.Message) ([]llm.Message, error)
}

// Option configures an agent at construction.
type Option func(*Agent)

// WithContextSelector enables selection before each provider request.
func WithContextSelector(selector ContextSelector) Option {
	return func(a *Agent) { a.selector = selector }
}

// Agent coordinates one in-memory conversation per Run call.
type Agent struct {
	provider    llm.Provider
	definitions Definitions
	executor    Executor
	model       string
	logger      *slog.Logger
	selector    ContextSelector
}

// New assembles an agent with explicit dependencies.
func New(provider llm.Provider, definitions Definitions, executor Executor, model string, logger *slog.Logger, opts ...Option) (*Agent, error) {
	if provider == nil || definitions == nil || executor == nil || strings.TrimSpace(model) == "" || logger == nil {
		return nil, errors.New("agent requires a provider, tool definitions, executor, model, and logger")
	}
	a := &Agent{provider: provider, definitions: definitions, executor: executor, model: model, logger: logger}
	for _, option := range opts {
		option(a)
	}
	return a, nil
}

// Run returns the final assistant response or an execution error.
func (a *Agent) Run(ctx context.Context, message string) (llm.Response, error) {
	response, err := a.run(ctx, nil, message, "", nil)
	return response, err
}

// Continue appends one complete turn to a copy of history. On failure no
// transcript is returned for persistence.
func (a *Agent) Continue(ctx context.Context, history []llm.Message, message string) (llm.Response, []llm.Message, error) {
	return a.ContinueWithReference(ctx, history, message, "")
}

// ContinueWithReference adds an untrusted reference to the request view of
// the active user message. The reference does not become part of the transcript.
func (a *Agent) ContinueWithReference(ctx context.Context, history []llm.Message, message, reference string) (llm.Response, []llm.Message, error) {
	var turn []llm.Message
	response, err := a.run(ctx, history, message, reference, &turn)
	return response, turn, err
}

func (a *Agent) run(ctx context.Context, history []llm.Message, message, reference string, turn *[]llm.Message) (llm.Response, error) {
	if strings.TrimSpace(message) == "" {
		return llm.Response{}, fmt.Errorf("%w: message must not be empty", llm.ErrInvalidRequest)
	}
	ctx, cancel := context.WithTimeout(ctx, RunTimeout)
	defer cancel()
	active := []llm.Message{{Role: llm.RoleUser, Content: message}}
	if reference != "" {
		ctx = tools.WithRequiredApproval(ctx)
	}
	remainingCalls := MaxToolCalls
	retriedGeneration := false
	for iteration := 1; iteration <= MaxProviderRequests; iteration++ {
		if err := ctx.Err(); err != nil {
			return llm.Response{}, err
		}
		var definitions []llm.ToolDefinition
		if dynamic, ok := a.definitions.(ContextualDefinitions); ok {
			var err error
			definitions, err = dynamic.DefinitionsFor(ctx)
			if err != nil {
				return llm.Response{}, err
			}
		} else {
			definitions = a.definitions.Definitions()
		}
		var messages []llm.Message
		requestTurn := active
		if reference != "" {
			requestTurn = slices.Clone(active)
			requestTurn[0].Content += reference
		}
		if a.selector != nil {
			var err error
			messages, err = a.selector.Select(ctx, a.model, definitions, history, requestTurn)
			if err != nil {
				return llm.Response{}, err
			}
		} else {
			messages = make([]llm.Message, 0, len(history)+len(requestTurn))
			messages = append(messages, history...)
			messages = append(messages, requestTurn...)
		}
		req := llm.Request{Model: a.model, Messages: messages, Tools: definitions}
		start := time.Now()
		response, err := a.provider.Complete(ctx, req)
		a.logger.DebugContext(ctx, "model request completed", "iteration", iteration, "duration", time.Since(start),
			"success", err == nil, "tool_calls_attempted", MaxToolCalls-remainingCalls,
			"prompt_tokens", response.Usage.PromptTokens, "completion_tokens", response.Usage.CompletionTokens)
		if err != nil {
			if errors.Is(err, llm.ErrToolGeneration) {
				if !retriedGeneration && iteration < MaxProviderRequests && len(definitions) > 0 && ctx.Err() == nil {
					retriedGeneration = true
					a.logger.DebugContext(ctx, "retrying rejected model tool generation", "iteration", iteration)
					continue
				}
				return llm.Response{}, fmt.Errorf("provider request %d after %d tool attempts: %w", iteration, MaxToolCalls-remainingCalls, err)
			}
			return llm.Response{}, err
		}
		if err := ctx.Err(); err != nil {
			return llm.Response{}, err
		}
		assistant := response.Message
		if assistant.Role != llm.RoleAssistant || (len(assistant.ToolCalls) == 0 && strings.TrimSpace(assistant.Content) == "") {
			return llm.Response{}, fmt.Errorf("%w: expected assistant text or tool calls", llm.ErrProvider)
		}
		if len(assistant.ToolCalls) == 0 {
			if turn != nil {
				*turn = append(active, assistant)
			}
			return response, nil
		}
		if iteration == MaxProviderRequests {
			return llm.Response{}, fmt.Errorf("%w: no provider requests remain", ErrLimit)
		}
		if len(assistant.ToolCalls) > remainingCalls {
			return llm.Response{}, fmt.Errorf("%w: tool batch exceeds remaining call budget", ErrLimit)
		}
		if err := validateBatch(assistant.ToolCalls); err != nil {
			return llm.Response{}, err
		}
		remainingCalls -= len(assistant.ToolCalls)
		assistant.ToolCalls = slices.Clone(assistant.ToolCalls)
		active = append(active, assistant)
		for i, call := range assistant.ToolCalls {
			if err := ctx.Err(); err != nil {
				return llm.Response{}, err
			}
			result, err := a.executor.Execute(ctx, call)
			if err != nil {
				result = recoverableMessage(err)
				if result == "" {
					return llm.Response{}, err
				}
				if !llm.ValidToolArguments(call.Arguments) {
					// Preserve the call ID and error for the model, but don't
					// replay invalid JSON in the API or the saved transcript.
					// The executor saw the original arguments and rejected them.
					assistant.ToolCalls[i].Arguments = []byte("{}")
				}
			}
			active = append(active, llm.Message{Role: llm.RoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: result})
		}
	}
	return llm.Response{}, ErrLimit
}

func validateBatch(calls []llm.ToolCall) error {
	ids := make(map[string]struct{}, len(calls))
	for _, call := range calls {
		if strings.TrimSpace(call.ID) == "" {
			return fmt.Errorf("%w: tool call is missing an ID", llm.ErrProvider)
		}
		if _, exists := ids[call.ID]; exists {
			return fmt.Errorf("%w: duplicate tool call ID", llm.ErrProvider)
		}
		ids[call.ID] = struct{}{}
	}
	return nil
}

func recoverableMessage(err error) string {
	if errors.Is(err, tools.ErrInfrastructure) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ""
	}
	for _, category := range []error{tools.ErrUnknownTool, tools.ErrInvalidArguments, tools.ErrToolFailed, tools.ErrToolTimeout, tools.ErrResultTooLarge, tools.ErrPermissionDenied, tools.ErrApprovalRejected, tools.ErrApprovalUnavailable} {
		if errors.Is(err, category) {
			return "Tool error: " + category.Error()
		}
	}
	return ""
}
