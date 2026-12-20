package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"boba/internal/agent"
	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/radar/events"
)

func agentCaptureFixture(t *testing.T) (config.Config, string) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go unavailable")
	}
	data := t.TempDir()
	t.Setenv("APPDATA", data)
	t.Setenv("XDG_CONFIG_HOME", data)
	root := t.TempDir()
	for name, text := range map[string]string{
		"go.mod":  "module example.test/capture\n\ngo 1.22\n",
		"code.go": "package fixture\nconst answer = undefinedFixtureSymbol\nconst rejected = gsk_exampleSecret123\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.Integrations.GitHub.Enabled = false
	cfg.Workspace = config.Workspace{Root: root, Filesystem: config.Category{Enabled: true}}
	cfg.Radar = config.Radar{EventsEnabled: true, ExecutionCollector: true, RepositoryRoots: []string{root}, PollInterval: "5s", RetentionDays: 30}
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{
		"run_build": permissions.Allow, "run_tests": permissions.Allow, "run_command": permissions.Allow,
	}}
	return cfg, root
}

func captureToolCall(id, name, arguments string) llm.Response {
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: id, Name: name, Arguments: json.RawMessage(arguments)},
	}}}
}

type capsuleAwareProcessResult struct {
	Status, Stdout, Stderr string
	ExitCode               *int   `json:"exit_code"`
	CapsuleID              string `json:"radar_capsule_id"`
}

func captureResult(t *testing.T, req llm.Request) capsuleAwareProcessResult {
	t.Helper()
	var result capsuleAwareProcessResult
	message := req.Messages[len(req.Messages)-1]
	if message.Role != llm.RoleTool || json.Unmarshal([]byte(message.Content), &result) != nil {
		t.Fatalf("expected a real process result, got %q", message.Content)
	}
	return result
}

func TestAgentBuildCaptureSurvivesResumeAndMatchesPresetRecovery(t *testing.T) {
	cfg, root := agentCaptureFixture(t)
	a, err := New(cfg, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	const originalID = "private-provider-call-id"
	var failed capsuleAwareProcessResult
	requests, approvals := 0, 0
	provider := fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		requests++
		switch requests {
		case 1, 3:
			return captureToolCall(originalID, "run_build", `{}`), nil
		case 2:
			failed = captureResult(t, req)
			if failed.Status != "failed" || failed.ExitCode == nil || *failed.ExitCode <= 0 ||
				!strings.Contains(failed.Stderr, "undefinedFixtureSymbol") || failed.CapsuleID == "" {
				t.Fatalf("failure result or capsule receipt lost: %+v", failed)
			}
			return llm.Response{}, llm.ErrUnavailable
		case 4:
			if attempts := len(req.Messages[len(req.Messages)-2].ToolCalls); attempts != 1 || captureResult(t, req).CapsuleID != failed.CapsuleID {
				t.Fatal("resume lost the original execution evidence")
			}
			if err := os.WriteFile(filepath.Join(root, "code.go"), []byte("package fixture\nconst answer = 42\n"), 0600); err != nil {
				t.Fatal(err)
			}
			return captureToolCall("recovery-call", "run_command", `{"command":"go_build"}`), nil
		case 5:
			if result := captureResult(t, req); result.Status != "passed" || result.CapsuleID != "" || result.ExitCode == nil || *result.ExitCode != 0 {
				t.Fatalf("incorrect recovery tool result: %+v", result)
			}
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "Build passed."}}, nil
		default:
			t.Fatal("unexpected provider request")
			return llm.Response{}, nil
		}
	})
	service, err := a.newWorkspaceRunService(provider, "fake", codingApprovalFunc(func(context.Context, permissions.ApprovalRequest) (permissions.Outcome, error) {
		approvals++
		return permissions.Approved, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx := t.Context()
	_, _, err = service.Continue(ctx, nil, "Build the fixture.")
	var paused *agent.PausedTurn
	if !errors.As(err, &paused) {
		t.Fatalf("expected paused turn, got %v", err)
	}
	path, err := events.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := events.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if capsule, err := store.Capsule(ctx, failed.CapsuleID); err != nil || capsule.Status != events.CapsuleOpen {
		t.Fatalf("failure was not persisted before resuming: %+v %v", capsule, err)
	}
	origin, err := store.OriginalCapsuleExecution(ctx, failed.CapsuleID)
	if err != nil || origin.Executable == "" || origin.WorkingDirectory != "." || origin.ExitCode == nil ||
		*origin.ExitCode != *failed.ExitCode || !origin.FinishedAt.After(origin.StartedAt) {
		t.Fatalf("original build provenance: %+v %v", origin, err)
	}
	stderr, err := store.CapsuleOutput(ctx, failed.CapsuleID, origin.OperationID, "stderr")
	if err != nil || !stderr.Redacted || !bytes.Contains(stderr.Content, []byte("undefinedFixtureSymbol")) ||
		bytes.Contains(stderr.Content, []byte("gsk_exampleSecret123")) {
		t.Fatalf("stderr evidence was lost or unscreened: %v", err)
	}
	stdout, err := store.CapsuleOutput(ctx, failed.CapsuleID, origin.OperationID, "stdout")
	if err != nil || bytes.Contains(stdout.Content, []byte("undefinedFixtureSymbol")) {
		t.Fatalf("stdout included the stderr evidence: %v", err)
	}
	reply, _, err := service.Resume(ctx, paused)
	if err != nil || reply.Message.Content != "Build passed." || approvals != 2 || requests != 5 {
		t.Fatalf("resume: approvals=%d requests=%d err=%v", approvals, requests, err)
	}
	rows, err := store.Events(ctx, events.Query{Limit: 20})
	if err != nil || len(rows) != 4 || rows[0].Kind != "BUILD_PASSED" || rows[2].Kind != "BUILD_FAILED" {
		t.Fatalf("build replay or missing events: %+v %v", rows, err)
	}
	capsules, err := store.Capsules(ctx, events.CapsuleQuery{Limit: 10})
	if err != nil || len(capsules) != 1 || capsules[0].Status != events.CapsuleOpen || capsules[0].ID != failed.CapsuleID {
		t.Fatalf("capsules: %+v %v", capsules, err)
	}
	evidence, err := store.CapsuleExecutions(ctx, failed.CapsuleID, 0, 10)
	if err != nil || len(evidence) != 2 || !evidence[0].RecoveryCandidate || evidence[1].OperationID != rows[2].Data.Operation {
		t.Fatalf("build recovery evidence: %+v %v", evidence, err)
	}
	var passed, original struct {
		Agent events.AgentExecution `json:"agent"`
	}
	if json.Unmarshal(evidence[0].Provenance, &passed) != nil || json.Unmarshal(evidence[1].Provenance, &original) != nil ||
		passed.Agent.RunID == "" || passed.Agent.RunID != original.Agent.RunID || passed.Agent.Tool != "run_command" || original.Agent.Tool != "run_build" ||
		passed.Agent.CallFingerprint == original.Agent.CallFingerprint || bytes.Contains(evidence[1].Provenance, []byte(originalID)) {
		t.Fatalf("agent correlation was lost on resume: %+v, %+v", passed.Agent, original.Agent)
	}
	for i, row := range rows {
		want := passed.Agent
		if i >= 2 {
			want = original.Agent
		}
		if row.Data.Agent == nil || *row.Data.Agent != want {
			t.Fatalf("event correlation differed from capsule evidence: %+v", row.Data)
		}
	}
}

func TestAgentCaptureStoreFailurePreservesProcessResult(t *testing.T) {
	cfg, _ := agentCaptureFixture(t)
	path, err := events.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a database"), 0600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	a, err := New(cfg, &logs)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	service, err := a.newWorkspaceRunService(fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		calls++
		if calls == 1 {
			return captureToolCall("build", "run_build", `{}`), nil
		}
		out := captureResult(t, req)
		if out.Status != "failed" || out.ExitCode == nil || *out.ExitCode <= 0 || !strings.Contains(out.Stderr, "undefinedFixtureSymbol") || out.CapsuleID != "" {
			t.Fatalf("Radar storage failure changed the process result: %+v", out)
		}
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "Build failed."}}, nil
	}), "fake", codingApprovalFunc(func(context.Context, permissions.ApprovalRequest) (permissions.Outcome, error) {
		return permissions.Approved, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if _, err := service.Run(t.Context(), "Build the fixture."); err != nil || calls != 2 || !strings.Contains(logs.String(), "Radar could not open the execution store") {
		t.Fatalf("missing result or warning: calls=%d err=%v logs=%q", calls, err, logs.String())
	}
}

func TestAgentCaptureRequiresValidatedAndApprovedExecution(t *testing.T) {
	cfg, _ := agentCaptureFixture(t)
	cfg.Permissions.Tools["run_command"] = permissions.Deny
	a, err := New(cfg, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		name, args, reason string
	}{
		{"run_tests", `{"target":"./../outside"}`, "approval unavailable"},
		{"run_build", `{}`, "approval was not granted"},
		{"run_command", `{"command":"go_build"}`, "policy denies"},
	}
	requests, approvals := 0, 0
	service, err := a.newWorkspaceRunService(fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		step := requests
		requests++
		if step > 0 && !strings.Contains(req.Messages[len(req.Messages)-1].Content, steps[step-1].reason) {
			t.Fatalf("unexpected result for step %d: %+v", step-1, req.Messages[len(req.Messages)-1])
		}
		if step == len(steps) {
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "No command ran."}}, nil
		}
		call := steps[step]
		return captureToolCall(call.name, call.name, call.args), nil
	}), "fake", codingApprovalFunc(func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
		approvals++
		if req.Tool != "run_build" {
			t.Fatalf("unexpected approval for %s", req.Tool)
		}
		return permissions.Rejected, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if _, err := service.Run(t.Context(), "Verify the fixture."); err != nil || approvals != 1 || requests != 4 {
		t.Fatalf("execution gates: approvals=%d requests=%d err=%v", approvals, requests, err)
	}
	path, err := events.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unexecuted call opened the Radar database: %v", err)
	}
}
