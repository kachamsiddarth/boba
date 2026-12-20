package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boba/internal/commandrun"
)

func TestCapturePeer(t *testing.T) {
	mode := os.Getenv("BOBA_CAPTURE_TEST_PEER")
	if mode == "" {
		return
	}
	fmt.Fprintln(os.Stdout, "stdout diagnostic")
	fmt.Fprintln(os.Stderr, "stderr diagnostic")
	switch mode {
	case "pass":
		os.Exit(0)
	case "large":
		fmt.Fprint(os.Stdout, strings.Repeat("large stdout\n", 9000))
		fmt.Fprint(os.Stderr, strings.Repeat("large stderr\n", 9000))
	case "change":
		if err := os.WriteFile("notes.md", []byte("changed during execution\n"), 0600); err != nil {
			os.Exit(8)
		}
	case "fail":
		fmt.Fprint(os.Stdout, "Authorization: Bear")
		fmt.Fprintln(os.Stdout, "er opaque-header-value")
		fmt.Fprintln(os.Stderr, "database token="+os.Getenv("BOBA_TEST_CAPTURE_SECRET"))
		fmt.Fprintln(os.Stderr, "gsk_exampleSecret123")
	}
	os.Exit(7)
}

func capturedPeer(t *testing.T, s *Store, repo Repository, mode string) (error, error, string, []string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var displayed bytes.Buffer
	var notices []string
	var processErr error
	opts := CaptureOptions{Warn: func(s string) { notices = append(notices, s) }}
	err = s.RecordCapturedExecution(t.Context(), repo, "TEST", "go test ./...", opts, func(ctx context.Context) error {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCapturePeer$", "--", "--api-key", "opaque-argv-value", "keep-me")
		cmd.Dir, cmd.Stdout, cmd.Stderr = repo.Path, &displayed, &displayed
		cmd.Env = append(os.Environ(), "BOBA_CAPTURE_TEST_PEER="+mode, "BOBA_TEST_CAPTURE_SECRET=opaque-environment-value",
			"BOBA_UNRELATED_VALUE=unrelated-environment-marker")
		processErr = commandrun.Run(ctx, cmd)
		return processErr
	})
	return err, processErr, displayed.String(), notices
}

func onlyCapturedCapsule(t *testing.T, s *Store, repo Repository) (Capsule, CapsuleExecution) {
	t.Helper()
	rows, err := s.Capsules(t.Context(), CapsuleQuery{RepositoryID: repo.ID, Limit: 10})
	if err != nil || len(rows) != 1 {
		t.Fatalf("capsules: %+v %v", rows, err)
	}
	e, err := s.CapsuleExecutions(t.Context(), rows[0].ID, 0, 10)
	if err != nil || len(e) != 1 {
		t.Fatalf("executions: %+v %v", e, err)
	}
	return rows[0], e[0]
}

func TestExecutionCaptureEvidence(t *testing.T) {
	s, repo := testStore(t), fixtureGit(t)
	err, processErr, shown, notices := capturedPeer(t, s, repo, "fail")
	var exit *exec.ExitError
	if err != processErr || !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("the original process result changed: %v", err)
	}
	for _, visible := range []string{"stdout diagnostic", "stderr diagnostic", "opaque-header-value", "opaque-environment-value"} {
		if !strings.Contains(shown, visible) {
			t.Fatalf("live output lost %q", visible)
		}
	}
	c, e := onlyCapturedCapsule(t, s, repo)
	if c.Title != "Go test execution failed" || c.OriginOperationID != e.OperationID || e.WorkingDirectory != "." ||
		e.Outcome != CapsuleExecutionFailed || e.ExitCode == nil || *e.ExitCode != 7 || e.RepositoryID != repo.ID ||
		len(e.Commit) != 40 || e.Branch != "main" || e.DirtyState != CapsuleClean || e.FinishedAt.Before(e.StartedAt) {
		t.Fatalf("metadata: %+v", e)
	}
	args := strings.Join(e.Arguments, " ")
	if !strings.Contains(args, "--api-key [REDACTED] keep-me") || strings.Contains(args, "opaque-argv-value") {
		t.Fatalf("argv was not captured and screened: %q", args)
	}
	var provenance map[string]string
	if err := json.Unmarshal(e.Provenance, &provenance); err != nil || provenance["OS"] == "" ||
		provenance["Git"] != "observed" || strings.Contains(string(e.Provenance), "unrelated-environment-marker") {
		t.Fatalf("provenance: %s %v", e.Provenance, err)
	}
	var streams []CapsuleOutput
	for _, stream := range []string{"stdout", "stderr"} {
		out, err := s.CapsuleOutput(t.Context(), c.ID, e.OperationID, stream)
		if err != nil || out.Truncated || !out.Redacted || !strings.Contains(string(out.Content), stream+" diagnostic") {
			t.Fatalf("%s: %+v %v", stream, out, err)
		}
		for _, forbidden := range []string{"opaque-header-value", "opaque-environment-value", "gsk_exampleSecret123", "unrelated-environment-marker"} {
			if bytes.Contains(out.Content, []byte(forbidden)) {
				t.Fatalf("%s persisted an unscreened secret or environment value", stream)
			}
		}
		streams = append(streams, out)
	}
	if bytes.Contains(streams[0].Content, []byte("stderr")) || bytes.Contains(streams[1].Content, []byte("stdout")) {
		t.Fatal("streams were merged")
	}
	events, err := s.Events(t.Context(), Query{Repo: repo.ID, Limit: 10})
	links, linkErr := s.CapsuleEventLinks(t.Context(), c.ID, 0, 10)
	if err != nil || linkErr != nil || len(events) != 2 || len(links) != 2 || events[0].Kind != "TEST_FAILED" ||
		events[1].Kind != "TEST_STARTED" || events[0].Data.Command != "go test ./..." {
		t.Fatalf("events or links: %+v %+v %v %v", events, links, err, linkErr)
	}
	for i, row := range events {
		if row.Data.Operation != e.OperationID || links[i].EventID == nil || *links[i].EventID != row.ID ||
			links[i].Fingerprint != row.Fingerprint || row.Branch != "main" || row.Commit != e.Commit {
			t.Fatalf("inconsistent execution association: %+v %+v", row, links[i])
		}
	}
	if len(notices) != 1 || strings.Contains(notices[0], "partial") {
		t.Fatalf("capture notices: %v", notices)
	}
	second, err := Open(t.Context(), s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	saved := make(chan string, 2)
	done := make(chan struct{}, 2)
	start := make(chan struct{})
	for _, store := range []*Store{s, second} {
		go func() {
			<-start
			retry := &commandCapture{execution: e, stdout: streams[0], stderr: streams[1],
				options: CaptureOptions{OnCapsuleSaved: func(id string) { saved <- id }}}
			store.saveFailedCapture(t.Context(), "TEST", retry, events[1].Fingerprint, events[0].Fingerprint)
			done <- struct{}{}
		}()
	}
	close(start)
	for range 2 {
		<-done
	}
	close(saved)
	receipts := 0
	for id := range saved {
		if id != c.ID {
			t.Fatalf("replayed capture reported a new capsule %q", id)
		}
		receipts++
	}
	if receipts != 2 {
		t.Fatalf("saved receipts = %d, want 2", receipts)
	}
	replayed, _ := onlyCapturedCapsule(t, s, repo)
	if replayed.ID != c.ID {
		t.Fatal("capture retry created another capsule")
	}
}

func TestExecutionCaptureProvenanceAndLimits(t *testing.T) {
	for _, scenario := range []string{"pass", "large", "dirty", "change", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			s := testStore(t)
			var repo Repository
			if scenario == "unknown" {
				root := t.TempDir()
				repo = Repository{digest(root), root}
			} else {
				repo = fixtureGit(t)
			}
			mode := scenario
			if scenario == "dirty" {
				writeGitFile(t, repo.Path, "notes.md", "dirty editor content\n")
				mode = "fail"
			}
			if scenario == "unknown" {
				mode = "fail"
			}
			err, processErr, shown, _ := capturedPeer(t, s, repo, mode)
			if err != processErr {
				t.Fatal("command result changed")
			}
			if scenario == "pass" {
				capsules, readErr := s.Capsules(t.Context(), CapsuleQuery{Limit: 10})
				events, eventErr := s.Events(t.Context(), Query{Limit: 10})
				if err != nil || readErr != nil || len(capsules) != 0 || eventErr != nil || len(events) != 2 ||
					events[0].Kind != "TEST_PASSED" || !strings.Contains(shown, "stderr diagnostic") {
					t.Fatalf("pass result: %v %+v %+v", err, capsules, events)
				}
				return
			}
			c, e := onlyCapturedCapsule(t, s, repo)
			switch scenario {
			case "large":
				if strings.Count(shown, "large stdout\n") != 9000 || strings.Count(shown, "large stderr\n") != 9000 {
					t.Fatal("large output was truncated in the user stream")
				}
				for _, stream := range []string{"stdout", "stderr"} {
					out, err := s.CapsuleOutput(t.Context(), c.ID, e.OperationID, stream)
					if err != nil || !out.Truncated || len(out.Content) > MaxCapsuleStreamBytes || len(out.Content) < MaxCapsuleStreamBytes/2 {
						t.Fatalf("stored %s: %d bytes, truncated=%t, %v", stream, len(out.Content), out.Truncated, err)
					}
				}
			case "dirty":
				if e.DirtyState != CapsuleDirty {
					t.Fatalf("expected dirty provenance: %+v", e)
				}
			case "change":
				if e.DirtyState != CapsuleUnknown || !strings.Contains(string(e.Provenance), "changed") || e.Commit == "" {
					t.Fatalf("expected start commit and changed provenance: %+v", e)
				}
			case "unknown":
				if e.DirtyState != CapsuleUnknown || e.Commit != "" || e.Branch != "" {
					t.Fatalf("unexpected claimed Git evidence: %+v", e)
				}
			}
		})
	}
}

func TestExecutionCapturePersistenceFailures(t *testing.T) {
	for _, tc := range []struct{ table, condition, wantNotice string }{
		{"capsules", "", "could not save the Bug Capsule"},
		{"capsule_output", "WHEN NEW.stream='stderr'", "partial evidence. Could not save stderr"},
		{"events", "WHEN NEW.kind='TEST_STARTED'", "capture was skipped"},
	} {
		t.Run(tc.table, func(t *testing.T) {
			s, repo := testStore(t), Repository{digest("repo"), t.TempDir()}
			query := "CREATE TRIGGER reject_capture BEFORE INSERT ON " + tc.table + " " + tc.condition +
				" BEGIN SELECT RAISE(ABORT,'private trigger error'); END"
			if _, err := s.db.Exec(query); err != nil {
				t.Fatal(err)
			}
			err, processErr, shown, notices := capturedPeer(t, s, repo, "fail")
			var exit *exec.ExitError
			if err != processErr || !errors.As(err, &exit) || exit.ExitCode() != 7 ||
				!strings.Contains(shown, "stderr diagnostic") || len(notices) != 1 ||
				!strings.Contains(notices[0], tc.wantNotice) || strings.Contains(notices[0], "private trigger error") {
				t.Fatalf("result=%v notices=%v", err, notices)
			}
			if tc.table == "capsule_output" {
				c, e := onlyCapturedCapsule(t, s, repo)
				if _, err := s.CapsuleOutput(t.Context(), c.ID, e.OperationID, "stdout"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.CapsuleOutput(t.Context(), c.ID, e.OperationID, "stderr"); !errors.Is(err, ErrCapsuleNotFound) {
					t.Fatalf("failed stream: %v", err)
				}
			} else if capsules, err := s.Capsules(t.Context(), CapsuleQuery{Limit: 10}); err != nil || len(capsules) != 0 {
				t.Fatalf("unexpected claimed capsule: %+v %v", capsules, err)
			}
		})
	}
}

func TestCaptureRedactionAndDirectoryValidation(t *testing.T) {
	r := newCaptureRedactor([]string{"BOBA_OTHER=do-not-capture-env", "CUSTOM=opaque-configured-secret"}, "CUSTOM", "")
	text := r.text("Authorization: Bearer opaque-auth\nProxy-Authorization:\n  opaque-folded-auth\npassword='unterminated secret value\nhttps://name:pass@example.org\nopaque-configured-secret")
	for _, forbidden := range []string{"opaque-auth", "opaque-folded-auth", "unterminated secret", "name:pass", "opaque-configured-secret"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("redaction omitted %q", forbidden)
		}
	}
	encoded := r.text(`{"access_token":"first\"second","detail":"useful diagnostic"}`)
	if strings.Contains(encoded, "second") || !strings.Contains(encoded, "useful diagnostic") {
		t.Fatal("redaction exposed part of a quoted credential or removed the diagnostic")
	}
	truncated := &streamCapture{prefix: []byte("diagnostic\nAuthorization: Bearer fragment"), truncated: true}
	if got := truncated.output("stdout", r); string(got.Content) != "diagnostic\n" || !got.Truncated {
		t.Fatalf("credential fragment survived clipping: %+v", got)
	}
	dir := t.TempDir()
	root, err := (Repository{digest(dir), dir}).open()
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, "nested")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if relative, err := relativeCaptureDirectory(root, child); err != nil || relative != "nested" {
		t.Fatalf("relative directory = %q, %v", relative, err)
	}
	if _, err := relativeCaptureDirectory(root, t.TempDir()); !errors.Is(err, ErrInvalidCapsule) {
		t.Fatalf("out-of-root directory accepted: %v", err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if status, code := captureOutcome(canceled, &exec.Cmd{}, context.Canceled); status != CapsuleExecutionCanceled || code != nil {
		t.Fatalf("cancel was classified as an ordinary failure: %s", status)
	}
	timedOut, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	if status, code := captureOutcome(timedOut, &exec.Cmd{}, context.DeadlineExceeded); status != CapsuleExecutionTimedOut || code != nil {
		t.Fatalf("timeout was classified as an ordinary failure: %s", status)
	}
	if status, code := captureOutcome(t.Context(), &exec.Cmd{}, exec.ErrNotFound); status != CapsuleExecutionInfrastructure || code != nil {
		t.Fatalf("launch failure was classified as an ordinary failure: %s", status)
	}
}
