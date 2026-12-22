package agent

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"boba/internal/llm"
)

const retryInstruction = "The previous provider response was invalid. Continue the user's task using any supplied tool results. Do not repeat completed operations. If you need a tool, use an advertised name and arguments that match its schema."

type turnState struct {
	runID                        string
	history, active              []llm.Message
	reference                    string
	requests, remainingCalls     int
	remainingTime                time.Duration
	retriedGeneration, retryHint bool
	completedIDs                 map[string]bool
	toolRunState                 any
}

// PausedTurn holds an in-process continuation at a complete tool-batch boundary.
// It can be claimed only once, by the agent that created it.
type PausedTurn struct {
	cause   error
	owner   *Agent
	retryAt time.Time
	mu      sync.Mutex
	state   *turnState
}

func (p *PausedTurn) Error() string      { return p.cause.Error() }
func (p *PausedTurn) Unwrap() error      { return p.cause }
func (p *PausedTurn) RetryAt() time.Time { return p.retryAt }

func (p *PausedTurn) CanResume() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.canResumeLocked()
}

func (p *PausedTurn) canResumeLocked() bool {
	return p.state != nil && p.state.requests < p.owner.requestLimit && p.state.remainingTime > 0
}

func (a *Agent) pause(state *turnState, cause error) error {
	if len(state.active) < 2 || llm.ValidateActiveTurn(state.active) != nil {
		return cause
	}
	p := &PausedTurn{cause: cause, owner: a, state: state}
	var providerErr *llm.ProviderError
	if errors.As(cause, &providerErr) {
		wait := providerErr.RetryAfter
		if wait <= 0 && providerErr.RateLimitScope == llm.RateLimitTokensPerMinute {
			wait = time.Minute
		}
		if wait > 0 {
			p.retryAt = time.Now().Add(wait)
		}
	}
	return p
}

// Resume continues from completed tool results using the original turn budgets.
func (a *Agent) Resume(ctx context.Context, p *PausedTurn) (llm.Response, []llm.Message, error) {
	if p == nil || p.owner != a {
		return llm.Response{}, nil, errors.New("paused turn belongs to another runtime")
	}
	p.mu.Lock()
	if !p.canResumeLocked() || ctx.Err() != nil || time.Now().Before(p.retryAt) {
		p.mu.Unlock()
		return llm.Response{}, nil, p
	}
	state := p.state
	p.state = nil
	p.mu.Unlock()
	state.retryHint = errors.Is(p.cause, llm.ErrToolGeneration) || errors.Is(p.cause, llm.ErrInvalidResponse)

	var turn []llm.Message
	response, err := a.continueTurn(ctx, state, &turn)
	return response, turn, err
}

func cloneMessages(messages []llm.Message) []llm.Message {
	messages = slices.Clone(messages)
	for i := range messages {
		calls := slices.Clone(messages[i].ToolCalls)
		for j := range calls {
			calls[j].Arguments = slices.Clone(calls[j].Arguments)
		}
		messages[i].ToolCalls = calls
	}
	return messages
}
