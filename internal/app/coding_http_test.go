package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/agent"
	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/radar/events"
)

type codingHTTPMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func TestConfiguredCodingWorkflowOverHTTP(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go toolchain unavailable")
	}
	root := t.TempDir()
	dataDir := t.TempDir()
	t.Setenv("APPDATA", dataDir)
	t.Setenv("XDG_CONFIG_HOME", dataDir)
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/calc\n\ngo 1.22\n"), 0600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(root, "unrelated")
	if err := os.Mkdir(unrelated, 0700); err != nil {
		t.Fatal(err)
	}
	const unrelatedTest = "package unrelated\nimport \"testing\"\nfunc TestUnrelated(t *testing.T) { t.Fatal(\"unrelated failure\") }\n"
	if err := os.WriteFile(filepath.Join(unrelated, "unrelated_test.go"), []byte(unrelatedTest), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("../../configs/boba.yaml", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Workspace.Root, cfg.Workspace.Git.Enabled = root, false
	cfg.Integrations.GitHub.Enabled = false
	cfg.Radar = config.Radar{EventsEnabled: true, ExecutionCollector: true, RepositoryRoots: []string{root}, PollInterval: "5s", RetentionDays: 30}
	cfg.LLM = &config.LLM{Provider: "openai-compatible", Model: "openai/gpt-oss-120b", APIKeyEnv: "BOBA_CODING_TEST_KEY", Timeout: "15s"}
	steps := []struct{ name, args, want string }{
		{"list_directory", `{"path":"."}`, ""},
		{"create_directory", `{"path":"pkg"}`, "go.mod"},
		{"create_directory", `{"path":"pkg/calc"}`, `"status":"ok"`},
		{"write_file", `{"path":"pkg/calc/calculator.go","content":"package calc\nfunc Add(a,b int) int { return a+b }\nfunc Subtract(a,b int) int { return a+b }\n"}`, `"status":"ok"`},
		{"write_file", `{"path":"pkg/calc/calculator_test.go","content":"package calc\nimport \"testing\"\nfunc TestArithmetic(t *testing.T) { if Add(4,2)!=6 { t.Fatal(\"wrong sum\") }; if x:=Subtract(4,2); x!=2 { t.Fatalf(\"subtract got %d, want 2\",x) } }\n"}`, `"status":"ok"`},
		{"run_tests", `{"target":"./pkg/calc/..."}`, `"status":"ok"`},
		{"read_file", `{"path":"pkg/calc/calculator.go"}`, "subtract got 6, want 2"},
		{"edit_file", `{"path":"pkg/calc/calculator.go","old_text":"Subtract(a,b int) int { return a+b }","new_text":"Subtract(a,b int) int { return a-b }"}`, "return a+b"},
		{"read_file", `{"path":"pkg/calc/calculator.go"}`, `"status":"ok"`},
		{"run_tests", `{"target":"./pkg/calc/..."}`, "return a-b"},
		{"run_build", `{}`, `"status":"passed"`},
		{"", "", "\"status\":\"passed\""},
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step := int(requests.Add(1)) - 1
		var request struct {
			Model      string
			ToolChoice string              `json:"tool_choice"`
			Messages   []codingHTTPMessage `json:"messages"`
			Tools      []struct {
				Type     string `json:"type"`
				Function struct {
					Name       string          `json:"name"`
					Parameters json.RawMessage `json:"parameters"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || step >= len(steps) {
			t.Errorf("invalid or unexpected HTTP request %d: %v", step, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/chat/completions" || request.Model != "openai/gpt-oss-120b" || request.ToolChoice != "auto" ||
			r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("unexpected configured provider request")
		}
		advertised := map[string]bool{}
		for _, tool := range request.Tools {
			if tool.Type == "function" && json.Valid(tool.Function.Parameters) {
				advertised[tool.Function.Name] = true
			}
		}
		for _, name := range []string{"list_directory", "read_file", "file_info", "search_files", "write_file", "edit_file", "create_directory", "run_tests", "run_build", "run_command"} {
			if !advertised[name] {
				t.Errorf("request %d omitted %s", step, name)
			}
		}
		if len(request.Messages) != 2+2*step || request.Messages[0].Role != "system" ||
			!strings.Contains(request.Messages[0].Content, "actual workspace") || request.Messages[1].Role != "user" {
			t.Errorf("request %d lost conversation or tool results: %d messages", step, len(request.Messages))
		} else {
			for i := range step {
				assistant, result := request.Messages[2+2*i], request.Messages[3+2*i]
				id := fmt.Sprintf("call_%d", i+1)
				if assistant.Role != "assistant" || len(assistant.ToolCalls) != 1 ||
					assistant.ToolCalls[0].ID != id || assistant.ToolCalls[0].Function.Name != steps[i].name ||
					assistant.ToolCalls[0].Function.Arguments != steps[i].args || assistant.Content != "Working on the requested task." || result.Role != "tool" ||
					result.ToolCallID != id || strings.Contains(result.Content, "unrelated failure") ||
					(i+1 < len(steps) && !strings.Contains(result.Content, steps[i+1].want)) {
					t.Errorf("request %d mishandled call/result %s", step, id)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if steps[step].name == "" {
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Wrote the calculator and tests, fixed subtraction, and verified the tests and build."},"finish_reason":"stop"}]}`)
			return
		}
		args, _ := json.Marshal(steps[step].args)
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"Working on the requested task.","tool_calls":[{"id":"call_%d","type":"function","function":{"name":%q,"arguments":%s}}]},"finish_reason":"tool_calls"}]}`,
			step+1, steps[step].name, args)
	}))
	defer server.Close()
	cfg.LLM.BaseURL = server.URL
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var approvals []string
	service, err := a.BuildRunService(cfg.LLM, func(name string) string {
		if name == "BOBA_CODING_TEST_KEY" {
			return "fixture-key"
		}
		return ""
	}, server.Client(), codingApprovalFunc(func(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
		approvals = append(approvals, req.Tool)
		if req.Preview.Operation == "" {
			t.Error("missing approval preview")
		}
		if req.Tool == "run_tests" &&
			(!slices.Contains(req.Preview.Details, permissions.Detail{Label: "Command", Value: "go test ./pkg/calc/..."}) ||
				!slices.Contains(req.Preview.Details, permissions.Detail{Label: "Working directory", Value: root})) {
			t.Error("scoped approval preview did not show the exact command and directory")
		}
		return permissions.Approved, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 110*time.Second)
	defer cancel()
	var observed []llm.Message
	ctx = agent.WithToolResultObserver(ctx, func(result llm.Message) { observed = append(observed, result) })
	reply, turn, err := service.Continue(ctx, nil, "Create a Go calculator package and tests. Fix failures and build.")
	if err != nil || int(requests.Load()) != len(steps) || len(approvals) != 8 ||
		len(turn) != 2*len(steps) || len(observed) != len(steps)-1 || !strings.Contains(reply.Message.Content, "verified the tests and build") {
		t.Fatalf("requests=%d approvals=%v turn=%d reply=%q, err=%v", requests.Load(), approvals, len(turn), reply.Message.Content, err)
	}
	for i, event := range observed {
		sent := turn[2+2*i]
		if event.ToolCallID != sent.ToolCallID || event.Content != sent.Content {
			t.Fatalf("observed tool result differs from the saved turn at %d", i)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "pkg", "calc", "calculator.go"))
	if err != nil || !strings.Contains(string(data), "return a-b") {
		t.Fatalf("corrected source was not written: %v", err)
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
	rows, err := store.Events(ctx, events.Query{Limit: 20})
	if err != nil || len(rows) != 6 || rows[0].Kind != "BUILD_PASSED" || rows[2].Kind != "TEST_PASSED" || rows[4].Kind != "TEST_FAILED" {
		t.Fatalf("Radar execution events: %+v, %v", rows, err)
	}
	for _, event := range rows[2:] {
		if event.Data.Command != "go test ./pkg/calc/..." {
			t.Fatalf("scoped Radar command = %q", event.Data.Command)
		}
	}
	capsules, err := store.Capsules(ctx, events.CapsuleQuery{Limit: 10})
	if err != nil || len(capsules) != 1 || capsules[0].OriginOperationID != rows[4].Data.Operation {
		t.Fatalf("Radar failure capsule: %+v, %v", capsules, err)
	}
	var toolResult struct {
		CapsuleID string `json:"radar_capsule_id"`
	}
	if err := json.Unmarshal([]byte(observed[5].Content), &toolResult); err != nil || toolResult.CapsuleID != capsules[0].ID {
		t.Fatalf("failed test tool result did not identify the saved capsule: %v", err)
	}
	evidence, err := store.CapsuleExecutions(ctx, capsules[0].ID, 0, 10)
	if err != nil || len(evidence) != 2 || evidence[0].OperationID != rows[2].Data.Operation || !evidence[0].RecoveryCandidate ||
		!strings.Contains(string(evidence[0].Provenance), "agent_go") {
		t.Fatalf("Radar recovery evidence: %+v, %v", evidence, err)
	}
	for _, execution := range evidence {
		if !slices.Equal(execution.Arguments, []string{"test", "./pkg/calc/..."}) || execution.WorkingDirectory != "." {
			t.Fatalf("scoped capsule execution arguments = %q, directory = %q", execution.Arguments, execution.WorkingDirectory)
		}
	}
	var correlation [2]struct {
		Agent events.AgentExecution `json:"agent"`
	}
	for i, execution := range evidence {
		if err := json.Unmarshal(execution.Provenance, &correlation[i]); err != nil {
			t.Fatal(err)
		}
		if metadata := correlation[i].Agent; metadata.RunID == "" || metadata.Tool != "run_tests" ||
			len(metadata.CallFingerprint) != 64 || strings.Contains(string(execution.Provenance), `"call_6"`) {
			t.Fatalf("missing test correlation metadata: %+v", metadata)
		}
	}
	if correlation[0].Agent.RunID != correlation[1].Agent.RunID ||
		correlation[0].Agent.CallFingerprint == correlation[1].Agent.CallFingerprint {
		t.Fatal("test invocations were not correlated within the same run")
	}
}
