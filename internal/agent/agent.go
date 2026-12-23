// Package agent orchestrates bounded model requests and sequential tool calls.
package agent

import (
	"context"
	"crypto/rand"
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
	// MaxCodingProviderRequests allows serial tool-calling models to finish a
	// bounded inspect, edit, test, repair, retest and build workflow.
	MaxCodingProviderRequests = 12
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

// WithProviderRequestLimit sets an application-selected limit for this agent.
func WithProviderRequestLimit(limit int) Option {
	return func(a *Agent) { a.requestLimit = limit }
}

// WithSystemInstruction prefixes the provider view without adding to the saved turn.
func WithSystemInstruction(text string) Option {
	return func(a *Agent) { a.systemInstruction = text }
}

// WithToolRunState allocates application-owned tool state once per turn,
// including turns resumed after a provider failure.
func WithToolRunState(newState func() any) Option {
	return func(a *Agent) { a.newToolRunState = newState }
}

type toolResultObserverKey struct{}

// WithToolResultObserver observes the same completed tool results sent back to
// the provider. It does not publish tool arguments or mutate the transcript.
func WithToolResultObserver(ctx context.Context, observe func(llm.Message)) context.Context {
	return context.WithValue(ctx, toolResultObserverKey{}, observe)
}

// Agent coordinates one in-memory conversation per Run call.
type Agent struct {
	provider          llm.Provider
	definitions       Definitions
	executor          Executor
	model             string
	logger            *slog.Logger
	selector          ContextSelector
	requestLimit      int
	systemInstruction string
	newToolRunState   func() any
}

// New assembles an agent with explicit dependencies.
func New(provider llm.Provider, definitions Definitions, executor Executor, model string, logger *slog.Logger, opts ...Option) (*Agent, error) {
	if provider == nil || definitions == nil || executor == nil || strings.TrimSpace(model) == "" || logger == nil {
		return nil, errors.New("agent requires a provider, tool definitions, executor, model, and logger")
	}
	a := &Agent{provider: provider, definitions: definitions, executor: executor, model: model, logger: logger, requestLimit: MaxProviderRequests}
	for _, option := range opts {
		option(a)
	}
	if a.requestLimit < 1 || a.requestLimit > MaxCodingProviderRequests {
		return nil, errors.New("invalid agent provider request limit")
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
	history = cloneMessages(history)
	if a.systemInstruction != "" {
		history = append([]llm.Message{{Role: llm.RoleSystem, Content: a.systemInstruction}}, history...)
	}
	id, _ := ctx.Value(executionIDKey{}).(string)
	if id == "" {
		id = rand.Text()
	}
	state := &turnState{
		runID:   id,
		history: history, active: []llm.Message{{Role: llm.RoleUser, Content: message}},
		reference: reference, remainingCalls: MaxToolCalls, remainingTime: RunTimeout,
	}
	if a.newToolRunState != nil {
		state.toolRunState = a.newToolRunState()
	}
	return a.continueTurn(ctx, state, turn)
}

func (a *Agent) continueTurn(ctx context.Context, state *turnState, turn *[]llm.Message) (_ llm.Response, runErr error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, state.remainingTime)
	resumed := state.requests != 0
	observe := func(start bool) {
		notifyRun(ctx, RunObservation{RunID: state.runID, Started: start, Resumed: resumed,
			Requests: state.requests, RequestLimit: a.requestLimit, ToolAttempts: MaxToolCalls - state.remainingCalls,
			Duration: RunTimeout - state.remainingTime, Err: runErr, ToolState: state.toolRunState})
	}
	defer func() {
		cancel()
		state.remainingTime -= time.Since(started)
		observe(false)
	}()
	observe(true)
	if state.reference != "" {
		ctx = tools.WithRequiredApproval(ctx)
	}
	observeResult, _ := ctx.Value(toolResultObserverKey{}).(func(llm.Message))
	for state.requests < a.requestLimit {
		if err := ctx.Err(); err != nil {
			return llm.Response{}, a.pause(state, err)
		}
		var definitions []llm.ToolDefinition
		if dynamic, ok := a.definitions.(ContextualDefinitions); ok {
			var err error
			definitions, err = dynamic.DefinitionsFor(ctx)
			if err != nil {
				return llm.Response{}, a.pause(state, err)
			}
		} else {
			definitions = a.definitions.Definitions()
		}
		var messages []llm.Message
		requestTurn := state.active
		if state.reference != "" {
			requestTurn = slices.Clone(state.active)
			requestTurn[0].Content += state.reference
		}
		history := state.history
		if state.retryHint {
			history = append([]llm.Message{{Role: llm.RoleSystem, Content: retryInstruction}}, history...)
			state.retryHint = false
		}
		if a.selector != nil {
			var err error
			messages, err = a.selector.Select(ctx, a.model, definitions, history, requestTurn)
			if err != nil {
				return llm.Response{}, a.pause(state, err)
			}
		} else {
			messages = make([]llm.Message, 0, len(history)+len(requestTurn))
			messages = append(messages, history...)
			messages = append(messages, requestTurn...)
		}
		req := llm.Request{Model: a.model, Messages: messages, Tools: definitions}
		state.requests++
		start := time.Now()
		response, err := a.provider.Complete(ctx, req)
		a.logger.DebugContext(ctx, "model request completed", "iteration", state.requests, "duration", time.Since(start),
			"success", err == nil, "tool_calls_attempted", MaxToolCalls-state.remainingCalls,
			"prompt_tokens", response.Usage.PromptTokens, "completion_tokens", response.Usage.CompletionTokens)
		assistant := response.Message
		if err == nil {
			switch {
			case assistant.Role != llm.RoleAssistant || assistant.ToolCallID != "" || assistant.ToolName != "":
				err = fmt.Errorf("%w: expected an assistant message", llm.ErrInvalidResponse)
			case len(assistant.ToolCalls) == 0 && strings.TrimSpace(assistant.Content) == "":
				err = fmt.Errorf("%w: assistant message contained no usable text or tool calls", llm.ErrInvalidResponse)
			default:
				err = validateBatch(assistant.ToolCalls, state.completedIDs)
			}
		}
		if err != nil {
			generation := errors.Is(err, llm.ErrToolGeneration)
			retryable := generation || (len(state.active) > 1 && errors.Is(err, llm.ErrInvalidResponse))
			if retryable && !state.retriedGeneration && state.requests < a.requestLimit &&
				len(definitions) > 0 && ctx.Err() == nil {
				state.retriedGeneration, state.retryHint = true, true
				a.logger.DebugContext(ctx, "retrying invalid provider response", "iteration", state.requests)
				continue
			}
			if retryable {
				err = fmt.Errorf("provider request %d after %d tool attempts: %w", state.requests, MaxToolCalls-state.remainingCalls, err)
			}
			return llm.Response{}, a.pause(state, err)
		}
		if err := ctx.Err(); err != nil {
			return llm.Response{}, a.pause(state, err)
		}
		if len(assistant.ToolCalls) == 0 {
			if turn != nil {
				*turn = append(state.active, assistant)
			}
			return response, nil
		}
		if state.requests == a.requestLimit {
			return llm.Response{}, a.pause(state, fmt.Errorf("%w: no provider requests remain", ErrLimit))
		}
		if len(assistant.ToolCalls) > state.remainingCalls {
			return llm.Response{}, a.pause(state, fmt.Errorf("%w: tool batch exceeds remaining call budget", ErrLimit))
		}
		assistant.ToolCalls = slices.Clone(assistant.ToolCalls)
		for i := range assistant.ToolCalls {
			assistant.ToolCalls[i].Arguments = slices.Clone(assistant.ToolCalls[i].Arguments)
		}
		state.active = append(state.active, assistant)
		if state.completedIDs == nil {
			state.completedIDs = make(map[string]bool)
		}
		for i, call := range assistant.ToolCalls {
			if err := ctx.Err(); err != nil {
				return llm.Response{}, err
			}
			state.remainingCalls--
			result, err := a.executor.Execute(withToolInvocation(ctx, state.runID, call, state.toolRunState), call)
			if err != nil {
				result = recoverableMessage(err)
				if result == "" {
					return llm.Response{}, err
				}
				if errors.Is(err, tools.ErrMalformedArguments) || !llm.ValidToolArguments(call.Arguments) {
					// Preserve the call ID and error for the model, but don't
					// replay invalid JSON in the API or the saved transcript.
					// The executor saw the original arguments and rejected them.
					assistant.ToolCalls[i].Arguments = []byte("{}")
				}
			}
			toolResult := llm.Message{Role: llm.RoleTool, ToolCallID: call.ID, ToolName: call.Name, Content: result}
			state.active = append(state.active, toolResult)
			state.completedIDs[call.ID] = true
			if observeResult != nil {
				observeResult(toolResult)
			}
		}
	}
	return llm.Response{}, ErrLimit
}

func validateBatch(calls []llm.ToolCall, completed map[string]bool) error {
	ids := make(map[string]struct{}, len(calls))
	for _, call := range calls {
		if strings.TrimSpace(call.ID) == "" {
			return fmt.Errorf("%w: tool call is missing an ID", llm.ErrInvalidResponse)
		}
		if completed[call.ID] {
			return fmt.Errorf("%w: tool call ID already has a result in this turn", llm.ErrInvalidResponse)
		}
		if _, exists := ids[call.ID]; exists {
			return fmt.Errorf("%w: duplicate tool call ID", llm.ErrInvalidResponse)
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
