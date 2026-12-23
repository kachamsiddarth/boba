package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"boba/internal/radar/events"
)

func TestAgentTraceCorrelatesParallelChildrenAndPersistsUsage(t *testing.T) {
	var records []events.TimedTrace
	both := make(chan struct{})
	var arrivals atomic.Int32
	s := dispatchFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		last := req.Messages[len(req.Messages)-1]
		if req.Model == "mom" {
			if last.Role == "user" {
				return spawnReply("private-call-id", `{"tasks":[{"agent_id":"reviewer","task":"private-task","context":"private-reference"},{"agent_id":"reviewer","task":"other-task"},{"agent_id":"reviewer","task":"cancelled-task"}]}`), nil
			}
			return childReply(childText, 200), nil
		}
		// Both child contexts reach the provider before either exits.
		if arrivals.Add(1) == 3 {
			close(both)
		}
		select {
		case <-both:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		if strings.HasPrefix(last.Content, "private-task") {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		if last.Content == "cancelled-task" {
			return nil, context.Canceled
		}
		return childReply(`{"error":{"message":"private-provider-error"}}`, 503), nil
	}, true)
	profile := s.application.children["reviewer"]
	profile.LLM.Timeout = "250ms"
	s.application.children["reviewer"] = profile
	root := t.TempDir()
	t.Setenv("APPDATA", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	s.radarEvents.EventsEnabled, s.radarEvents.AgentTracesEnabled, s.radarEvents.RetentionDays = true, true, 30
	ctx := WithAgentTraceObserver(t.Context(), func(event events.TimedTrace) {
		records = append(records, event)
	})
	if _, err := s.Run(ctx, "private-MOM-prompt"); err != nil {
		t.Fatal(err)
	}
	if len(records) != 14 || records[0].Trace.Stage != "started" {
		t.Fatalf("unexpected trace sequence: %+v", records)
	}
	rootID := records[0].Trace.ExecutionID
	last := records[len(records)-1].Trace
	if last.Stage != "completed" || last.ProviderRequests != 2 || last.ToolAttempts != 1 ||
		last.ChildAdmissions != 3 || last.ChildRequests != 3 || last.ChildToolAttempts != 0 {
		t.Fatalf("incorrect MOM usage: %+v", last)
	}
	children := make(map[int][]string)
	ids := make(map[int]string)
	batch := ""
	for i, row := range records {
		e := row.Trace
		if e.ExecutionID != rootID || (i > 0 && row.At.Before(records[i-1].At)) {
			t.Fatal("trace ordering or root correlation changed")
		}
		if e.Stage == "delegation_requested" {
			batch = e.BatchID
		}
		if e.Role == "child" {
			if e.BatchID != batch || batch == "" || e.ChildExecutionID == "" {
				t.Fatalf("uncorrelated child: %+v", e)
			}
			if id := ids[e.Assignment]; id != "" && id != e.ChildExecutionID {
				t.Fatal("child ID changed between stages")
			}
			ids[e.Assignment] = e.ChildExecutionID
			children[e.Assignment] = append(children[e.Assignment], e.Stage)
		}
	}
	if ids[1] == ids[2] || strings.Join(children[1], ",") != "assignment_admitted,started,deadline_exceeded" ||
		strings.Join(children[2], ",") != "assignment_admitted,started,failed" ||
		strings.Join(children[3], ",") != "assignment_admitted,started,cancelled" ||
		records[len(records)-3].Trace.Stage != "batch_completed" || records[len(records)-2].Trace.Stage != "results_returned" {
		t.Fatalf("incorrect child or batch outcomes: %+v", records)
	}
	path, err := events.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := events.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	page, err := store.Trace(t.Context(), "latest", 0, 100)
	if err != nil || len(page) != len(records) {
		t.Fatalf("persisted trace incomplete: count=%d err=%v", len(page), err)
	}
	childPage, err := store.Trace(t.Context(), ids[1], 0, 100)
	if err != nil || len(childPage) != 3 {
		t.Fatalf("child lookup returned %d: %v", len(childPage), err)
	}
	data, _ := json.Marshal(page)
	for _, forbidden := range []string{"private-task", "private-reference", "private-provider-error", "private-MOM-prompt", "private-call-id", childFixtureKey} {
		if strings.Contains(string(data), forbidden) {
			t.Fatal("trace persisted sensitive payload")
		}
	}
	if regular, err := store.Events(t.Context(), events.Query{Limit: 10}); err != nil || len(regular) != 0 {
		t.Fatalf("agent traces altered the engineering event list: %v %v", regular, err)
	}
}

func TestAgentTraceRetainsTerminalEventAtCapacity(t *testing.T) {
	trace := &traceBuffer{}
	for range 130 {
		trace.emit(events.AgentTrace{Stage: "started"})
	}
	trace.emit(events.AgentTrace{Stage: "completed"})
	end := trace.items[len(trace.items)-1].Trace
	if len(trace.items) != 128 || end.Stage != "completed" || end.OmittedEvents != 3 {
		t.Fatalf("trace lost its terminal event at capacity: %+v", end)
	}
}

func TestAgentTraceCancellationAndSinkFailuresAreIsolated(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	s := dispatchFixture(t, func(r *http.Request) (*http.Response, error) {
		if r.Context().Value(traceObserverKey{}) != nil && cancelled.Err() == nil &&
			strings.Contains(r.URL.Host, "groq") {
			cancel()
		}
		if r.Context().Err() != nil {
			return nil, r.Context().Err()
		}
		return childReply(childText, 200), nil
	}, false)
	var states []string
	observer := WithAgentTraceObserver(cancelled, func(event events.TimedTrace) {
		states = append(states, event.Trace.Stage)
	})
	_, err := s.Run(observer, "cancelled run")
	if err == nil || strings.Join(states, ",") != "started,cancelled" {
		t.Fatalf("unexpected cancellation trace: %v %v", states, err)
	}

	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APPDATA", blocked)
	t.Setenv("XDG_CONFIG_HOME", blocked)
	s.radarEvents.EventsEnabled, s.radarEvents.AgentTracesEnabled, s.radarEvents.RetentionDays = true, true, 30
	count := 0
	brokenObserver := WithAgentTraceObserver(t.Context(), func(events.TimedTrace) {
		count++
		panic("private observer details")
	})
	reply, err := s.Run(brokenObserver, "successful despite trace sink failures")
	if err != nil || reply.Message.Content != "done" || count != 2 {
		t.Fatalf("telemetry changed the run result: %v, notifications=%d", err, count)
	}
	path, _ := events.DefaultPath()
	if _, err := os.Stat(path); err == nil {
		t.Fatal("test trace store was unexpectedly writable")
	}
}
