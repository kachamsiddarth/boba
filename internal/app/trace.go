package app

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"boba/internal/agent"
	"boba/internal/llm"
	"boba/internal/mcpclient"
	"boba/internal/radar/events"
)

type traceObserverKey struct{}
type traceBufferKey struct{}
type mcpActorKey struct{}

// WithAgentTraceObserver delivers metadata in emission order. The observer
// must return promptly and may discard events under presentation backpressure.
func WithAgentTraceObserver(ctx context.Context, observe func(events.TimedTrace)) context.Context {
	return context.WithValue(ctx, traceObserverKey{}, observe)
}

type traceBuffer struct {
	mu      sync.Mutex
	items   []events.TimedTrace
	observe func(events.TimedTrace)
	omitted int
}

func (t *traceBuffer) emit(event events.AgentTrace) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	item := events.TimedTrace{At: time.Now().UTC(), Trace: event}
	if len(t.items) < 128 {
		t.items = append(t.items, item)
	} else {
		t.omitted++
		item.Trace.OmittedEvents = t.omitted
		// Keep the latest event so a noisy run retains its terminal outcome.
		t.items[len(t.items)-1] = item
	}
	if t.observe != nil {
		defer func() { _ = recover() }()
		t.observe(item)
	}
}

func traceFrom(ctx context.Context) *traceBuffer {
	trace, _ := ctx.Value(traceBufferKey{}).(*traceBuffer)
	return trace
}

func (s *RunService) traceContext(ctx context.Context) (context.Context, func()) {
	observe, _ := ctx.Value(traceObserverKey{}).(func(events.TimedTrace))
	if observe == nil && !s.radarEvents.AgentTracesEnabled {
		return ctx, func() {}
	}
	trace := &traceBuffer{observe: observe}
	activity := s.mcp.DrainActivity()
	if len(activity) != 0 {
		lifecycle := rand.Text()
		for _, item := range activity {
			trace.emit(events.AgentTrace{ExecutionID: lifecycle, AgentID: "orchestrator", Role: "mom", Stage: "mcp_" + item.Stage, MCPServer: item.Server})
		}
	}
	ctx = context.WithValue(ctx, traceBufferKey{}, trace)
	ctx = agent.WithRunObserver(ctx, trace.mom)
	if s.mcp != nil {
		ctx = mcpclient.WithObserver(ctx, func(ctx context.Context, server, tool, stage string, elapsed time.Duration) {
			invocation, ok := agent.ToolInvocationFromContext(ctx)
			if !ok {
				return
			}
			actor, role := "orchestrator", "mom"
			if id, ok := ctx.Value(mcpActorKey{}).(string); ok {
				actor, role = id, "child"
			}
			trace.emit(events.AgentTrace{ExecutionID: invocation.RunID, AgentID: actor, Role: role, Stage: stage,
				MCPServer: server, MCPTool: tool, ElapsedMS: elapsed.Milliseconds()})
		})
	}
	return ctx, func() {
		if !s.radarEvents.AgentTracesEnabled || len(trace.items) == 0 {
			return
		}
		// A terminal event is still useful after the caller cancels.
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
		defer cancel()
		repo := ""
		if s.application != nil && s.application.root != nil {
			if match, ok := events.MatchRepository(s.radarEvents, s.application.root.Path()); ok {
				repo = match.ID
			}
		}
		if err := s.saveAgentTrace(save, repo, trace.items); err != nil && s.application != nil {
			s.application.logger.Warn("Radar agent trace could not be persisted")
		}
	}
}

func (s *RunService) saveAgentTrace(ctx context.Context, repo string, items []events.TimedTrace) error {
	path, err := events.DefaultPath()
	if err != nil {
		return err
	}
	store, err := events.Open(ctx, path)
	if err != nil {
		return err
	}
	defer store.Close()
	return store.AppendTrace(ctx, repo, rand.Text(), items, time.Duration(s.radarEvents.RetentionDays)*24*time.Hour)
}

func (t *traceBuffer) mom(run agent.RunObservation) {
	stage := traceOutcome(run.Err)
	if run.Started {
		stage = "started"
		if run.Resumed {
			stage = "resumed"
		}
	}
	event := events.AgentTrace{ExecutionID: run.RunID, AgentID: "orchestrator", Role: "mom", Stage: stage,
		ProviderRequests: run.Requests, ProviderLimit: run.RequestLimit, ToolAttempts: run.ToolAttempts,
		ToolLimit: agent.MaxToolCalls, ElapsedMS: run.Duration.Milliseconds()}
	if dispatch, _ := run.ToolState.(*dispatchRun); dispatch != nil {
		dispatch.traceUsage(&event)
	}
	t.emit(event)
}

func traceOutcome(err error) string {
	switch {
	case err == nil:
		return "completed"
	case errors.Is(err, context.Canceled), errors.Is(err, llm.ErrCanceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, llm.ErrTimeout):
		return "deadline_exceeded"
	default:
		var paused *agent.PausedTurn
		if errors.As(err, &paused) && paused.CanResume() {
			return "paused"
		}
		return "failed"
	}
}

func (r *dispatchRun) traceUsage(event *events.AgentTrace) {
	r.mu.Lock()
	defer r.mu.Unlock()
	event.ChildAdmissions, event.ChildLimit = r.admitted, r.owner.limits.PerRun
	event.ChildRequests, event.ChildRequestLimit = r.requests, maxChildRequests
	event.ChildToolAttempts, event.ChildToolLimit = r.tools, maxChildToolAttempts
}
