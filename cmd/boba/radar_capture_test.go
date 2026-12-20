package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"boba/internal/radar/events"
)

func TestRadarTestCommandCapturesFailureAndRecoveryCandidate(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go toolchain unavailable")
	}
	data, project := t.TempDir(), t.TempDir()
	t.Setenv("APPDATA", data)
	t.Setenv("XDG_CONFIG_HOME", data)
	configPath := filepath.Join(t.TempDir(), "boba.yaml")
	yaml := fmt.Sprintf("radar:\n  events_enabled: true\n  repository_roots: ['%s']\n", strings.ReplaceAll(project, "'", "''"))
	if err := os.WriteFile(configPath, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "go.mod"), []byte("module fixture.example/test\n\ngo 1.22\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	filename := filepath.Join(project, "demo_test.go")
	run := func(body string) (error, string, string) {
		t.Helper()
		if err := os.WriteFile(filename, []byte("package fixture\nimport \"testing\"\nfunc TestFixture(t *testing.T) { "+body+" }\n"), 0600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		command := newRootCommand(&stdout, &stderr, os.LookupEnv)
		command.SetArgs([]string{"--config", configPath, "radar", "test", project})
		err := command.ExecuteContext(ctx)
		return err, stdout.String(), stderr.String()
	}
	err, stdout, stderr := run(`t.Fatal("provider token=go-test-secret")`)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(stdout, "go-test-secret") ||
		!strings.Contains(stderr, "Radar saved Bug Capsule") {
		t.Fatalf("test exit or terminal output: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	path, err := events.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	s, err := events.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := s.Capsules(ctx, events.CapsuleQuery{Limit: 10})
	if err != nil || len(c) != 1 || c[0].Title != "Go test execution failed" {
		t.Fatalf("test capsule: %+v %v", c, err)
	}
	e, err := s.CapsuleExecutions(ctx, c[0].ID, 0, 10)
	if err != nil || len(e) != 1 || !slices.Equal(e[0].Arguments, []string{"test", "./..."}) ||
		e[0].WorkingDirectory != "." || e[0].ExitCode == nil || *e[0].ExitCode != 1 {
		t.Fatalf("test metadata: %+v %v", e, err)
	}
	captured, err := s.CapsuleOutput(ctx, c[0].ID, e[0].OperationID, "stdout")
	if err != nil || !captured.Redacted || strings.Contains(string(captured.Content), "go-test-secret") ||
		!strings.Contains(string(captured.Content), "token=[REDACTED]") {
		t.Fatalf("test stdout was not redacted: %q %v", captured.Content, err)
	}
	if err, _, _ := run(""); err != nil {
		t.Fatal(err)
	}
	if capsules, err := s.Capsules(ctx, events.CapsuleQuery{Limit: 10}); err != nil || len(capsules) != 1 {
		t.Fatalf("passing test created a capsule: %+v %v", capsules, err)
	}
	rows, err := s.Events(ctx, events.Query{Limit: 10})
	if err != nil || len(rows) != 4 || rows[0].Kind != "TEST_PASSED" || rows[2].Kind != "TEST_FAILED" ||
		rows[2].Data.Operation != e[0].OperationID {
		t.Fatalf("test event history: %+v %v", rows, err)
	}
	attempts, err := s.CapsuleExecutions(ctx, c[0].ID, 0, 10)
	if err != nil || len(attempts) != 2 || attempts[0].Outcome != events.CapsuleExecutionPassed ||
		attempts[0].OperationID != rows[0].Data.Operation || attempts[1].OperationID != e[0].OperationID {
		t.Fatalf("test recovery evidence: %+v %v", attempts, err)
	}
	current, err := s.Capsule(ctx, c[0].ID)
	if err != nil || current.Status != events.CapsuleOpen {
		t.Fatalf("candidate changed capsule status: %+v %v", current, err)
	}
}
