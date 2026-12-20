package events

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func recoveryFixture(t *testing.T) (*Store, Capsule, CapsuleExecution, CapsuleExecution) {
	t.Helper()
	s := testStore(t)
	failed := capsuleTestExecution(digest("checkout"), "failure")
	failed.Executable = filepath.Join(t.TempDir(), "go")
	failed.DirtyState = CapsuleClean
	failed.Provenance = []byte(`{"OS":"windows","Architecture":"amd64","Git":"observed","ExecutableGoVersion":"go1.27.2"}`)
	c, err := s.CreateCapsule(t.Context(), "fixture failure", failed)
	if err != nil {
		t.Fatal(err)
	}
	passed := failed
	passed.OperationID = "passing-attempt"
	passed.StartedAt = failed.FinishedAt.Add(time.Second)
	passed.FinishedAt = passed.StartedAt.Add(time.Second)
	passed.Outcome = CapsuleExecutionPassed
	zero := 0
	passed.ExitCode = &zero
	return s, c, failed, passed
}

func TestRecoveryCandidatePersistsWithoutChangingFailure(t *testing.T) {
	ctx := t.Context()
	s, c, failed, passed := recoveryFixture(t)
	passed.Commit = strings.Repeat("b", 40)
	passed.Branch = "fix"
	passed.DirtyState = CapsuleDirty
	passed.Provenance = []byte(`{"OS":"windows","Architecture":"amd64","Git":"observed","ExecutableGoVersion":"go1.27.3"}`)
	original := CapsuleOutput{Stream: "stderr", Content: []byte("first failure [REDACTED]"), Redacted: true}
	if err := s.StoreCapsuleOutput(ctx, c.ID, failed.OperationID, original); err != nil {
		t.Fatal(err)
	}
	before, err := s.CapsuleExecutions(ctx, c.ID, 0, 10)
	if err != nil || len(before) != 1 {
		t.Fatalf("original execution: %+v, %v", before, err)
	}
	second, err := Open(ctx, s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, store := range []*Store{s, second} {
		go func() {
			<-start
			results <- store.recordRecoveryCandidate(ctx, "TEST", passed)
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	after, err := reopened.CapsuleExecutions(ctx, c.ID, 0, 10)
	if err != nil || len(after) != 2 || !reflect.DeepEqual(before[0], after[1]) ||
		after[0].OperationID != passed.OperationID || after[0].Commit != passed.Commit ||
		after[0].Branch != passed.Branch || after[0].DirtyState != CapsuleDirty ||
		after[0].ExitCode == nil || *after[0].ExitCode != 0 || !bytes.Equal(after[0].Provenance, passed.Provenance) {
		t.Fatalf("reopened execution evidence: %+v, %v", after, err)
	}
	out, err := reopened.CapsuleOutput(ctx, c.ID, failed.OperationID, "stderr")
	if err != nil || !out.Redacted || !bytes.Equal(out.Content, original.Content) {
		t.Fatalf("original output: %+v, %v", out, err)
	}
	history, err := reopened.CapsuleHistory(ctx, c.ID, 0, 10)
	if err != nil || len(history) != 2 || history[0].Action != "recovery_candidate" ||
		history[0].OperationID != passed.OperationID || history[0].Evidence != failed.OperationID ||
		history[0].PreviousStatus != "" || history[0].NewStatus != "" {
		t.Fatalf("candidate history: %+v, %v", history, err)
	}
	for _, note := range []string{"Revision changed.", "Branch changed.", "Dirty state changed.", "Go executable version changed."} {
		if !strings.Contains(history[0].Note, note) {
			t.Fatalf("missing evidence %q in %q", note, history[0].Note)
		}
	}
	c, err = reopened.Capsule(ctx, c.ID)
	if err != nil || c.Status != CapsuleOpen || c.ResolvedAt != nil {
		t.Fatalf("capsule lifecycle changed: %+v, %v", c, err)
	}
	// A distinct operation can add evidence even when its command is identical.
	passed.OperationID = "another-passing-attempt"
	if err := reopened.recordRecoveryCandidate(ctx, "TEST", passed); err != nil {
		t.Fatal(err)
	}
	all, err := reopened.CapsuleExecutions(ctx, c.ID, 0, 10)
	if err != nil || len(all) != 3 {
		t.Fatalf("second execution absent: %+v, %v", all, err)
	}
}

func TestRecoveryCandidateRejectsIneligibleExecution(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		change     func(*CapsuleExecution)
	}{
		{"repository", "TEST", func(e *CapsuleExecution) { e.RepositoryID = digest("other") }},
		{"executable", "TEST", func(e *CapsuleExecution) { e.Executable = filepath.Join(filepath.Dir(e.Executable), "other", "go") }},
		{"runner", "TEST", func(e *CapsuleExecution) { e.Executable = filepath.Join(filepath.Dir(e.Executable), "go-wrapper") }},
		{"arguments", "TEST", func(e *CapsuleExecution) { e.Arguments = []string{"test", "."} }},
		{"directory", "TEST", func(e *CapsuleExecution) { e.WorkingDirectory = "submodule" }},
		{"earlier pass", "TEST", func(e *CapsuleExecution) {
			e.StartedAt = e.StartedAt.Add(-time.Hour)
			e.FinishedAt = e.FinishedAt.Add(-time.Hour)
		}},
		{"build", "BUILD", func(e *CapsuleExecution) {
			e.Arguments = []string{"build", "-o", filepath.Join(filepath.Dir(e.Executable), "fixture"), "."}
		}},
		{"redacted", "TEST", func(e *CapsuleExecution) { e.WorkingDirectory = redacted }},
		{"canceled", "TEST", func(e *CapsuleExecution) { e.Outcome = CapsuleExecutionCanceled }},
		{"timeout", "TEST", func(e *CapsuleExecution) { e.Outcome = CapsuleExecutionTimedOut }},
		{"infrastructure", "TEST", func(e *CapsuleExecution) { e.Outcome = CapsuleExecutionInfrastructure }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, _, passed := recoveryFixture(t)
			tc.change(&passed)
			if err := s.recordRecoveryCandidate(t.Context(), tc.kind, passed); err != nil {
				t.Fatal(err)
			}
			assertNoCandidate(t, s, c.ID)
		})
	}
}

func TestRecoveryCandidateKeepsBuildFlagsAndOutputPathInIdentity(t *testing.T) {
	s, _, failed, passed := recoveryFixture(t)
	ctx := t.Context()
	output := filepath.Join(filepath.Dir(failed.Executable), "fixture")
	failed.OperationID = "build-failure"
	failed.Arguments = []string{"build", "-mod=mod", "-o", output, "."}
	c, err := s.CreateCapsule(ctx, "failed build", failed)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"build", "-o", output, "."},
		{"build", "-mod=mod", "-o", output + "-other", "."},
	} {
		passed.Arguments = args
		if err := s.recordRecoveryCandidate(ctx, "BUILD", passed); err != nil {
			t.Fatal(err)
		}
	}
	assertNoCandidate(t, s, c.ID)
}

func TestScopedRecoveryRequiresExactTestTarget(t *testing.T) {
	s, _, failed, passed := recoveryFixture(t)
	ctx := t.Context()
	failed.OperationID = "scoped-failure"
	failed.Arguments = []string{"test", "./internal/agent"}
	failed.Provenance = []byte(`{"ExecutionProfile":"agent_go"}`)
	c, err := s.CreateCapsule(ctx, "scoped failure", failed)
	if err != nil {
		t.Fatal(err)
	}
	passed.Provenance = failed.Provenance
	for _, target := range []string{"./...", "./internal/agent/...", "./internal/tools", "./internal/../internal/agent"} {
		passed.Arguments = []string{"test", target}
		if err := s.recordRecoveryCandidate(ctx, "TEST", passed); err != nil {
			t.Fatal(err)
		}
		assertNoCandidate(t, s, c.ID)
	}
	passed.Arguments = failed.Arguments
	if err := s.recordRecoveryCandidate(ctx, "TEST", passed); err != nil {
		t.Fatal(err)
	}
	executions, err := s.CapsuleExecutions(ctx, c.ID, 0, 10)
	if err != nil || len(executions) != 2 || !executions[0].RecoveryCandidate {
		t.Fatalf("exact scoped pass did not add recovery evidence: %+v, %v", executions, err)
	}
}

func assertNoCandidate(t *testing.T, s *Store, id string) {
	t.Helper()
	executions, err := s.CapsuleExecutions(t.Context(), id, 0, 10)
	if err != nil || len(executions) != 1 {
		t.Fatalf("unexpected execution: %+v, %v", executions, err)
	}
	history, err := s.CapsuleHistory(t.Context(), id, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range history {
		if entry.Action == "recovery_candidate" {
			t.Fatalf("unexpected recovery history: %+v", history)
		}
	}
}

func TestRecoveryCandidateSkipsAmbiguityAndClosedCapsules(t *testing.T) {
	s, first, failed, passed := recoveryFixture(t)
	ctx := t.Context()
	failed.OperationID = "another-failure"
	second, err := s.CreateCapsule(ctx, "second", failed)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.recordRecoveryCandidate(ctx, "TEST", passed); err != nil {
		t.Fatal(err)
	}
	assertNoCandidate(t, s, first.ID)
	assertNoCandidate(t, s, second.ID)
	for _, id := range []string{first.ID, second.ID} {
		err := s.AppendCapsuleHistory(ctx, id, CapsuleHistoryEntry{
			Action: "dismissed", Origin: "user", PreviousStatus: CapsuleOpen, NewStatus: CapsuleDismissed,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.recordRecoveryCandidate(ctx, "TEST", passed); err != nil {
		t.Fatal(err)
	}
	assertNoCandidate(t, s, first.ID)
	assertNoCandidate(t, s, second.ID)
}

func TestRecoveryCandidateStorageFailurePreservesSuccessfulCommand(t *testing.T) {
	goPath, err := exec.LookPath("go")
	if err != nil || !filepath.IsAbs(goPath) {
		t.Skip("Go toolchain unavailable")
	}
	s, root := testStore(t), t.TempDir()
	repo := Repository{digest(root), root}
	for name, content := range map[string]string{
		"go.mod":  "module fixture.example/recovery\n\ngo 1.22\n",
		"main.go": "package recovery\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	failed := capsuleTestExecution(repo.ID, "failed-go-test")
	failed.Executable = goPath
	failed.StartedAt = time.Now().Add(-time.Minute)
	failed.FinishedAt = failed.StartedAt.Add(time.Second)
	c, err := s.CreateCapsule(t.Context(), "fixture failure", failed)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`CREATE TRIGGER reject_candidate BEFORE INSERT ON capsule_history
 WHEN NEW.action='recovery_candidate' BEGIN SELECT RAISE(ABORT,'private trigger error'); END`)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	var warnings []string
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	err = s.RecordCapturedExecution(ctx, repo, "TEST", "go test ./...",
		CaptureOptions{Warn: func(message string) { warnings = append(warnings, message) }},
		func(ctx context.Context) error { return RunGoTests(ctx, repo, &output) })
	if err != nil || !strings.Contains(output.String(), "fixture.example/recovery") ||
		len(warnings) != 1 || warnings[0] != "Radar could not save recovery candidate evidence." {
		t.Fatalf("result %v, output %q, warnings %v", err, &output, warnings)
	}
	assertNoCandidate(t, s, c.ID)
	rows, err := s.Events(ctx, Query{Repo: repo.ID, Limit: 10})
	if err != nil || len(rows) != 2 || rows[0].Kind != "TEST_PASSED" {
		t.Fatalf("passing Radar event lost: %+v, %v", rows, err)
	}
}
