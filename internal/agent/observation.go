package agent

import (
	"context"
	"time"
)

// RunObservation is a runtime-only notification. Err and ToolState must not
// be stored or rendered directly by consumers.
type RunObservation struct {
	RunID                                string
	Started, Resumed                     bool
	Requests, RequestLimit, ToolAttempts int
	Duration                             time.Duration
	Err                                  error
	ToolState                            any
}

type runObserverKey struct{}
type executionIDKey struct{}

func WithRunObserver(ctx context.Context, observe func(RunObservation)) context.Context {
	return context.WithValue(ctx, runObserverKey{}, observe)
}

// WithExecutionID associates a preassigned correlation ID with a new run.
func WithExecutionID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, executionIDKey{}, id)
}

func notifyRun(ctx context.Context, event RunObservation) {
	if observe, _ := ctx.Value(runObserverKey{}).(func(RunObservation)); observe != nil {
		defer func() { _ = recover() }()
		observe(event)
	}
}
