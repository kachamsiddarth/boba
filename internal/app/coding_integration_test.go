package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
)

type codingApprovalFunc func(context.Context, permissions.ApprovalRequest) (permissions.Outcome, error)

func (f codingApprovalFunc) RequestApproval(ctx context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
	return f(ctx, req)
}

func TestCodingAgentCreatesTestsEditsAndReruns(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go unavailable")
	}
	root := t.TempDir()
	for name, data := range map[string]string{
		"go.mod":         "module example.test/coding\n\ngo 1.22\n",
		"answer_test.go": "package coding\nimport \"testing\"\nfunc TestAnswer(t *testing.T) { if answer() != 42 { t.Fatalf(\"got %d, want 42\",answer()) } }\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.Integrations.GitHub.Enabled = false
	cfg.Workspace = config.Workspace{Root: root, Filesystem: config.Category{Enabled: true}}
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{
		"write_file": permissions.Allow, "edit_file": permissions.Allow, "run_tests": permissions.Allow,
		"run_build": permissions.RequireApproval, "read_file": permissions.Allow, "run_command": permissions.Deny,
	}}
	application, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	steps := []struct{ name, args, confirmation string }{
		{"write_file", `{"path":"answer.go","content":"package coding\nfunc answer() int { return 41 }\n"}`, ""},
		{"read_file", `{"path":"answer.go"}`, `"status":"ok"`},
		{"run_tests", `{}`, "return 41"},
		{"edit_file", `{"path":"answer.go","old_text":"return 41","new_text":"return 42"}`, "got 41, want 42"},
		{"run_tests", `{}`, `"status":"ok"`},
		{"run_build", `{}`, `"status":"passed"`},
	}
	current, approved := 0, 0
	fake := fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		for _, def := range req.Tools {
			if def.Name == "run_command" {
				t.Error("denied preset runner was advertised")
			}
		}
		if current == len(steps) {
			if !strings.Contains(req.Messages[len(req.Messages)-1].Content, `"status":"passed"`) {
				t.Fatal("build success did not reach model")
			}
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "Created the file, fixed the failing test, and verified the build."}}, nil
		}
		step := steps[current]
		if step.confirmation != "" && !strings.Contains(req.Messages[len(req.Messages)-1].Content, step.confirmation) {
			t.Fatalf("step %d received %q, want %q", current, req.Messages[len(req.Messages)-1].Content, step.confirmation)
		}
		current++
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
			ID: fmt.Sprintf("call_%d", current), Name: step.name, Arguments: json.RawMessage(step.args),
		}}}}, nil
	})
	service, err := application.newWorkspaceRunService(fake, "fake", codingApprovalFunc(func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
		approved++
		if req.Preview.Operation == "" {
			t.Fatal("missing trusted approval preview")
		}
		return permissions.Approved, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	response, err := service.Run(t.Context(), "Create answer.go, run the tests, and correct any failures.")
	if err != nil || current != len(steps) || approved != 4 || !strings.Contains(response.Message.Content, "verified the build") {
		t.Fatalf("completed steps=%d approvals=%d response=%+v err=%v", current, approved, response, err)
	}
}

func TestCodingToolsDefaultDenyAndApprovalRejection(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "note.txt")
	if err := os.WriteFile(file, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Integrations.GitHub.Enabled = false
	cfg.Workspace = config.Workspace{Root: root, Filesystem: config.Category{Enabled: true}}
	for _, explicit := range []bool{false, true} {
		if explicit {
			cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{"edit_file": permissions.Allow}}
		}
		a, err := New(cfg, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		calls, approval := 0, 0
		service, err := a.newWorkspaceRunService(fakeProvider(func(_ context.Context, r llm.Request) (llm.Response, error) {
			calls++
			if calls == 1 {
				advertised := false
				for _, def := range r.Tools {
					if def.Name == "edit_file" {
						advertised = true
					}
				}
				if advertised != explicit {
					t.Fatalf("advertisement=%t explicit=%t", advertised, explicit)
				}
				return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
					ID: "attempt", Name: "edit_file", Arguments: json.RawMessage(`{"path":"note.txt","old_text":"original","new_text":"changed"}`),
				}}}}, nil
			}
			want := "policy denies"
			if explicit {
				want = "approval was not granted"
			}
			if !strings.Contains(r.Messages[len(r.Messages)-1].Content, want) {
				t.Fatalf("unexpected permission feedback: %+v", r.Messages)
			}
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "No edit performed."}}, nil
		}), "fake", codingApprovalFunc(func(_ context.Context, r permissions.ApprovalRequest) (permissions.Outcome, error) {
			approval++
			if r.Tool != "edit_file" || !strings.Contains(fmt.Sprint(r.Preview.Details), "note.txt") {
				t.Fatalf("preview: %+v", r)
			}
			return permissions.Rejected, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		_, err = service.Run(t.Context(), "Edit the file")
		_ = service.Close()
		if err != nil || (explicit && approval != 1) || (!explicit && approval != 0) {
			t.Fatalf("approval=%d, err=%v", approval, err)
		}
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
		t.Fatalf("denied request modified file: %q, %v", data, err)
	}
}

func TestScopedGoTestFailsClosedBeforeExecution(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	configHome := t.TempDir()
	t.Setenv("APPDATA", configHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	cfg := config.Default()
	cfg.Integrations.GitHub.Enabled = false
	cfg.Workspace = config.Workspace{Root: root, Filesystem: config.Category{Enabled: true}}
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{"run_tests": permissions.Allow}}
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct{ raw, feedback string }{
		{`{"target":"./pkg/../../other"}`, "tool approval unavailable"},
		{`{"target":"./missing"}`, "tool approval unavailable"},
		{`{"target":"./pkg/..."}`, "approval was not granted"},
	}
	requests, approvals := 0, 0
	service, err := a.newWorkspaceRunService(fakeProvider(func(_ context.Context, r llm.Request) (llm.Response, error) {
		step := requests
		requests++
		if step > 0 && !strings.Contains(r.Messages[len(r.Messages)-1].Content, tests[step-1].feedback) {
			t.Fatalf("unexpected tool result after test scope %d", step-1)
		}
		if step == len(tests) {
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "No command executed."}}, nil
		}
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: fmt.Sprint(step), Name: "run_tests", Arguments: json.RawMessage(tests[step].raw)},
		}}}, nil
	}), "fake", codingApprovalFunc(func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
		approvals++
		if req.Tool != "run_tests" || !strings.Contains(fmt.Sprint(req.Preview.Details), "go test ./pkg/...") {
			t.Fatal("unexpected approval preview")
		}
		return permissions.Rejected, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if _, err := service.Run(t.Context(), "Test the package."); err != nil || approvals != 1 || requests != len(tests)+1 {
		t.Fatalf("provider requests=%d approvals=%d err=%v", requests, approvals, err)
	}
}
