// Package contextusage measures provider requests and exposes aggregate counts.
package contextusage

import (
	"context"
	"math"

	"boba/internal/contextwindow"
	"boba/internal/llm"
)

type Breakdown struct {
	System, History, ToolDefinitions, ToolResults, Current, Other int
}

type Stage uint8

const (
	Assembled Stage = iota
	Completed
	Failed
)

type Snapshot struct {
	Breakdown    Breakdown
	HasBreakdown bool
	Estimated    int
	Exact        int
	HasExact     bool
	Reported     int
	Stage        Stage
}

func (s Snapshot) Total() (int, string, bool) {
	switch {
	case s.Reported > 0:
		return s.Reported, "Actual · provider reported", true
	case s.HasExact:
		return s.Exact, "Actual · compatible tokenizer", true
	case s.HasBreakdown:
		return s.Estimated, "Estimated", true
	default:
		return 0, "Unavailable", false
	}
}

// PromptTokenizer counts a whole request with the model's tokenizer and
// matching prompt framing. It returns false for unsupported models.
type PromptTokenizer interface {
	CountPrompt(context.Context, llm.Request) (int, bool)
}

type observerKey struct{}

// WithObserver delivers counts only, in provider call order.
func WithObserver(ctx context.Context, publish func(Snapshot)) context.Context {
	return context.WithValue(ctx, observerKey{}, publish)
}

// Observe wraps the provider boundary without changing request construction.
func Observe(provider llm.Provider) llm.Provider { return observed{provider} }

type observed struct{ provider llm.Provider }

func (o observed) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	publish, _ := ctx.Value(observerKey{}).(func(Snapshot))
	if publish == nil || ctx.Err() != nil {
		return o.provider.Complete(ctx, req)
	}
	snapshot := estimate(ctx, req, contextwindow.ByteEstimator{})
	if tokenizer, ok := o.provider.(PromptTokenizer); ok && ctx.Err() == nil {
		snapshot.Exact, snapshot.HasExact = tokenizer.CountPrompt(ctx, req)
		snapshot.HasExact = snapshot.HasExact && snapshot.Exact >= 0
	}
	if ctx.Err() == nil {
		publish(snapshot)
	}
	response, err := o.provider.Complete(ctx, req)
	snapshot.Stage = Failed
	if err == nil && ctx.Err() == nil {
		snapshot.Stage = Completed
		snapshot.Reported = response.Usage.PromptTokens
	}
	publish(snapshot)
	return response, err
}

func estimate(ctx context.Context, req llm.Request, estimator contextwindow.TokenEstimator) Snapshot {
	baseline, err := estimator.RequestCost(req.Model, nil)
	if err != nil || baseline < 0 {
		return Snapshot{}
	}
	overhead, err := estimator.RequestCost(req.Model, req.Tools)
	if err != nil || overhead < baseline {
		return Snapshot{}
	}
	snapshot := Snapshot{Breakdown: Breakdown{Other: baseline, ToolDefinitions: overhead - baseline}, Estimated: overhead}
	current := len(req.Messages)
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == llm.RoleUser {
			current = i
			break
		}
	}
	for i, message := range req.Messages {
		if ctx.Err() != nil {
			return Snapshot{}
		}
		cost, err := estimator.MessageCost(req.Model, message)
		if err != nil || cost < 0 || cost > math.MaxInt-snapshot.Estimated {
			return Snapshot{}
		}
		snapshot.Estimated += cost
		switch message.Role {
		case llm.RoleSystem:
			snapshot.Breakdown.System += cost
		case llm.RoleTool:
			snapshot.Breakdown.ToolResults += cost
		case llm.RoleUser, llm.RoleAssistant:
			if i >= current {
				snapshot.Breakdown.Current += cost
			} else {
				snapshot.Breakdown.History += cost
			}
		default:
			snapshot.Breakdown.Other += cost
		}
	}
	snapshot.HasBreakdown = true
	return snapshot
}

// Utilization is unknown until a positive model context limit is configured.
func Utilization(used, limit int) (percent float64, remaining int, status string) {
	if limit <= 0 {
		return 0, 0, "Unknown"
	}
	percent = 100 * float64(max(0, used)) / float64(limit)
	remaining = max(0, limit-max(0, used))
	switch {
	case percent >= 95:
		status = "Critical"
	case percent >= 85:
		status = "High"
	case percent >= 70:
		status = "Moderate"
	default:
		status = "Healthy"
	}
	return
}
