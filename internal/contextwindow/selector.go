package contextwindow

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"boba/internal/llm"
)

// BudgetError reports that mandatory content cannot fit the estimated input budget.
type BudgetError struct {
	InputBudget int
}

func (e *BudgetError) Error() string {
	return fmt.Sprintf("mandatory context exceeds the estimated input budget of %d tokens; shorten the request, reduce tool output, or adjust the context budget", e.InputBudget)
}

// Selector builds a request view without changing the stored or active transcript.
type Selector struct {
	inputBudget int
	estimator   TokenEstimator
}

// New creates a selector with response headroom subtracted from the total.
func New(total, reserve int, estimator TokenEstimator) (*Selector, error) {
	if reserve <= 0 || total <= reserve || estimator == nil {
		return nil, errors.New("context requires a positive response reserve smaller than the token budget and a token estimator")
	}
	return &Selector{inputBudget: total - reserve, estimator: estimator}, nil
}

// Select retains leading system messages, a contiguous suffix of completed
// turns, and every active-turn message.
func (s *Selector) Select(ctx context.Context, model string, tools []llm.ToolDefinition, history, active []llm.Message) ([]llm.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	system, ends, err := llm.CompletedTurns(history)
	if err != nil {
		return nil, fmt.Errorf("completed history: %w", err)
	}
	if err := llm.ValidateActiveTurn(active); err != nil {
		return nil, fmt.Errorf("active turn: %w", err)
	}
	overhead, err := s.estimator.RequestCost(model, tools)
	if err != nil {
		return nil, s.mandatoryError(err)
	}
	mandatory, err := addCosts(0, overhead)
	if err != nil {
		return nil, s.mandatoryError(err)
	}
	for _, messages := range [][]llm.Message{history[:system], active} {
		cost, err := s.messageCost(ctx, model, messages)
		if err != nil {
			return nil, s.mandatoryError(err)
		}
		mandatory, err = addCosts(mandatory, cost)
		if err != nil {
			return nil, s.mandatoryError(err)
		}
	}
	if mandatory > s.inputBudget {
		return nil, &BudgetError{InputBudget: s.inputBudget}
	}
	remaining := s.inputBudget - mandatory
	start := len(history)
	for i := len(ends) - 1; i >= 0; i-- {
		begin := system
		if i > 0 {
			begin = ends[i-1]
		}
		cost, err := s.messageCost(ctx, model, history[begin:ends[i]])
		if errors.Is(err, errEstimateOverflow) || (err == nil && cost > remaining) {
			break
		}
		if err != nil {
			return nil, err
		}
		remaining -= cost
		start = begin
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	view := make([]llm.Message, 0, system+len(history)-start+len(active))
	view = append(view, history[:system]...)
	view = append(view, history[start:]...)
	view = append(view, active...)
	for i := range view {
		if len(view[i].ToolCalls) == 0 {
			continue
		}
		view[i].ToolCalls = slices.Clone(view[i].ToolCalls)
		for j := range view[i].ToolCalls {
			call := &view[i].ToolCalls[j]
			call.Arguments = slices.Clone(call.Arguments)
		}
	}
	return view, nil
}

func (s *Selector) mandatoryError(err error) error {
	if errors.Is(err, errEstimateOverflow) {
		return &BudgetError{InputBudget: s.inputBudget}
	}
	return err
}

func (s *Selector) messageCost(ctx context.Context, model string, messages []llm.Message) (int, error) {
	total := 0
	for _, m := range messages {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		cost, err := s.estimator.MessageCost(model, m)
		if err != nil {
			return 0, err
		}
		total, err = addCosts(total, cost)
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}
