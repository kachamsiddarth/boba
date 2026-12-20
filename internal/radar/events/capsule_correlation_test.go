package events

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const fixtureCompilerOutput = "# fixture.example/compiler\n./fault.go:3:15: undefined: missingSymbol\n"
const fixtureTestOutput = "--- FAIL: TestValue (0.01s)\n    value_test.go:42: got 10, want 12\nFAIL\nFAIL\tfixture.example/assertion\t0.010s\n"

func correlationExecution(root, repo, operation, kind string) CapsuleExecution {
	e := capsuleTestExecution(repo, operation)
	e.Executable = filepath.Join(root, "go")
	if kind == "build" {
		e.Arguments = []string{"build", "-mod=mod", "-o", filepath.Join(root, "fixture"), "."}
	}
	return e
}

func TestCapsuleRelationshipMigrationPreservesV3Evidence(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "private", "events.db")
	db, err := openDB(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(schema + capsuleSchema); err != nil {
		t.Fatal(err)
	}
	failed := capsuleTestExecution(digest("v3 checkout"), "original-failure")
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	at := failed.StartedAt.UnixMilli()
	if _, err := tx.Exec(`INSERT INTO capsules VALUES(?, ?, ?, 'OPEN', ?, ?, ?, NULL, '')`,
		"legacy-capsule", failed.RepositoryID, failed.OperationID, at, at, "legacy title"); err != nil {
		t.Fatal(err)
	}
	arguments, provenance, err := encodeCapsuleExecution(failed)
	if err != nil {
		t.Fatal(err)
	}
	if err := insertCapsuleExecution(ctx, tx, "legacy-capsule", failed, arguments, provenance); err != nil {
		t.Fatal(err)
	}
	if err := insertCapsuleHistory(ctx, tx, "legacy-capsule", failed.StartedAt, CapsuleHistoryEntry{
		Action: "created", Origin: "boba", OperationID: failed.OperationID, NewStatus: CapsuleOpen, Note: "legacy note",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO capsule_output VALUES(?,?,'stderr',?,0,1,'{}')`, "legacy-capsule", failed.OperationID, []byte("redacted output")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	capsule, err := s.Capsule(ctx, "legacy-capsule")
	if err != nil || capsule.Title != "legacy title" || capsule.Status != CapsuleOpen || capsule.OriginOperationID != failed.OperationID {
		t.Fatalf("capsule migration: %+v, %v", capsule, err)
	}
	executions, err := s.CapsuleExecutions(ctx, capsule.ID, 0, 10)
	if err != nil || len(executions) != 1 || executions[0].OperationID != failed.OperationID ||
		executions[0].Outcome != CapsuleExecutionFailed || !slices.Equal(executions[0].Arguments, failed.Arguments) {
		t.Fatalf("execution migration: %+v, %v", executions, err)
	}
	output, err := s.CapsuleOutput(ctx, capsule.ID, failed.OperationID, "stderr")
	if err != nil || !output.Redacted || string(output.Content) != "redacted output" {
		t.Fatalf("output migration: %+v, %v", output, err)
	}
	history, err := s.CapsuleHistory(ctx, capsule.ID, 0, 10)
	if err != nil || len(history) != 1 || history[0].OperationID != failed.OperationID || history[0].Note != "legacy note" {
		t.Fatalf("history migration: %+v, %v", history, err)
	}
	if rows, err := s.CapsuleRelationships(ctx, failed.RepositoryID, 0, 10); err != nil || len(rows) != 0 {
		t.Fatalf("new relationship table: %+v, %v", rows, err)
	}
}

func storeCorrelationFixture(t *testing.T, s *Store, e CapsuleExecution, stdout, stderr string, truncate bool) Capsule {
	t.Helper()
	c, err := s.CreateCapsule(t.Context(), "fixture failure", e)
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []CapsuleOutput{
		{Stream: "stdout", Content: []byte(stdout), Truncated: truncate},
		{Stream: "stderr", Content: []byte(stderr)},
	} {
		if err := s.StoreCapsuleOutput(t.Context(), c.ID, e.OperationID, out); err != nil {
			t.Fatal(err)
		}
	}
	c, err = s.Capsule(t.Context(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestFailureSignaturesNormalizeOnlyStableEvidence(t *testing.T) {
	base, _ := failureSignatures([]byte(fixtureTestOutput), nil)
	normalized := "[2026-01-11 12:34:00] debug token=[REDACTED] tmp=/tmp/run-123\n" +
		strings.NewReplacer("0.01s", "0.43s", "0.010s", "0.444s", "got 10", "\x1b[31mgot 10\x1b[0m",
			"value_test.go", "./value_test.go", "\n", "\r\n").Replace(fixtureTestOutput)
	got, _ := failureSignatures([]byte(normalized), nil)
	if len(base) != 1 || !slices.Equal(base, got) {
		t.Fatalf("volatile metadata changed identity: %v, %v", base, got)
	}
	for _, change := range [][2]string{
		{"TestValue", "TestAnother"}, {"fixture.example/assertion", "fixture.example/another"},
		{"got 10", "got 11"}, {"value_test.go:42", "value_test.go:43"}, {"value_test.go", "more/value_test.go"},
	} {
		changed, _ := failureSignatures([]byte(strings.ReplaceAll(fixtureTestOutput, change[0], change[1])), nil)
		if len(changed) != 1 || slices.Equal(changed, base) {
			t.Fatalf("lost distinguishing evidence %v: %v", change, changed)
		}
	}
	for _, insufficient := range []string{
		"exit status 1\ncommand failed\nbuild failed\ntest failed\nundefined\nerror\n",
		"# fixture.example/compiler\nfault.go:3:15: undefined\n",
		"# fixture.example/compiler\n../fault.go:3:15: undefined: missingSymbol\n",
		fixtureTestOutput + "FAIL\tfixture.example/another\t1.1s\n",
		strings.ReplaceAll(fixtureTestOutput, "got 10", "got token=opaque"),
		strings.ReplaceAll(fixtureTestOutput, "got 10", "got /tmp/run-123"),
		fixtureTestOutput + "panic: another failure\n",
	} {
		if got, _ := failureSignatures([]byte(insufficient), nil); len(got) != 0 {
			t.Fatalf("accepted insufficient or ambiguous output: %q", insufficient)
		}
	}
}

func TestCapsuleCorrelationRecurrenceIdentityAndBoundaries(t *testing.T) {
	root, repo := t.TempDir(), digest("correlation fixture")
	for _, tc := range []struct {
		name           string
		change         func(*CapsuleExecution)
		stdout, stderr string
		truncated      bool
		want           CapsuleRelationshipKind
	}{
		{name: "recurrence", stderr: fixtureCompilerOutput, want: CapsuleRecurrence},
		{name: "different checkout", stderr: fixtureCompilerOutput, change: func(e *CapsuleExecution) { e.RepositoryID = digest("other") }},
		{name: "different executable", stderr: fixtureCompilerOutput, change: func(e *CapsuleExecution) {
			e.Executable = filepath.Join(root, "other", "go")
		}},
		{name: "different directory", stderr: fixtureCompilerOutput, change: func(e *CapsuleExecution) { e.WorkingDirectory = "subdir" }},
		{name: "different flags", stderr: fixtureCompilerOutput, change: func(e *CapsuleExecution) { e.Arguments = slices.Delete(e.Arguments, 1, 2) }},
		{name: "different output path", stderr: fixtureCompilerOutput, change: func(e *CapsuleExecution) { e.Arguments[3] += "-other" }},
		{name: "different argument order", stderr: fixtureCompilerOutput, change: func(e *CapsuleExecution) {
			e.Arguments[1], e.Arguments[2] = e.Arguments[2], e.Arguments[1]
		}},
		{name: "different exit", stderr: fixtureCompilerOutput, change: func(e *CapsuleExecution) { code := 2; e.ExitCode = &code }},
		{name: "different diagnostic", stderr: strings.ReplaceAll(fixtureCompilerOutput, "missingSymbol", "otherSymbol")},
		{name: "same message different package", stderr: strings.ReplaceAll(fixtureCompilerOutput, "/compiler", "/different")},
		{name: "truncated stream", stderr: fixtureCompilerOutput, truncated: true},
		{name: "related", stderr: fixtureCompilerOutput, change: func(e *CapsuleExecution) {
			e.Arguments = []string{"test", "./..."}
		}, want: CapsuleRelated},
		{name: "ambiguous cross-kind", stderr: fixtureCompilerOutput + "./other.go:1:2: undefined: another\n", change: func(e *CapsuleExecution) {
			e.Arguments = []string{"test", "./..."}
		}},
		{name: "unrelated test assertion", stdout: fixtureTestOutput, change: func(e *CapsuleExecution) { e.Arguments = []string{"test", "./..."} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			first := correlationExecution(root, repo, "first", "build")
			c := storeCorrelationFixture(t, s, first, "", fixtureCompilerOutput, false)
			next := correlationExecution(root, repo, "different-operation", "build")
			next.StartedAt, next.FinishedAt = first.StartedAt.Add(time.Hour), first.FinishedAt.Add(time.Hour)
			next.Branch, next.Commit, next.DirtyState = "feature", strings.Repeat("b", 40), CapsuleClean
			if tc.change != nil {
				tc.change(&next)
			}
			other := storeCorrelationFixture(t, s, next, tc.stdout, tc.stderr, tc.truncated)
			result, err := s.CorrelateCapsule(t.Context(), c.ID)
			if err != nil || result.LimitReached {
				t.Fatalf("correlation: %+v, %v", result, err)
			}
			rows, err := s.CapsuleRelationships(t.Context(), repo, 0, 10)
			if tc.want == "" {
				if err != nil || len(rows) != 0 {
					t.Fatalf("unexpected relationship: %+v, %v", rows, err)
				}
				return
			}
			if err != nil || len(rows) != 1 || rows[0].Kind != tc.want || len(rows[0].Evidence.Signatures) != 1 ||
				!slices.Contains(rows[0].Evidence.Different, "revision") || len(result.Decisions) != 1 ||
				result.Decisions[0].OtherCapsuleID != other.ID || !reflect.DeepEqual(result.Decisions[0].Relationship, &rows[0]) {
				t.Fatalf("relationship: %+v, result %+v, error %v", rows, result, err)
			}
		})
	}
}

func TestCapsuleCorrelationPersistsOnceAcrossStores(t *testing.T) {
	ctx, s := t.Context(), testStore(t)
	root, repo := t.TempDir(), digest("same checkout")
	a := storeCorrelationFixture(t, s, correlationExecution(root, repo, "failure-a", "test"), fixtureTestOutput, "", false)
	b := storeCorrelationFixture(t, s, correlationExecution(root, repo, "failure-b", "test"), fixtureTestOutput, "", false)
	second, err := Open(ctx, s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	start := make(chan struct{})
	errs := make(chan error, 2)
	for i, store := range []*Store{s, second} {
		source := []string{a.ID, b.ID}[i]
		go func() {
			<-start
			_, err := store.CorrelateCapsule(ctx, source)
			errs <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	initial, err := s.CapsuleRelationships(ctx, repo, 0, 10)
	if err != nil || len(initial) != 1 || initial[0].LeftCapsuleID >= initial[0].RightCapsuleID {
		t.Fatalf("concurrent relationships: %+v, %v", initial, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.CorrelateCapsule(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := reopened.CapsuleRelationships(ctx, repo, 0, 10)
	if err != nil || !reflect.DeepEqual(rows, initial) {
		t.Fatalf("reopened evidence: %+v, %v", rows, err)
	}
	if rows, err := reopened.CapsuleRelationships(ctx, repo, initial[0].ID, 10); err != nil || len(rows) != 0 {
		t.Fatalf("cursor repeated a result: %+v, %v", rows, err)
	}
	if rows, err := reopened.CapsuleRelationships(ctx, digest("other"), 0, 10); err != nil || len(rows) != 0 {
		t.Fatalf("leaked relationships across repositories: %+v, %v", rows, err)
	}
	if c, err := reopened.Capsule(ctx, a.ID); err != nil || c != a {
		t.Fatalf("correlation altered capsule: %+v, %v", c, err)
	}
}

func TestCapsuleRelationshipForeignKeysAndCanonicalPair(t *testing.T) {
	s, ctx := testStore(t), t.Context()
	root, repo := t.TempDir(), digest("checkout")
	a := storeCorrelationFixture(t, s, correlationExecution(root, repo, "a", "test"), fixtureTestOutput, "", false)
	b := storeCorrelationFixture(t, s, correlationExecution(root, repo, "b", "test"), fixtureTestOutput, "", false)
	if a.ID > b.ID {
		a, b = b, a
	}
	for _, wrong := range []struct{ repo, left, right, leftOp, rightOp string }{
		{digest("other"), a.ID, b.ID, a.OriginOperationID, b.OriginOperationID},
		{repo, a.ID, b.ID, b.OriginOperationID, a.OriginOperationID},
		{repo, a.ID, "zzzz", a.OriginOperationID, "missing"},
	} {
		_, err := s.db.Exec(`INSERT INTO capsule_relationships(repo,left_capsule,right_capsule,left_operation,right_operation,kind,reason,evidence,created_at)
 VALUES(?,?,?,?,?,'related','fixture','{}',0)`, wrong.repo, wrong.left, wrong.right, wrong.leftOp, wrong.rightOp)
		var sqlErr *sqlite.Error
		if !errors.As(err, &sqlErr) || sqlErr.Code() != sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
			t.Fatalf("invalid relationship did not fail its foreign key: %v", err)
		}
	}
	_, err := s.db.Exec(`INSERT INTO capsule_relationships(repo,left_capsule,right_capsule,left_operation,right_operation,kind,reason,evidence,created_at)
 VALUES(?,?,?,?,?,'related','fixture','{}',0)`, repo, b.ID, a.ID, b.OriginOperationID, a.OriginOperationID)
	var sqlErr *sqlite.Error
	if !errors.As(err, &sqlErr) || sqlErr.Code() != sqlite3.SQLITE_CONSTRAINT_CHECK {
		t.Fatalf("reversed relationship was not rejected: %v", err)
	}
	if _, err := s.CorrelateCapsule(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
}

func TestCapsuleCorrelationBoundsCandidatePage(t *testing.T) {
	s, root, repo := testStore(t), t.TempDir(), digest("checkout")
	source := storeCorrelationFixture(t, s, correlationExecution(root, repo, "source", "test"), fixtureTestOutput, "", false)
	for i := range maxCorrelationCandidates + 1 {
		if _, err := s.CreateCapsule(t.Context(), "no output", correlationExecution(root, repo, "op-"+strconv.Itoa(i), "test")); err != nil {
			t.Fatal(err)
		}
	}
	result, err := s.CorrelateCapsule(t.Context(), source.ID)
	if err != nil || len(result.Decisions) != maxCorrelationCandidates || !result.LimitReached {
		t.Fatalf("candidate bound: %+v, %v", result, err)
	}
}

func TestFailedCommandCorrelatesAndPreservesResultWhenRelationshipWriteFails(t *testing.T) {
	goPath, err := exec.LookPath("go")
	if err != nil || !filepath.IsAbs(goPath) {
		t.Skip("Go toolchain unavailable")
	}
	s, root := testStore(t), t.TempDir()
	repo := Repository{digest(root), root}
	for name, contents := range map[string]string{
		"go.mod":   "module fixture.example/compiler\n\ngo 1.22\n",
		"fault.go": "package fixture\n\nvar Broken = missingSymbol\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	for run := range 3 {
		if run == 2 {
			_, err := s.db.Exec(`CREATE TRIGGER reject_correlation BEFORE INSERT ON capsule_relationships
    BEGIN SELECT RAISE(ABORT,'private trigger error'); END`)
			if err != nil {
				t.Fatal(err)
			}
		}
		var output bytes.Buffer
		var warnings []string
		var commandErr error
		err := s.RecordCapturedExecution(ctx, repo, "TEST", "go test ./...",
			CaptureOptions{Warn: func(message string) { warnings = append(warnings, message) }},
			func(ctx context.Context) error { commandErr = RunGoTests(ctx, repo, &output); return commandErr })
		var exit *exec.ExitError
		if err != commandErr || !errors.As(err, &exit) || exit.ExitCode() != 1 ||
			!strings.Contains(output.String(), "undefined: missingSymbol") {
			t.Fatalf("run %d result: %v, output %q", run, err, &output)
		}
		if run == 2 && (len(warnings) != 2 || warnings[1] != "Radar could not save Bug Capsule relationships.") {
			t.Fatalf("unsanitized or missing warning: %v", warnings)
		}
	}
	rows, err := s.CapsuleRelationships(ctx, repo.ID, 0, 10)
	if err != nil || len(rows) != 1 || rows[0].Kind != CapsuleRecurrence {
		t.Fatalf("automatic correlation and rollback: %+v, %v", rows, err)
	}
	capsules, err := s.Capsules(ctx, CapsuleQuery{RepositoryID: repo.ID, Limit: 10})
	if err != nil || len(capsules) != 3 {
		t.Fatalf("relationship error prevented capture: %+v, %v", capsules, err)
	}
	for _, c := range capsules {
		stderr, err := s.CapsuleOutput(ctx, c.ID, c.OriginOperationID, "stderr")
		if err != nil || c.Status != CapsuleOpen || !bytes.Contains(stderr.Content, []byte("undefined: missingSymbol")) {
			t.Fatalf("altered failure evidence: %+v %q %v", c, stderr.Content, err)
		}
	}
}
