package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boba/internal/app"
	"boba/internal/radar/events"
)

func TestRadarCapsuleCLI(t *testing.T) {
	data := t.TempDir()
	t.Setenv("APPDATA", data)
	t.Setenv("XDG_CONFIG_HOME", data)
	invoke := func(args ...string) (string, string, error) {
		var stdout, stderr bytes.Buffer
		cmd := newRootCommand(&stdout, &stderr, os.LookupEnv)
		cmd.SetIn(strings.NewReader("y\n"))
		cmd.SetArgs(append([]string{"radar"}, args...))
		err := cmd.ExecuteContext(t.Context())
		return stdout.String(), stderr.String(), err
	}
	if out, stderr, err := invoke("capsules"); err != nil || strings.TrimSpace(out) != "[]" || !strings.Contains(stderr, "No capsules") {
		t.Fatalf("empty list: %q, %q, %v", out, stderr, err)
	}
	path, err := events.DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	s, err := events.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	repo, tool := strings.Repeat("a", 64), filepath.Join(t.TempDir(), "go")
	var ids []string
	for _, op := range []string{"original", "peer"} {
		e := events.CapsuleExecution{RepositoryID: repo, OperationID: op, Executable: tool,
			Arguments: []string{"test", "./..."}, WorkingDirectory: ".", StartedAt: time.Now().Add(-time.Second),
			FinishedAt: time.Now(), Outcome: events.CapsuleExecutionFailed, DirtyState: events.CapsuleClean, ExitCode: new(1)}
		c, err := s.CreateCapsule(t.Context(), "fixture title", e)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.ID)
		for _, out := range []events.CapsuleOutput{
			{Stream: "stdout", Content: []byte(strings.Repeat("line\n", 1000) + "end-mark"), Truncated: false},
			{Stream: "stderr", Content: []byte("# example.org/fixture\n./main.go:3:4: undefined: missingSymbol\n\x1b[31mAuthorization: Bearer opaque-fixture\x1b[0m\n")},
		} {
			if err := s.StoreCapsuleOutput(t.Context(), c.ID, op, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	id := ids[0]
	if _, err := s.CorrelateCapsule(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ args, wants []string }{
		{[]string{"capsules", "--repo", repo, "--status", "OPEN", "--limit", "1"}, []string{"fixture title", "ExecutionCount", "RecurrenceCount"}},
		{[]string{"capsule", id}, []string{id, "original failure", "WorkingDirectory", "GitObservation"}},
		{[]string{"capsule", "executions", id}, []string{"original failure", "original", "FAILED"}},
		{[]string{"capsule", "relationships", id}, []string{ids[1], "recurrence", "signatures"}},
		{[]string{"capsule", "history", id}, []string{"created", "boba", "OPEN"}},
		{[]string{"capsule", "output", id}, []string{"stdout", "stderr", "[REDACTED]", "More stdout"}},
		{[]string{"capsule", "output", id, "--stream", "stdout", "--full"}, []string{"end-mark"}},
	} {
		out, stderr, err := invoke(tc.args...)
		if err != nil || strings.Contains(out, "opaque-fixture") || strings.Contains(out, "\x1b") {
			t.Fatalf("%v unsafe or failed: %q, %q, %v", tc.args, out, stderr, err)
		}
		for _, want := range tc.wants {
			if !strings.Contains(out+stderr, want) {
				t.Fatalf("%v missing %q", tc.args, want)
			}
		}
	}
	for _, action := range []string{"resolve", "dismiss"} {
		if _, _, err := invoke("capsule", action, id); err == nil || !strings.Contains(err.Error(), "--yes") {
			t.Fatalf("%s accepted redirected confirmation: %v", action, err)
		}
	}
	for _, tc := range []struct {
		action, status string
		confirm        bool
	}{
		{"investigate", "INVESTIGATING", false}, {"resolve", "RESOLVED", true}, {"reopen", "OPEN", false},
		{"dismiss", "DISMISSED", true}, {"reopen", "OPEN", false},
	} {
		args := []string{"capsule", tc.action, id, "--note", "a user note"}
		if tc.confirm {
			args = append(args, "--yes")
		}
		out, _, err := invoke(args...)
		if err != nil || !strings.Contains(out, `"Status": "`+tc.status+`"`) {
			t.Fatalf("%s: %q, %v", tc.action, out, err)
		}
	}
	if _, _, err := invoke("capsule", "reopen", id); !errors.Is(err, app.ErrCapsuleTransition) {
		t.Fatalf("invalid transition: %v", err)
	}
	if out, _, err := invoke("capsules", "--status", "DISMISSED"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("status filter: %q, %v", out, err)
	}
	if _, _, err := invoke("capsule", "../invalid"); !errors.Is(err, events.ErrInvalidCapsule) {
		t.Fatalf("invalid ID: %v", err)
	}
}
