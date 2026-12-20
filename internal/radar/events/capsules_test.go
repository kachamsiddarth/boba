package events

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func legacyCapsuleTestStore(t *testing.T, version int) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private", "events.db")
	db, err := openDB(path, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	legacy := schema
	if version == 1 {
		legacy = strings.Replace(legacy, ",\n last_cycle TEXT NOT NULL DEFAULT '{}'", "", 1)
		legacy = strings.Replace(legacy, "user_version=2", "user_version=1", 1)
	}
	if _, err := db.Exec(legacy); err != nil {
		t.Fatal(err)
	}
	return &Store{db: db, path: path, now: time.Now}
}

func TestCapsuleTransitionRollsBackWhenHistoryInsertFails(t *testing.T) {
	s := testStore(t)
	c := createTestCapsule(t, s, digest("lifecycle fixture"), "failure")
	ctx := t.Context()
	current, revision, err := s.CapsuleLifecycleState(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER reject_lifecycle BEFORE INSERT ON capsule_history
 WHEN NEW.action='resolve' BEGIN SELECT RAISE(ABORT, 'history unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	err = s.TransitionCapsule(ctx, c.ID, CapsuleHistoryEntry{PreviousStatus: current, NewStatus: CapsuleResolved,
		Action: "resolve", Origin: "user", Note: "resolution note"}, revision)
	if !errors.Is(err, ErrStore) {
		t.Fatalf("expected history write failure, got %v", err)
	}
	actual, err := s.Capsule(ctx, c.ID)
	if err != nil || actual != c {
		t.Fatalf("partially committed capsule: %+v, %v", actual, err)
	}
	history, err := s.CapsuleTimeline(ctx, c.ID, 0, 10)
	if err != nil || len(history) != 1 || history[0].Action != "created" {
		t.Fatalf("partially committed history: %+v, %v", history, err)
	}
}

func capsuleTestExecution(repo, operation string) CapsuleExecution {
	start := time.Date(2026, 10, 16, 12, 0, 0, 12000000, time.UTC)
	exit := 1
	return CapsuleExecution{
		RepositoryID: repo, OperationID: operation, Executable: "go", Arguments: []string{"test", "./..."},
		WorkingDirectory: ".", StartedAt: start, FinishedAt: start.Add(time.Second),
		Outcome: CapsuleExecutionFailed, ExitCode: &exit, Commit: strings.Repeat("a", 40), Branch: "main",
		DirtyState: CapsuleDirty, Provenance: []byte(`{"os":"windows","go":"1.27"}`),
	}
}

func createTestCapsule(t *testing.T, store *Store, repo, op string) Capsule {
	t.Helper()
	got, err := store.CreateCapsule(t.Context(), "test failed", capsuleTestExecution(repo, op))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestCapsuleMigrationsPreserveRadarData(t *testing.T) {
	for _, version := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			ctx := t.Context()
			var s *Store
			if version == 0 {
				s = testStore(t)
			} else {
				legacy := legacyCapsuleTestStore(t, version)
				now := time.Now()
				if err := legacy.append(ctx, "repo", []Event{row("repo", "TEST_FAILED", "failure", "abc", now, Metadata{})},
					&Snapshot{Head: "abc", Sequence: 4}); err != nil {
					t.Fatal(err)
				}
				if _, err := legacy.db.Exec("INSERT INTO findings VALUES('finding','repo',?,'test','OPEN','{}')", now.UnixMilli()); err != nil {
					t.Fatal(err)
				}
				if _, err := legacy.db.Exec("INSERT INTO monitor(singleton,instance,heartbeat,stop,paused,git,execution,unavailable) VALUES(1,'peer',?,0,0,1,1,2)",
					now.UnixMilli()); err != nil {
					t.Fatal(err)
				}
				if err := legacy.Close(); err != nil {
					t.Fatal(err)
				}
				var err error
				s, err = Open(ctx, legacy.path)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				events, err := s.Events(ctx, Query{Limit: 1})
				if err != nil || len(events) != 1 || events[0].Kind != "TEST_FAILED" {
					t.Fatalf("event history changed: %+v %v", events, err)
				}
				if finding, err := s.Findings(ctx, "repo", "OPEN", "", 1); err != nil || len(finding) != 1 {
					t.Fatalf("finding history changed: %+v %v", finding, err)
				}
				if snapshot, err := s.snapshot(ctx, "repo"); err != nil || snapshot.Sequence != 4 {
					t.Fatalf("snapshot changed: %+v %v", snapshot, err)
				}
				if health, err := s.Health(ctx); err != nil || health.Unavailable != 2 {
					t.Fatalf("monitor changed: %+v %v", health, err)
				}
			}
			var schemaVersion, foreignKeys int
			if err := s.db.QueryRow("PRAGMA user_version").Scan(&schemaVersion); err != nil || schemaVersion != 4 {
				t.Fatalf("schema = %d: %v", schemaVersion, err)
			}
			if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
				t.Fatalf("foreign keys = %d: %v", foreignKeys, err)
			}
			createTestCapsule(t, s, digest("repo"), "migration")
		})
	}
}

func TestCapsuleReopenPreservesEvidenceAndHistory(t *testing.T) {
	s := testStore(t)
	ctx, repo := t.Context(), digest("repo")
	original := createTestCapsule(t, s, repo, "failure")
	duplicate, err := s.CreateCapsule(ctx, "retry title", capsuleTestExecution(repo, "failure"))
	if err != nil || duplicate != original {
		t.Fatalf("duplicate changed the capsule: %+v %v", duplicate, err)
	}
	if _, err := s.CreateCapsule(ctx, "", capsuleTestExecution(digest("other"), "failure")); !errors.Is(err, ErrCapsuleConflict) {
		t.Fatalf("operation accepted in another repository: %v", err)
	}
	attempt := capsuleTestExecution(repo, "attempt")
	exit := 0
	attempt.Outcome, attempt.ExitCode = CapsuleExecutionPassed, &exit
	if err := s.LinkCapsuleExecution(ctx, original.ID, attempt); err != nil {
		t.Fatal(err)
	}
	if err := s.LinkCapsuleExecution(ctx, original.ID, attempt); !errors.Is(err, ErrCapsuleConflict) {
		t.Fatalf("duplicate attempt: %v", err)
	}
	output := CapsuleOutput{Stream: "stderr", Content: []byte("[redacted]"), Redacted: true, Truncated: true, Metadata: []byte(`{"format":"text"}`)}
	if err := s.StoreCapsuleOutput(ctx, original.ID, "failure", output); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreCapsuleOutput(ctx, original.ID, "failure", CapsuleOutput{Stream: "stdout"}); err != nil {
		t.Fatal(err)
	}
	entry := CapsuleHistoryEntry{PreviousStatus: CapsuleOpen, NewStatus: CapsuleResolved, Action: "resolve",
		Origin: "user", Note: "Verified passing attempt", OperationID: "attempt", Evidence: "matching test invocation"}
	if err := s.AppendCapsuleHistory(ctx, original.ID, entry); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendCapsuleHistory(ctx, original.ID, entry); !errors.Is(err, ErrCapsuleConflict) {
		t.Fatalf("accepted stale previous state: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	s = reopened
	if capsule, err := s.Capsule(ctx, original.ID); err != nil || capsule.Status != CapsuleResolved ||
		capsule.ResolvedAt == nil || capsule.ResolutionReason != entry.Note {
		t.Fatalf("capsule: %+v %v", capsule, err)
	}
	executions, err := s.CapsuleExecutions(ctx, original.ID, 0, 1)
	if err != nil || len(executions) != 1 || executions[0].OperationID != "attempt" ||
		executions[0].ExitCode == nil || *executions[0].ExitCode != 0 {
		t.Fatalf("execution page: %+v %v", executions, err)
	}
	executions, err = s.CapsuleExecutions(ctx, original.ID, executions[0].ID, 1)
	if err != nil || len(executions) != 1 || executions[0].OperationID != "failure" ||
		string(executions[0].Provenance) != string(attempt.Provenance) || !executions[0].StartedAt.Equal(attempt.StartedAt) ||
		strings.Join(executions[0].Arguments, " ") != "test ./..." || executions[0].DirtyState != CapsuleDirty {
		t.Fatalf("original execution: %+v %v", executions, err)
	}
	if stored, err := s.CapsuleOutput(ctx, original.ID, "failure", "stderr"); err != nil ||
		string(stored.Content) != string(output.Content) || !stored.Redacted || !stored.Truncated ||
		string(stored.Metadata) != string(output.Metadata) {
		t.Fatalf("stderr: %+v %v", stored, err)
	}
	if stored, err := s.CapsuleOutput(ctx, original.ID, "failure", "stdout"); err != nil || len(stored.Content) != 0 {
		t.Fatalf("stdout: %+v %v", stored, err)
	}
	history, err := s.CapsuleHistory(ctx, original.ID, 0, 1)
	if err != nil || len(history) != 1 || history[0].OperationID != "attempt" || history[0].Evidence != entry.Evidence {
		t.Fatalf("history: %+v %v", history, err)
	}
	if older, err := s.CapsuleHistory(ctx, original.ID, history[0].ID, 1); err != nil || len(older) != 1 ||
		older[0].Action != "created" || older[0].OperationID != "failure" {
		t.Fatalf("creation history: %+v %v", older, err)
	}
}

func TestCapsuleQueryFiltersAndStableCursor(t *testing.T) {
	s := testStore(t)
	now := time.Now()
	s.now = func() time.Time { return now }
	repo := digest("repo")
	createTestCapsule(t, s, repo, "first")
	createTestCapsule(t, s, repo, "second")
	dismissed := createTestCapsule(t, s, repo, "dismissed")
	createTestCapsule(t, s, digest("other"), "other")
	if err := s.AppendCapsuleHistory(t.Context(), dismissed.ID, CapsuleHistoryEntry{
		Action: "dismiss", Origin: "user", PreviousStatus: CapsuleOpen, NewStatus: CapsuleDismissed,
	}); err != nil {
		t.Fatal(err)
	}
	q := CapsuleQuery{RepositoryID: repo, Status: CapsuleOpen, Limit: 1}
	first, err := s.Capsules(t.Context(), q)
	if err != nil || len(first) != 1 || first[0].RepositoryID != repo || first[0].Status != CapsuleOpen {
		t.Fatalf("first page: %+v %v", first, err)
	}
	q.Before = &CapsuleCursor{CreatedAt: first[0].CreatedAt, ID: first[0].ID}
	older, err := s.Capsules(t.Context(), q)
	if err != nil || len(older) != 1 || older[0].ID >= first[0].ID || older[0].RepositoryID != repo || older[0].Status != CapsuleOpen {
		t.Fatalf("second page: %+v %v", older, err)
	}
	q.Before = &CapsuleCursor{CreatedAt: older[0].CreatedAt, ID: older[0].ID}
	if empty, err := s.Capsules(t.Context(), q); err != nil || len(empty) != 0 {
		t.Fatalf("unexpected third page: %+v %v", empty, err)
	}
}

func TestCapsuleRetentionKeepsLinksAndEvidence(t *testing.T) {
	s := testStore(t)
	ctx, repo := t.Context(), digest("repo")
	c := createTestCapsule(t, s, repo, "failure")
	event := row(repo, "TEST_FAILED", "pruned", "abc", time.Now().Add(-72*time.Hour), Metadata{})
	if err := s.append(ctx, repo, []Event{event}, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Events(ctx, Query{Limit: 1})
	if err != nil || len(rows) != 1 {
		t.Fatalf("event: %+v %v", rows, err)
	}
	if err := s.LinkCapsuleEvent(ctx, c.ID, rows[0].ID, "origin"); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreCapsuleOutput(ctx, c.ID, "failure", CapsuleOutput{Stream: "stderr", Content: []byte("evidence")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE capsule_event_links SET event_id=999999 WHERE capsule_id=?", c.ID); err == nil {
		t.Fatal("foreign key accepted orphaned link")
	}
	if _, err := s.db.Exec("UPDATE capsule_output SET operation='missing' WHERE capsule_id=?", c.ID); err == nil {
		t.Fatal("foreign key accepted orphaned output")
	}
	if err := s.prune(ctx, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	links, err := s.CapsuleEventLinks(ctx, c.ID, 0, 10)
	if err != nil || len(links) != 1 || links[0].EventID != nil || links[0].Fingerprint != event.Fingerprint {
		t.Fatalf("pruned link lost its identity: %+v %v", links, err)
	}
	if out, err := s.CapsuleOutput(ctx, c.ID, "failure", "stderr"); err != nil || string(out.Content) != "evidence" {
		t.Fatalf("pruned capsule output: %+v %v", out, err)
	}
	if kept, err := s.Capsule(ctx, c.ID); err != nil || kept.OriginOperationID != "failure" {
		t.Fatalf("pruned capsule: %+v %v", kept, err)
	}
}

func TestCapsuleWritesRollBack(t *testing.T) {
	s := testStore(t)
	repo := digest("repo")
	ctx := t.Context()
	if _, err := s.db.Exec("CREATE TRIGGER reject_history BEFORE INSERT ON capsule_history BEGIN SELECT RAISE(ABORT,'reject'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateCapsule(ctx, "", capsuleTestExecution(repo, "rollback")); !errors.Is(err, ErrStore) {
		t.Fatalf("failed creation: %v", err)
	}
	for _, table := range []string{"capsules", "capsule_executions", "capsule_history"} {
		var rows int
		if err := s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("partial rows in %s: %d %v", table, rows, err)
		}
	}
}

func TestCapsuleOutputAndTotalBudget(t *testing.T) {
	s := testStore(t)
	repo := digest("repo")
	ctx := t.Context()
	c := createTestCapsule(t, s, repo, "failure")
	if err := s.StoreCapsuleOutput(ctx, c.ID, "failure", CapsuleOutput{Stream: "stderr",
		Content: make([]byte, MaxCapsuleStreamBytes+1)}); !errors.Is(err, ErrCapsuleLimit) {
		t.Fatalf("oversized stream: %v", err)
	}
	if err := s.StoreCapsuleOutput(ctx, c.ID, "failure", CapsuleOutput{Stream: "stderr",
		Content: make([]byte, MaxCapsuleStreamBytes)}); err != nil {
		t.Fatal(err)
	}
	// Seed bounded attempts and output so the remaining quota is less than one stream.
	_, err := s.db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<252)
 INSERT INTO capsule_executions(capsule_id,operation,executable,arguments,directory,started_at,finished_at,outcome,exit_code,commit_sha,branch,dirty_state,provenance)
 SELECT ?,printf('fixture%03d',i),'go','[]','.',0,1,'FAILED',1,'','','unknown','{}' FROM n`, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := s.db.Exec(`INSERT INTO capsule_output(capsule_id,operation,stream,content,truncated,redacted,metadata)
 SELECT capsule_id,operation,'stderr',zeroblob(?),0,0,'{}' FROM capsule_executions
 WHERE capsule_id=? AND operation LIKE 'fixture%'`, MaxCapsuleStreamBytes, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := seeded.RowsAffected(); err != nil || n != 252 {
		t.Fatalf("expected full fixture output: %d rows, %v", n, err)
	}
	if err := s.AppendCapsuleHistory(ctx, c.ID, CapsuleHistoryEntry{Action: "quota_probe", Origin: "test"}); err != nil {
		t.Fatalf("fixture should leave room for small writes: %v", err)
	}
	if err := s.StoreCapsuleOutput(ctx, c.ID, "failure", CapsuleOutput{Stream: "stdout",
		Content: make([]byte, MaxCapsuleStreamBytes)}); !errors.Is(err, ErrCapsuleLimit) {
		t.Fatalf("store quota: %v", err)
	}
	if _, err := s.CapsuleOutput(ctx, c.ID, "failure", "stdout"); !errors.Is(err, ErrCapsuleNotFound) {
		t.Fatalf("quota failure persisted output: %v", err)
	}
}

func TestCapsuleConcurrentCreation(t *testing.T) {
	first := testStore(t)
	second, err := Open(t.Context(), first.path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	input := capsuleTestExecution(digest("repo"), "concurrent")
	start := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	created := make(chan Capsule, 2)
	failures := make(chan error, 2)
	for _, s := range []*Store{first, second} {
		wg.Go(func() {
			<-start
			c, err := s.CreateCapsule(ctx, "", input)
			if err != nil {
				failures <- err
				return
			}
			created <- c
		})
	}
	close(start)
	wg.Wait()
	close(failures)
	close(created)
	for err := range failures {
		t.Fatal(err)
	}
	a, b := <-created, <-created
	if a.ID == "" || a != b {
		t.Fatalf("concurrent requests returned distinct capsules: %+v %+v", a, b)
	}
	if history, err := first.CapsuleHistory(ctx, a.ID, 0, 10); err != nil || len(history) != 1 {
		t.Fatalf("duplicate creation history: %+v %v", history, err)
	}
}

func TestCapsuleConcurrentCombinedQuota(t *testing.T) {
	for _, tc := range []struct {
		name          string
		streamBytes   int
		wantCommitted int
	}{
		{"both_full_streams_exceed_remaining_quota", MaxCapsuleStreamBytes, 0},
		{"each_stream_fits_but_the_pair_does_not", 5 << 10, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := testStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			capsule := createTestCapsule(t, first, digest("repo"), "failure")
			if _, err := first.db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (
 VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<252
 )
 INSERT INTO capsule_executions(capsule_id,operation,executable,arguments,directory,started_at,finished_at,outcome,exit_code,commit_sha,branch,dirty_state,provenance)
 SELECT ?,printf('fixture%03d',i),'go','[]','.',0,1,'FAILED',1,'','','unknown','{}' FROM n`, capsule.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := first.db.ExecContext(ctx, `INSERT INTO capsule_output(capsule_id,operation,stream,content,truncated,redacted,metadata)
 SELECT capsule_id,operation,'stderr',zeroblob(?),0,0,'{}' FROM capsule_executions
 WHERE capsule_id=? AND operation LIKE 'fixture%'`, MaxCapsuleStreamBytes, capsule.ID); err != nil {
				t.Fatal(err)
			}
			// The padding leaves both streams on the originating execution free.
			if err := first.StoreCapsuleOutput(ctx, capsule.ID, "fixture001", CapsuleOutput{
				Stream: "stdout", Content: make([]byte, MaxCapsuleStreamBytes),
			}); err != nil {
				t.Fatalf("quota fixture exceeded the budget: %v", err)
			}
			second, err := Open(ctx, first.path)
			if err != nil {
				t.Fatal(err)
			}
			defer second.Close()

			type result struct {
				stream string
				err    error
			}
			start := make(chan struct{})
			ready := make(chan struct{}, 2)
			results := make(chan result, 2)
			for _, writer := range []struct {
				store  *Store
				stream string
			}{{first, "stdout"}, {second, "stderr"}} {
				go func() {
					ready <- struct{}{}
					<-start
					err := writer.store.StoreCapsuleOutput(ctx, capsule.ID, "failure", CapsuleOutput{
						Stream: writer.stream, Content: make([]byte, tc.streamBytes),
					})
					results <- result{writer.stream, err}
				}()
			}
			<-ready
			<-ready
			close(start)

			completed := []result{<-results, <-results}
			committed := 0
			for _, operation := range completed {
				stored, readErr := second.CapsuleOutput(ctx, capsule.ID, "failure", operation.stream)
				switch {
				case operation.err == nil:
					committed++
					if readErr != nil || len(stored.Content) != tc.streamBytes {
						t.Fatalf("%s successful output: %d bytes, %v", operation.stream, len(stored.Content), readErr)
					}
				case !errors.Is(operation.err, ErrCapsuleLimit):
					t.Fatalf("%s write failed for a reason other than quota: %v", operation.stream, operation.err)
				case !errors.Is(readErr, ErrCapsuleNotFound):
					t.Fatalf("%s rejected output left a partial record: %v", operation.stream, readErr)
				}
			}
			if committed != tc.wantCommitted {
				t.Fatalf("committed %d streams, want %d", committed, tc.wantCommitted)
			}
			tx, err := second.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := commitCapsuleWrite(ctx, tx); err != nil {
				t.Fatalf("committed data exceeded the shared quota: %v", err)
			}
			for _, reader := range []*Store{first, second} {
				if stored, err := reader.Capsule(ctx, capsule.ID); err != nil || stored.OriginOperationID != "failure" {
					t.Fatalf("capsule was unreadable after concurrent writes: %+v %v", stored, err)
				}
				var count, bytes int
				err := reader.db.QueryRowContext(ctx, `SELECT count(*),sum(length(content))
 FROM capsule_output WHERE capsule_id=?`, capsule.ID).Scan(&count, &bytes)
				if err != nil || count != 253+committed || bytes != 253*MaxCapsuleStreamBytes+committed*tc.streamBytes {
					t.Fatalf("persisted output changed unexpectedly: %d rows, %d bytes, %v", count, bytes, err)
				}
			}
		})
	}
}

func TestCapsuleForeignKeysAcrossStores(t *testing.T) {
	first := testStore(t)
	ctx := t.Context()
	second, err := Open(ctx, first.path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	repo := digest("repo")
	capsule := createTestCapsule(t, first, repo, "failure")
	event := row(repo, "TEST_FAILED", "failure-event", "abc", time.Now(), Metadata{})
	if err := first.append(ctx, repo, []Event{event}, nil); err != nil {
		t.Fatal(err)
	}
	events, err := first.Events(ctx, Query{Limit: 1})
	if err != nil || len(events) != 1 {
		t.Fatalf("fixture event: %+v %v", events, err)
	}

	for _, connection := range []struct {
		name   string
		store  *Store
		stream string
	}{{"first", first, "stdout"}, {"second", second, "stderr"}} {
		t.Run(connection.name, func(t *testing.T) {
			for _, orphan := range []struct {
				name, statement string
				args            []any
			}{
				{"execution_without_capsule", `INSERT INTO capsule_executions
 (capsule_id,operation,executable,arguments,directory,started_at,finished_at,outcome,exit_code,commit_sha,branch,dirty_state,provenance)
 VALUES(?,'orphan','go','[]','.',0,1,'FAILED',1,'','','unknown','{}')`, []any{"missing"}},
				{"output_without_execution", `INSERT INTO capsule_output
 (capsule_id,operation,stream,content,truncated,redacted,metadata)
 VALUES(?,'orphan','stdout',zeroblob(1),0,0,'{}')`, []any{capsule.ID}},
				{"link_without_event", `INSERT INTO capsule_event_links(capsule_id,event_id,fingerprint,role)
 VALUES(?,?,?,'orphan')`, []any{capsule.ID, events[0].ID + 1, event.Fingerprint}},
				{"link_without_capsule", `INSERT INTO capsule_event_links(capsule_id,event_id,fingerprint,role)
 VALUES(?,?,?,'orphan')`, []any{"missing", events[0].ID, event.Fingerprint}},
			} {
				t.Run(orphan.name, func(t *testing.T) {
					// Exercise SQLite directly so storage API validation cannot mask a disabled pragma.
					_, err := connection.store.db.ExecContext(ctx, orphan.statement, orphan.args...)
					var sqliteErr *sqlite.Error
					if !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
						t.Fatalf("expected a SQLite foreign-key rejection, got %v", err)
					}
				})
			}
			attempt := capsuleTestExecution(repo, connection.name)
			if err := connection.store.LinkCapsuleExecution(ctx, capsule.ID, attempt); err != nil {
				t.Fatal(err)
			}
			if err := connection.store.StoreCapsuleOutput(ctx, capsule.ID, attempt.OperationID, CapsuleOutput{
				Stream: connection.stream, Content: []byte(connection.name),
			}); err != nil {
				t.Fatal(err)
			}
			if err := connection.store.LinkCapsuleEvent(ctx, capsule.ID, events[0].ID, connection.name); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, reader := range []*Store{first, second} {
		executions, err := reader.CapsuleExecutions(ctx, capsule.ID, 0, 10)
		if err != nil || len(executions) != 3 {
			t.Fatalf("expected origin and two valid attempts: %+v %v", executions, err)
		}
		links, err := reader.CapsuleEventLinks(ctx, capsule.ID, 0, 10)
		if err != nil || len(links) != 2 {
			t.Fatalf("expected two valid event links: %+v %v", links, err)
		}
		for _, link := range links {
			if link.EventID == nil || *link.EventID != events[0].ID || link.Fingerprint != event.Fingerprint {
				t.Fatalf("invalid persisted link: %+v", link)
			}
		}
		for i, op := range []string{"first", "second"} {
			output, err := reader.CapsuleOutput(ctx, capsule.ID, op, []string{"stdout", "stderr"}[i])
			if err != nil || string(output.Content) != op {
				t.Fatalf("valid output from %s was unreadable: %q %v", op, output.Content, err)
			}
		}
	}
}
