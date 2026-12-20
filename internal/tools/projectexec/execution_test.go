package projectexec

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"boba/internal/workspace"
)

func TestGoProjectExecution(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go unavailable")
	}
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.test/runner\n\ngo 1.22\n")
	write("go_test.go", "package fixture\nimport (\"testing\"; \"os\")\nfunc TestAnswer(t *testing.T) { if os.Getenv(\"BOBA_RUNNER_SECRET\") != \"\" {t.Fatal(\"unexpected inherited credential\")} ; if answer()!=42 { t.Fatal(\"wrong answer\") } }\n")
	t.Setenv("BOBA_RUNNER_SECRET", "credential-must-not-reach-child")
	t.Setenv("GOFLAGS", "-invalid-parent-flag")
	root, err := workspace.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := runner{root: root}
	if err := os.Mkdir(filepath.Join(dir, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	write("pkg/pkg_test.go", "package pkg\nimport \"testing\"\nfunc TestScoped(t *testing.T) {}\n")
	write("go_code.go", "package fixture\nfunc answer() int {return 41}\n")
	if out := r.run(t.Context(), invocation{"test", "./..."}); out.Status != "failed" || out.ExitCode == nil || *out.ExitCode <= 0 ||
		!strings.Contains(out.Stdout+out.Stderr, "wrong answer") || strings.Contains(out.Stdout+out.Stderr, "inherited credential") {
		t.Fatalf("failed test outcome: %+v", out)
	}
	tool := executionTool{runner: r, name: "run_tests"}
	output, err := tool.Execute(t.Context(), json.RawMessage(`{"target":"./pkg"}`))
	var scoped result
	if err != nil || json.Unmarshal([]byte(output), &scoped) != nil || scoped.Status != "passed" ||
		scoped.ExitCode == nil || *scoped.ExitCode != 0 || !strings.Contains(scoped.Stdout, "example.test/runner/pkg") ||
		strings.Contains(scoped.Stdout+scoped.Stderr, "wrong answer") {
		t.Fatalf("single-package test did not exclude the failing root package: %+v, %v", scoped, err)
	}
	write("go_code.go", "package fixture\nfunc answer() int {return undefinedNumber}\n")
	if out := r.run(t.Context(), invocation{"build", "./..."}); out.Status != "failed" || !strings.Contains(out.Stderr, "undefinedNumber") {
		t.Fatalf("failed build outcome: %+v", out)
	}
	write("go_code.go", "package fixture\nfunc answer() int {return 42}\n")
	for _, action := range []string{"test", "build"} {
		if out := r.run(t.Context(), invocation{action, "./..."}); out.Status != "passed" || out.ExitCode == nil || *out.ExitCode != 0 {
			t.Fatalf("%s: %+v", action, out)
		}
	}
	if err := os.Remove(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	if out := r.run(t.Context(), invocation{"test", "./..."}); out.Status != "launch_failed" {
		t.Fatalf("missing module: %+v", out)
	}
}

func TestCommandPresetRejectsUnapprovedArguments(t *testing.T) {
	tool := executionTool{name: "run_command"}
	for _, raw := range []string{
		`{"command":"go_test","args":["-exec","other"]}`,
		`{"command":"go test ./..."}`, `{"command":"cmd.exe"}`, `{"command":"go_test && other"}`, `{}`,
	} {
		if _, err := tool.invocation([]byte(raw)); err == nil {
			t.Fatalf("unsafe preset was accepted: %s", raw)
		}
	}
	for name, want := range map[string]string{"go_test": "test", "go_build": "build"} {
		call, err := tool.invocation([]byte(fmt.Sprintf(`{"command":%q}`, name)))
		if err != nil || call != (invocation{want, "./..."}) {
			t.Fatalf("preset %s: %+v, %v", name, call, err)
		}
	}
}

func TestGoTestTargetValidation(t *testing.T) {
	tool := executionTool{name: "run_tests"}
	for _, target := range []string{"./...", ".", "./boba-task-manager", "./internal/agent/..."} {
		raw, _ := json.Marshal(map[string]string{"target": target})
		call, err := tool.invocation(raw)
		if err != nil || call.command() != "go test "+target {
			t.Fatalf("target %q: %+v, %v", target, call, err)
		}
	}
	call, err := tool.invocation([]byte(`{}`))
	if err != nil || call.command() != "go test ./..." {
		t.Fatalf("legacy invocation: %+v, %v", call, err)
	}
	for _, target := range []string{
		"", "all", "net/http", "-exec", "./-exec", "./a -run X", "./a;other",
		"/tmp/module", `C:\module`, `C:module`, `\\server\share`, `./a\..\b`, "./a:stream",
		"../other", "./../other", "./a/../b", "./a/.. /b", "./a//b", "./a/./b",
		"./a/.../b", "./a...b", "./a/*", "./a.", "./a/", "./.git", "./A~1", "./" + strings.Repeat("a", 1024),
	} {
		raw, _ := json.Marshal(map[string]string{"target": target})
		if _, err := tool.invocation(raw); err == nil {
			t.Errorf("accepted invalid target %q", target)
		}
	}
	for _, raw := range []string{`{"target":null}`, `{"target":["./a"]}`, `{"target":"./a","args":[]}`} {
		if _, err := tool.invocation([]byte(raw)); err == nil {
			t.Errorf("accepted invalid arguments %s", raw)
		}
	}
}

func TestGoTestScopeChecksWorkspaceDirectories(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.test/fixture\n\ngo 1.22\n"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := workspace.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	tool := executionTool{runner: runner{root: root}, name: "run_tests"}
	if _, err := tool.Preview(`{"target":"./pkg/..."}`); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"target":"./missing/..."}`, `{"target":"./go.mod"}`, `{"target":"./pkg/../../other"}`} {
		if _, err := tool.Preview(raw); err == nil {
			t.Fatalf("approved an invalid target: %s", raw)
		}
	}
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(outside, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "linked")
	if err := os.Symlink(outside, link); err != nil {
		if runtime.GOOS != "windows" {
			t.Skipf("symlinks unavailable: %v", err)
		}
		cmd := exec.CommandContext(t.Context(), filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"),
			"/d", "/c", "mklink", "/j", link, outside)
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("symlinks and junctions unavailable: %v (%s)", err, msg)
		}
	}
	for _, target := range []string{"./linked/...", "./linked/pkg"} {
		raw, _ := json.Marshal(map[string]string{"target": target})
		if _, err := tool.Preview(string(raw)); err == nil {
			t.Errorf("preview accepted linked target %q", target)
		}
		out := tool.runner.run(t.Context(), invocation{"test", target})
		if out.Status != "launch_failed" || !strings.Contains(out.Message, "without symbolic links") {
			t.Errorf("runner accepted linked target %q: %+v", target, out)
		}
	}
}

func TestScopedGoTestUsesParentDeadlineAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	past, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	tool := executionTool{name: "run_tests"}
	for outcome, ctx := range map[string]context.Context{"canceled": ctx, "timed_out": past} {
		output, err := tool.Execute(ctx, json.RawMessage(`{"target":"./pkg/..."}`))
		var out result
		if err != nil || json.Unmarshal([]byte(output), &out) != nil || out.Status != outcome {
			t.Errorf("want %s, got %s, %v", outcome, output, err)
		}
	}
}

func TestProcessOutputFixture(t *testing.T) {
	switch os.Getenv("BOBA_TEST_PROCESS_FIXTURE") {
	case "loud":
		fmt.Fprintln(os.Stdout, strings.Repeat("out fixture\n", 10000))
		fmt.Fprintln(os.Stderr, strings.Repeat("error fixture\n", 10000))
		os.Exit(7)
	case "wait":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
}

func TestProcessLimitsCancellationAndSeparateStreams(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fixture := func(ctx context.Context, mode string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestProcessOutputFixture$")
		cmd.Env = append(os.Environ(), "BOBA_TEST_PROCESS_FIXTURE="+mode)
		return cmd
	}
	r := runner{}
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	out := r.runProcess(ctx, fixture(ctx, "loud"))
	if out.Status != "failed" || out.ExitCode == nil || *out.ExitCode != 7 || !out.StdoutTruncated || !out.StderrTruncated ||
		len(out.Stdout) > streamLimit || len(out.Stderr) > streamLimit || !strings.HasPrefix(out.Stdout, "out fixture\n") ||
		!strings.HasPrefix(out.Stderr, "error fixture\n") || strings.Contains(out.Stdout, "error fixture") {
		t.Fatalf("bounded stream result: status=%s out=%d err=%d truncation=%t,%t", out.Status, len(out.Stdout), len(out.Stderr), out.StdoutTruncated, out.StderrTruncated)
	}
	deadline, cancelDeadline := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancelDeadline()
	if out := r.runProcess(deadline, fixture(deadline, "wait")); out.Status != "timed_out" {
		t.Fatalf("timeout: %+v", out)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if out := r.runProcess(canceled, fixture(canceled, "wait")); out.Status != "canceled" {
		t.Fatalf("cancel: %+v", out)
	}
	if out := r.runProcess(t.Context(), exec.CommandContext(t.Context(), filepath.Join(t.TempDir(), "missing-executable"))); out.Status != "launch_failed" {
		t.Fatalf("launch: %+v", out)
	}
}

func TestRecorderDelayPreservesObservedProcessResult(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestProcessOutputFixture$")
	cmd.Env = append(os.Environ(), "BOBA_TEST_PROCESS_FIXTURE=loud")
	r := runner{record: func(ctx context.Context, action, target string, run func(context.Context) error) (string, error) {
		err := run(ctx)
		cancel()
		return "", err
	}}
	out := r.captureProcess(ctx, cmd, invocation{"test", "./..."})
	if out.Status != "failed" || out.ExitCode == nil || *out.ExitCode != 7 ||
		!strings.Contains(out.Stdout, "out fixture") || !strings.Contains(out.Stderr, "error fixture") {
		t.Fatalf("late recorder cancellation changed the completed process result: %+v", out)
	}
}
