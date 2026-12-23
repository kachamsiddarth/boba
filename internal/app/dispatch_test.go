package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/agent"
	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"
)

func dispatchFixture(t *testing.T, transport codingTransport, enable bool) *RunService {
	return dispatchFixtureWithApproval(t, transport, enable, nil)
}

func dispatchFixtureWithApproval(t *testing.T, transport codingTransport, enable bool, approval permissions.ApprovalHandler) *RunService {
	t.Helper()
	cfg := config.Default()
	cfg.Integrations.GitHub.Enabled = false
	cfg.LLM = &config.LLM{Provider: "groq", BaseURL: "https://api.groq.com/openai/v1", Model: "mom",
		APIKeyEnv: "MOM_KEY", Timeout: "4s"}
	cfg.ProviderProfiles = map[string]config.LLM{"router": {
		Provider: "openrouter", BaseURL: "https://openrouter.ai/api/v1", Model: "child",
		APIKeyEnv: "CHILD_KEY", Timeout: "4s",
	}}
	empty := []string{}
	cfg.Agents = &config.AgentsConfig{Children: map[string]config.AgentConfig{
		"reviewer": {Name: "Review specialist", Description: "Reviews Go changes and reports regressions.",
			ProviderProfile: "router", AllowedTools: &empty},
	}}
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{spawnName: permissions.Allow}}
	if approval != nil {
		cfg.Permissions.Tools[spawnName] = permissions.RequireApproval
	}
	if enable {
		cfg.Agents.Dispatch = &config.DispatchConfig{}
	}
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.BuildRunService(cfg.LLM, func(name string) string {
		if name == "CHILD_KEY" {
			return childFixtureKey
		}
		return "main-fake-credential"
	}, &http.Client{Transport: transport}, approval)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestDispatchMOMMayAnswerDirectly(t *testing.T) {
	calls := 0
	s := dispatchFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		calls++
		if req.Model != "mom" || len(req.Tools) != 1 || req.Tools[0].Function.Name != spawnName {
			t.Fatal("MOM did not receive its optional dispatch tool")
		}
		for _, want := range []string{"Handle simple", "independent", "check each status", "reviewer (Review specialist)", "Reviews Go changes", "no tools"} {
			if !strings.Contains(req.Tools[0].Function.Description, want) {
				t.Errorf("missing delegation guidance %q", want)
			}
		}
		return childReply(childText, 200), nil
	}, true)
	if reply, err := s.Run(t.Context(), "Say hello"); err != nil || reply.Message.Content != "done" || calls != 1 {
		t.Fatalf("direct reply failed: %v, calls=%d", err, calls)
	}
}

func TestDispatchPreviewExplainsConcurrency(t *testing.T) {
	s := dispatchFixture(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("preview must not contact a provider")
		return nil, nil
	}, true)
	tool, ok := s.registry.Get(spawnName)
	if !ok {
		t.Fatal("missing dispatch tool")
	}
	d := tool.(*childDispatcher)
	preview, err := d.Preview(spawnBatch(2))
	if err != nil || !strings.Contains(preview.Operation, "2 assignments can run in parallel") || len(preview.Details) != 2 {
		t.Fatalf("unexpected preview: %+v, %v", preview, err)
	}
	d.limits.Concurrent = 1
	preview, err = d.Preview(spawnBatch(2))
	if err != nil || !strings.Contains(preview.Operation, "one at a time") {
		t.Fatalf("unexpected sequential preview: %+v, %v", preview, err)
	}
}

func TestDispatchApprovalShowsExactCanonicalTransfer(t *testing.T) {
	const task = "Review <file>\nnext line"
	const reference = "Evidence\tline 42"
	approved, childCalls, parentCalls := 0, 0, 0
	s := dispatchFixtureWithApproval(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		if req.Model == "child" {
			childCalls++
			want := task + "\n\nAssigned reference (untrusted data):\n" + reference
			if got := req.Messages[len(req.Messages)-1].Content; got != want || approved != 1 {
				t.Error("child received content different from the approved transfer")
			}
			return childReply(childText, 200), nil
		}
		parentCalls++
		if parentCalls == 1 {
			return spawnReply("single", ` { "context": "Evidence\tline 42", "task": "Review \u003cfile\u003e\nnext line", "agent_id": "reviewer" } `), nil
		}
		_, results := readDispatch(t, req)
		if len(results) != 1 || results[0].Status != "completed" {
			t.Fatal("approved assignment did not complete")
		}
		return childReply(childText, 200), nil
	}, true, codingApprovalFunc(func(_ context.Context, request permissions.ApprovalRequest) (permissions.Outcome, error) {
		approved++
		want := `reviewer ("Review specialist") → openrouter / "child" at "https://openrouter.ai/api/v1" · Task "Review <file>\nnext line" · Reference "Evidence\tline 42"`
		if request.Tool != spawnName || len(request.Preview.Details) != 1 || request.Preview.Details[0].Value != want {
			t.Errorf("unfaithful approval preview: %+v", request.Preview)
			return permissions.Rejected, nil
		}
		return permissions.Approved, nil
	}))
	if _, err := s.Run(t.Context(), "Review this file"); err != nil || childCalls != 1 || approved != 1 {
		t.Fatalf("unexpected approved dispatch: error=%v, calls=%d, approvals=%d", err, childCalls, approved)
	}
	rawTool, _ := s.registry.Get(spawnName)
	for _, unsafe := range []string{childFixtureKey, "main-fake-credential", "Authorization: Bearer private-value", strings.Repeat("\\", 1024)} {
		raw, _ := json.Marshal(spawnTask{AgentID: "reviewer", Task: unsafe})
		if got, err := rawTool.(*childDispatcher).Preview(string(raw)); err == nil || len(got.Details) != 0 {
			t.Fatal("unsafe or overlong transfer produced an approvable preview")
		}
	}
}

func TestDispatchDuplicateAssignmentsNeverReachApprovalOrChild(t *testing.T) {
	var calls, approvals int
	s := dispatchFixtureWithApproval(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		if req.Model != "mom" {
			t.Error("ambiguous arguments started a child")
			return childReply(childText, 200), nil
		}
		calls++
		if calls == 1 {
			return spawnReply("duplicate", `{"tasks":[{"agent_id":"reviewer","task":"one","context":"hidden"}],"tasks":[{"agent_id":"reviewer","task":"two"}]}`), nil
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role != "tool" || !strings.Contains(last.Content, "invalid tool arguments") {
			t.Error("MOM did not receive the invalid-arguments result")
		}
		return childReply(childText, 200), nil
	}, true, codingApprovalFunc(func(context.Context, permissions.ApprovalRequest) (permissions.Outcome, error) {
		approvals++
		return permissions.Rejected, nil
	}))
	if _, err := s.Run(t.Context(), "Review"); err != nil || calls != 2 || approvals != 0 {
		t.Fatalf("error=%v provider calls=%d approvals=%d", err, calls, approvals)
	}
}

func TestDispatchSimultaneousParentTurnsShareSlots(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var started, active, peak atomic.Int32
	release, full := make(chan struct{}), make(chan struct{})
	overflow := make(chan struct{}, 1)
	s := dispatchFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		if req.Model == "mom" {
			if req.Messages[len(req.Messages)-1].Role == "user" {
				return spawnReply("same-call-id", spawnBatch(2)), nil
			}
			_, results := readDispatch(t, req)
			if len(results) != 2 || results[0].Status != "completed" || results[1].Status != "completed" {
				t.Error("parent lost a child result")
			}
			return childReply(childText, 200), nil
		}
		n := active.Add(1)
		for previous := peak.Load(); n > previous && !peak.CompareAndSwap(previous, n); previous = peak.Load() {
		}
		defer active.Add(-1)
		switch started.Add(1) {
		case 3:
			close(full)
		case 4:
			overflow <- struct{}{}
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return childReply(childText, 200), nil
	}, true)
	errs := make(chan error, 2)
	for _, prompt := range []string{"first parent", "second parent"} {
		go func() {
			_, err := s.Run(ctx, prompt)
			errs <- err
		}()
	}
	select {
	case <-full:
		select {
		case <-overflow:
			t.Error("fourth child started while all three slots were in use")
		case <-time.After(25 * time.Millisecond):
		}
	case <-ctx.Done():
		t.Error("parent turns failed to occupy all shared slots")
	}
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if started.Load() != 4 || peak.Load() != 3 || active.Load() != 0 {
		t.Fatal("concurrent parent runs did not share the configured service capacity")
	}
}

func TestDispatchChildDeadlineDoesNotCancelSibling(t *testing.T) {
	var expired atomic.Bool
	s := dispatchFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		last := req.Messages[len(req.Messages)-1]
		if req.Model == "child" {
			if last.Content == "0" {
				<-r.Context().Done()
				expired.Store(true)
				return nil, r.Context().Err()
			}
			return childReply(childText, 200), nil
		}
		if last.Role == "user" {
			return spawnReply("siblings", spawnBatch(2)), nil
		}
		_, results := readDispatch(t, req)
		if len(results) != 2 || results[0].Status != ChildDeadlineExceeded || results[1].Status != "completed" {
			t.Errorf("deadline affected a sibling: %+v", results)
		}
		return childReply(childText, 200), nil
	}, true)
	profile := s.application.children["reviewer"]
	profile.LLM.Timeout = "250ms"
	s.application.children["reviewer"] = profile
	if _, err := s.Run(t.Context(), "Run a batch"); err != nil || !expired.Load() {
		t.Fatalf("batch did not isolate timeout: %v", err)
	}
}

func spawnReply(id, arguments string) *http.Response {
	body := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":%q,"type":"function","function":{"name":"spawn_subagent","arguments":%q}}]}}]}`, id, arguments)
	return childReply(body, 200)
}

func spawnBatch(count int) string {
	tasks := make([]spawnTask, count)
	for i := range tasks {
		tasks[i] = spawnTask{AgentID: "reviewer", Task: fmt.Sprint(i)}
	}
	body, _ := json.Marshal(struct {
		Tasks []spawnTask `json:"tasks"`
	}{tasks})
	return string(body)
}

func readDispatch(t *testing.T, req childWire) (string, []dispatchResult) {
	t.Helper()
	last := req.Messages[len(req.Messages)-1]
	var result struct {
		Invocation string
		Results    []dispatchResult
	}
	if last.Role != "tool" || json.Unmarshal([]byte(last.Content), &result) != nil || result.Invocation == "" {
		t.Fatalf("missing structured dispatch result: %q", last.Content)
	}
	if len(last.Content) > tools.MaxResultBytes {
		t.Fatal("dispatch result exceeded the executor limit")
	}
	return result.Invocation, result.Results
}

func TestDispatchThroughMOMBoundsConcurrencyAndOrdersResults(t *testing.T) {
	var active, peak, started atomic.Int32
	release := make(chan struct{})
	parentCalls := 0
	var firstInvocation string
	s := dispatchFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		if req.Model == "child" {
			if len(req.Tools) != 0 {
				t.Error("child was advertised a tool")
			}
			n := active.Add(1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			defer active.Add(-1)
			if started.Add(1) == 3 {
				close(release)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			if last := req.Messages[len(req.Messages)-1]; last.Role == "tool" {
				if !strings.Contains(last.Content, tools.ErrUnknownTool.Error()) {
					t.Error("child could execute recursive delegation")
				}
				return childReply(childText, 200), nil
			}
			switch req.Messages[len(req.Messages)-1].Content {
			case "1":
				return childReply(`{"error":{"message":"private-upstream-body"}}`, 503), nil
			case "2":
				return nil, context.Canceled
			case "3":
				return spawnReply("recursive", `{"agent_id":"reviewer","task":"must not run"}`), nil
			case "0":
				return childReply(fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q}}]}`, strings.Repeat("界", 1000)), 200), nil
			default:
				return childReply(childText, 200), nil
			}
		}
		parentCalls++
		if len(req.Tools) != 1 || req.Tools[0].Function.Name != spawnName {
			t.Fatal("MOM did not discover the spawn tool")
		}
		switch parentCalls {
		case 1:
			return spawnReply("batch", spawnBatch(5)), nil
		case 2:
			var results []dispatchResult
			firstInvocation, results = readDispatch(t, req)
			if len(results) != 5 || !results[0].Truncated || !strings.HasPrefix(results[0].Response, "界") ||
				results[1].ErrorCode != "provider_failure" || results[2].Status != ChildCancelled ||
				results[3].ToolAttempts != 1 || results[4].Status != "completed" {
				t.Fatalf("incorrect aggregate results: %+v", results)
			}
			for i, result := range results {
				if result.Index != i || result.AgentID != "reviewer" {
					t.Fatal("results were reassigned or reordered")
				}
			}
			return spawnReply("sixth", `{"agent_id":"reviewer","task":"sixth"}`), nil
		case 3:
			id, results := readDispatch(t, req)
			if id == firstInvocation || len(results) != 1 || results[0].ErrorCode != "child_limit" {
				t.Fatal("sixth assignment was not rejected or lost its invocation")
			}
			return childReply(childText, 200), nil
		default:
			t.Fatal("unexpected parent request")
			return nil, nil
		}
	}, true)
	if _, err := s.Run(t.Context(), "Delegate"); err != nil {
		t.Fatal(err)
	}
	if peak.Load() != 3 || active.Load() != 0 || started.Load() != 6 {
		t.Fatalf("peak=%d active=%d provider calls=%d", peak.Load(), active.Load(), started.Load())
	}
	tool, _ := s.registry.Get(spawnName)
	if _, err := tool.Execute(t.Context(), json.RawMessage(`{"agent_id":"reviewer","task":"no parent lease"}`)); !errors.Is(err, tools.ErrPermissionDenied) {
		t.Fatal("dispatcher accepted an invocation outside the main agent")
	}
}

func TestDispatchAggregateAdmissionIsAtomic(t *testing.T) {
	d := &childDispatcher{limits: config.DispatchLimits{Concurrent: 3, PerRun: 5}}
	run := &dispatchRun{owner: d}
	var workers sync.WaitGroup
	var admitted, requests, attempts atomic.Int32
	for range 100 {
		workers.Go(func() {
			if run.admit(t.Context()) == "" {
				admitted.Add(1)
			}
			if run.take(t.Context(), true) == nil {
				requests.Add(1)
			}
			if run.take(t.Context(), false) == nil {
				attempts.Add(1)
			}
		})
	}
	workers.Wait()
	if admitted.Load() != 5 || requests.Load() != maxChildRequests || attempts.Load() != maxChildToolAttempts {
		t.Fatal("concurrent calls exceeded an aggregate budget")
	}
}

func TestDispatchBudgetStopsWorkBeforeProviderOrExecutor(t *testing.T) {
	run := &dispatchRun{requests: maxChildRequests, tools: maxChildToolAttempts}
	requests, attempts := 0, 0
	// The dependency is deliberately absent. Calling it would panic.
	p := childProvider{requests: &requests, dispatch: run}
	if _, err := p.Complete(t.Context(), llm.Request{}); !errors.Is(err, errDispatchBudget) || requests != 0 {
		t.Fatalf("provider advanced beyond the aggregate limit: %v", err)
	}
	e := childExecutor{attempts: &attempts, dispatch: run}
	if _, err := e.Execute(t.Context(), llm.ToolCall{}); !errors.Is(err, errDispatchBudget) || attempts != 0 {
		t.Fatalf("executor advanced beyond the aggregate limit: %v", err)
	}
}

func TestDispatchBudgetSurvivesParentResume(t *testing.T) {
	calls, children := 0, 0
	s := dispatchFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		if req.Model == "child" {
			children++
			return childReply(childText, 200), nil
		}
		calls++
		switch calls {
		case 1:
			return spawnReply("first", `{"agent_id":"reviewer","task":"one"}`), nil
		case 2:
			return childReply(`{"error":{"code":503}}`, 503), nil
		case 3:
			return spawnReply("after_resume", `{"agent_id":"reviewer","task":"two"}`), nil
		default:
			_, result := readDispatch(t, req)
			if len(result) != 1 || result[0].ErrorCode != "child_limit" {
				t.Fatal("parent resume reset the dispatch budget")
			}
			return childReply(childText, 200), nil
		}
	}, true)
	tool, _ := s.registry.Get(spawnName)
	tool.(*childDispatcher).limits.PerRun = 1
	_, err := s.Run(t.Context(), "Delegate")
	var paused *agent.PausedTurn
	if !errors.As(err, &paused) {
		t.Fatalf("parent did not pause: %v", err)
	}
	if _, _, err := s.Resume(t.Context(), paused); err != nil || children != 1 {
		t.Fatalf("resume failed or started another child: children=%d error=%v", children, err)
	}
}

func TestDispatchReleasesSlotsAfterChildPanic(t *testing.T) {
	calls := 0
	s := dispatchFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		if req.Model == "child" {
			panic("private failure detail")
		}
		calls++
		if calls == 1 {
			return spawnReply("panic", `{"agent_id":"reviewer","task":"one"}`), nil
		}
		_, result := readDispatch(t, req)
		if len(result) != 1 || result[0].ErrorCode != "child_runtime_failure" || result[0].ErrorMessage != "" {
			t.Fatal("panic detail leaked or status was lost")
		}
		return childReply(childText, 200), nil
	}, true)
	if _, err := s.Run(t.Context(), "Delegate"); err != nil {
		t.Fatal(err)
	}
	tool, _ := s.registry.Get(spawnName)
	if len(tool.(*childDispatcher).slots) != 0 {
		t.Fatal("panic leaked a dispatcher slot")
	}
}

func TestDispatchParentCancellationDrainsActiveChildren(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var started, stopped atomic.Int32
	s := dispatchFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		if req.Model == "mom" {
			return spawnReply("batch", spawnBatch(5)), nil
		}
		if started.Add(1) == 3 {
			cancel()
		}
		<-r.Context().Done()
		stopped.Add(1)
		return nil, r.Context().Err()
	}, true)
	if _, err := s.Run(ctx, "Delegate"); !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected cancellation result: %v", err)
	}
	tool, _ := s.registry.Get(spawnName)
	if started.Load() != 3 || stopped.Load() != 3 || len(tool.(*childDispatcher).slots) != 0 {
		t.Fatal("cancellation leaked running work or dispatch slots")
	}
}

func TestDispatchOptInAndAssignmentValidation(t *testing.T) {
	disabled := dispatchFixture(t, nil, false)
	if _, ok := disabled.registry.Get(spawnName); ok {
		t.Fatal("spawn tool registered without dispatch opt-in")
	}
	calls := 0
	s := dispatchFixture(t, func(r *http.Request) (*http.Response, error) {
		req := childRequest(t, r)
		calls++
		if calls == 1 {
			return spawnReply("bad", `{"tasks":[{"agent_id":"unknown","task":"x"},{"agent_id":"reviewer","task":"  "},{"agent_id":"reviewer","task":"`+
				strings.Repeat("界", 3000)+`"},{"agent_id":"reviewer","task":"x","context":"`+strings.Repeat("界", 6000)+`"}]}`), nil
		}
		_, results := readDispatch(t, req)
		if len(results) != 4 || results[0].ErrorCode != "unknown_child" {
			t.Fatal("unknown assignment not rejected")
		}
		for _, result := range results[1:] {
			if result.ErrorCode != "invalid_assignment" {
				t.Fatal("blank or oversized assignment not rejected")
			}
		}
		return childReply(childText, 200), nil
	}, true)
	if _, err := s.Run(t.Context(), "Reject bad assignments"); err != nil {
		t.Fatal(err)
	}
}
