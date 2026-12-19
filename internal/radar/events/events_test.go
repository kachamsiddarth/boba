package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boba/internal/config"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "private", "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func row(repo, kind, key, sha string, at time.Time, data Metadata) Event {
	return Event{Repo: repo, Kind: kind, Source: "git", Branch: "main", Commit: sha, At: at, Fingerprint: digest(key), Data: data}
}

func TestEventStore(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	now := time.Now().UTC()
	repo := digest("test")
	a := row(repo, "GIT_COMMIT", "one", "abc", now.Add(-48*time.Hour), Metadata{})
	b := row(repo, "WORKTREE_CHANGED", "two", "abc", now, Metadata{})
	if err := s.append(ctx, repo, []Event{a, a, b}, &Snapshot{Head: "abc", Sequence: 1}); err != nil {
		t.Fatal(err)
	}
	bad := row(repo, "TEST_FAILED", "bad", "abc", now, Metadata{Outcome: strings.Repeat("a", maxMetadata)})
	if err := s.append(ctx, repo, []Event{row(repo, "GIT_COMMIT", "rolled", "aaa", now, Metadata{}), bad}, &Snapshot{Head: "invalid"}); err == nil {
		t.Fatal("oversize batch was committed")
	}
	if snap, err := s.snapshot(ctx, repo); err != nil || snap.Head != "abc" {
		t.Fatal(snap, err)
	}
	first, err := s.Events(ctx, Query{Repo: repo, Limit: 1})
	if err != nil || len(first) != 1 || first[0].Fingerprint != b.Fingerprint {
		t.Fatal(first, err)
	}
	second, err := s.Events(ctx, Query{Before: first[0].ID, Limit: 2})
	if err != nil || len(second) != 1 || second[0].Fingerprint != a.Fingerprint {
		t.Fatal(second, err)
	}
	s.now = func() time.Time { return now }
	if err := s.prune(ctx, 24*time.Hour); err != nil {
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
	left, err := reopened.Events(ctx, Query{Limit: 10})
	if err != nil || len(left) != 1 || left[0].Fingerprint != b.Fingerprint {
		t.Fatal(left, err)
	}
}

func TestMigrationRejectsForeignDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owned", "foreign.db")
	db, err := openDB(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE other(value TEXT)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(t.Context(), path); !errors.Is(err, ErrStore) {
		t.Fatal(err)
	}
	db, err = openDB(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("INSERT INTO other VALUES('still here')"); err != nil {
		t.Fatal(err)
	}
}

func TestEventStoreRefusesOrdinarySharedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ordinary")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), filepath.Join(dir, "events.db")); !errors.Is(err, ErrStore) {
		t.Fatalf("unprotected event directory accepted: %v", err)
	}
}

func fixtureGit(t *testing.T) Repository {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.name", "Radar fixture")
	runGit(t, root, "config", "user.email", "fixture@example.invalid")
	writeGitFile(t, root, "notes.md", "initial\n")
	runGit(t, root, "add", "notes.md")
	runGit(t, root, "commit", "-m", "initial fixture commit")
	return Repository{digest(root), root}
}

func runGit(t *testing.T, path string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = path
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture Git %v: %v %s", args, err, b)
	}
}

func writeGitFile(t *testing.T, root, path, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestGitCollectorReconcilesAndDoesNotDuplicate(t *testing.T) {
	s := testStore(t)
	repo := fixtureGit(t)
	runGit(t, repo.Path, "config", "branch.main.vscode-merge-base", "origin/main")
	runGit(t, repo.Path, "config", "branch.feature/topic.v2.vscode-merge-base", "origin/main")
	ctx := t.Context()
	scan := func() {
		t.Helper()
		if err := s.Collect(ctx, repo); err != nil {
			t.Fatal(err)
		}
	}
	scan()
	if snap, err := s.snapshot(ctx, repo.ID); err != nil || snap.Sequence != 1 || snap.Head == "" {
		t.Fatalf("expected a committed baseline: %+v %v", snap, err)
	}
	if rows, err := s.Events(ctx, Query{Limit: 10}); err != nil || len(rows) != 0 {
		t.Fatalf("initial checkout history was emitted: %+v %v", rows, err)
	}
	writeGitFile(t, repo.Path, "notes.md", "changed 1\n")
	writeGitFile(t, repo.Path, ".env", "sensitive content\n")
	writeGitFile(t, repo.Path, "go.mod", "module fixture.example\n")
	scan()
	writeGitFile(t, repo.Path, "notes.md", "changed 2\n")
	scan()
	runGit(t, repo.Path, "add", "notes.md")
	runGit(t, repo.Path, "commit", "-m", "a fixture follow-up")
	scan()
	runGit(t, repo.Path, "switch", "-c", "other")
	scan()
	scan()
	all, err := s.Events(ctx, Query{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, e := range all {
		counts[e.Kind]++
		if strings.Contains(strings.Join(e.Data.Paths, " "), ".env") {
			t.Fatal("secret path persisted")
		}
	}
	if counts["GIT_COMMIT"] != 1 || counts["BRANCH_CREATED"] != 1 || counts["BRANCH_SWITCHED"] != 1 ||
		counts["WORKTREE_CHANGED"] != 3 || counts["DEPENDENCY_CHANGED"] != 1 {
		t.Fatal(counts)
	}
	repo.Path = filepath.Join(t.TempDir(), "missing")
	if err := s.Collect(ctx, repo); err == nil {
		t.Fatal("missing repository reported as successful")
	}
}

func TestExecutionAndEvidence(t *testing.T) {
	s := testStore(t)
	repo := fixtureGit(t)
	ctx := t.Context()
	commandErr := errors.New("private command output")
	if err := s.RecordExecution(ctx, repo, "BUILD", "boba tools build", func() error {
		writeGitFile(t, repo.Path, "go.mod", "module fixture.example\n")
		return commandErr
	}); !errors.Is(err, commandErr) {
		t.Fatal(err)
	}
	if err := s.RecordExecution(ctx, repo, "TEST", "go test ./...", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	recorded, err := s.Events(ctx, Query{Repo: repo.ID, Limit: 30})
	if err != nil || len(recorded) != 4 || recorded[0].Kind != "TEST_PASSED" || recorded[2].Kind != "BUILD_FAILED" {
		t.Fatal(recorded, err)
	}
	if strings.Contains(recorded[2].Data.Outcome, commandErr.Error()) {
		t.Fatal("raw failure persisted")
	}
	if paths := recorded[2].Data.Paths; len(paths) != 1 || paths[0] != "go.mod" {
		t.Fatalf("supported dependency change was missed: %v", paths)
	}
	if err := s.RecordExecution(ctx, repo, "BUILD", "boba tools build", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordExecution(ctx, repo, "TEST", "go test ./...", func() error { return commandErr }); !errors.Is(err, commandErr) {
		t.Fatal(err)
	}
	if outcomes, err := s.Events(ctx, Query{Repo: repo.ID, Limit: 4}); err != nil || len(outcomes) != 4 ||
		outcomes[0].Kind != "TEST_FAILED" || outcomes[2].Kind != "BUILD_PASSED" {
		t.Fatalf("unexpected execution outcomes: %+v %v", outcomes, err)
	}
	now := time.Now().UTC().Add(-time.Minute)
	exit := 1
	test := func(kind, key, sha string) Event {
		return row(repo.ID, kind, key, sha, now, Metadata{Command: "go test ./...", Operation: key, ExitCode: &exit})
	}
	otherBranch := test("TEST_FAILED", "unrelated", "two")
	otherBranch.Branch = "elsewhere"
	batch := []Event{row(repo.ID, "GIT_COMMIT", "a", "one", now, Metadata{Paths: []string{"a.go"}}),
		row(repo.ID, "DEPENDENCY_CHANGED", "dep", "one", now, Metadata{Paths: []string{"go.mod"}}),
		test("TEST_FAILED", "b", "one"), test("TEST_FAILED", "b-retry", "one"),
		row(repo.ID, "GIT_COMMIT", "c", "two", now, Metadata{Paths: []string{"a.go"}}),
		otherBranch, test("TEST_FAILED", "b-later", "two"),
		row(repo.ID, "GIT_COMMIT", "d", "three", now, Metadata{}), test("TEST_PASSED", "e", "three")}
	if err := s.append(ctx, repo.ID, batch, nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.Correlate(ctx, repo.ID); err != nil {
			t.Fatal(err)
		}
	}
	findings, err := s.Findings(ctx, repo.ID, "", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	resolved := 0
	for _, f := range findings {
		counts[f.Kind]++
		if f.State == "RESOLVED" {
			resolved++
		}
		if len(f.Evidence.Events) < 2 {
			t.Fatal(f)
		}
		for _, id := range f.Evidence.Events {
			list, err := s.Events(ctx, Query{Before: id + 1, Limit: 1})
			if err != nil || len(list) != 1 || list[0].ID != id {
				t.Fatal("missing evidence", err)
			}
		}
	}
	if counts["COMMIT_TEST_FAILURE"] != 3 || counts["TEST_RECOVERED"] != 1 || counts["DEPENDENCY_FAILURE"] != 3 ||
		counts["REPEATED_FILE_FAILURE"] != 1 || counts["REPEATED_FILE_MODIFICATION_FAILURE"] != 1 || resolved != 2 {
		t.Fatal(counts, resolved)
	}
	for _, finding := range findings {
		if finding.State != "OPEN" {
			continue
		}
		if err := s.SetFinding(ctx, finding.ID, "DISMISSED"); err != nil {
			t.Fatal(err)
		}
		if err := s.Correlate(ctx, repo.ID); err != nil {
			t.Fatal(err)
		}
		if after, err := s.Finding(ctx, finding.ID); err != nil || after.State != "DISMISSED" {
			t.Fatalf("dismissed finding was reopened: %+v %v", after, err)
		}
		break
	}
}

func TestMonitorPeer(t *testing.T) {
	path := os.Getenv("BOBA_TEST_EVENT_PEER")
	if path == "" {
		return
	}
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cfg := config.Radar{PollInterval: "5s", RetentionDays: 3}
	if root := os.Getenv("BOBA_TEST_EVENT_REPO"); root != "" {
		cfg.RepositoryRoots, cfg.GitCollector = []string{root}, true
	}
	err = s.Serve(t.Context(), cfg)
	if err != nil {
		os.Exit(4)
	}
}

func TestMonitorAcrossProcesses(t *testing.T) {
	s := testStore(t)
	root := fixtureGit(t).Path
	runGit(t, root, "config", "branch.main.vscode-merge-base", "origin/main")
	repo := Repositories(config.Radar{RepositoryRoots: []string{root}})[0]
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := func() *exec.Cmd {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestMonitorPeer$")
		cmd.Env = append(os.Environ(), "BOBA_TEST_EVENT_PEER="+s.path, "BOBA_TEST_EVENT_REPO="+root)
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	instance := func(previous string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		for {
			var id string
			err := s.db.QueryRowContext(ctx, "SELECT instance FROM monitor").Scan(&id)
			if err == nil && id != previous {
				return id
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			select {
			case <-ctx.Done():
				t.Fatal("monitor did not claim the store")
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	first := start()
	id := instance("")
	duplicate := start()
	var exit *exec.ExitError
	if err := duplicate.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 4 {
		t.Fatal("duplicate monitor was not rejected", err)
	}
	waitFor := func(ready func() bool) {
		t.Helper()
		deadline := time.After(20 * time.Second)
		for !ready() {
			select {
			case <-deadline:
				t.Fatal("monitor did not persist expected state")
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	waitFor(func() bool {
		snapshot, err := s.snapshot(t.Context(), repo.ID)
		return err == nil && snapshot.Head != ""
	})
	writeGitFile(t, root, "notes.md", "commit while the monitor is running\n")
	runGit(t, root, "add", "notes.md")
	runGit(t, root, "commit", "-m", "live acceptance fixture commit")
	waitFor(func() bool {
		rows, err := s.Events(t.Context(), Query{Repo: repo.ID, Kind: "GIT_COMMIT", Limit: 3})
		return err == nil && len(rows) == 1
	})
	live, err := s.Events(t.Context(), Query{Repo: repo.ID, Kind: "GIT_COMMIT", Limit: 3})
	if err != nil || len(live) != 1 || !validID(live[0].Fingerprint) {
		t.Fatalf("expected a persisted live event: %+v %v", live, err)
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = first.Wait()
	writeGitFile(t, root, "notes.md", "commit during monitor downtime\n")
	runGit(t, root, "add", "notes.md")
	runGit(t, root, "commit", "-m", "downtime fixture commit")
	second := start()
	instance(id)
	waitFor(func() bool {
		rows, err := s.Events(t.Context(), Query{Repo: repo.ID, Kind: "GIT_COMMIT", Limit: 3})
		health, healthErr := s.Health(t.Context())
		return err == nil && len(rows) == 2 && rows[1].ID == live[0].ID && rows[0].Commit != live[0].Commit &&
			healthErr == nil && health.Running && health.LastCycleCompletedAt != nil &&
			health.Unavailable == 0 && len(health.LastCycleDiagnostics) == 0
	})
	if err := s.Control(t.Context(), "pause"); err != nil {
		t.Fatal(err)
	}
	if health, err := s.Health(t.Context()); err != nil || !health.Paused {
		t.Fatal(health, err)
	}
	if err := s.Control(t.Context(), "stop"); err != nil {
		t.Fatal(err)
	}
	if err := second.Wait(); err != nil {
		t.Fatal(err)
	}
	if h, err := s.Health(t.Context()); err != nil || h.Running {
		t.Fatal(h, err)
	}
	if err := s.Control(t.Context(), "resume"); err == nil {
		t.Fatal("stopped monitor accepted an IPC request")
	}
}

func TestEmptyCollectionsAndQueryFailures(t *testing.T) {
	s := testStore(t)
	for _, action := range []string{"repos", "events", "findings"} {
		got, err := s.action(t.Context(), config.Radar{}, []string{action})
		if err != nil || got != "[]" {
			t.Fatalf("%s: %q %v", action, got, err)
		}
	}
	if _, err := s.db.Exec("DROP TABLE events; DROP TABLE findings"); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"events", "findings"} {
		if got, err := s.action(t.Context(), config.Radar{}, []string{action}); got != "" || !errors.Is(err, ErrStore) {
			t.Fatalf("%s hid a database failure: %q %v", action, got, err)
		}
	}
}

func TestVersionOneMonitorMigration(t *testing.T) {
	s := testStore(t)
	if _, err := s.db.Exec("ALTER TABLE monitor DROP COLUMN last_cycle; PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO monitor VALUES(1, 'old-monitor', ?, 0, 0, 1, 1, 1)", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := s.append(t.Context(), "repo", []Event{row("repo", "GIT_COMMIT", "old", "abc", time.Now(), Metadata{})}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(t.Context(), s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	health, err := upgraded.Health(t.Context())
	if err != nil || health.Unavailable != 1 || health.LastCycleCompletedAt != nil || health.LastCycleDiagnostics == nil {
		t.Fatalf("version-one monitor data was not preserved: %+v %v", health, err)
	}
	if rows, err := upgraded.Events(t.Context(), Query{Limit: 10}); err != nil || len(rows) != 1 {
		t.Fatalf("event history was not preserved: %+v %v", rows, err)
	}
}

func TestMonitorPersistsSafeLastCycleDiagnostics(t *testing.T) {
	s := testStore(t)
	gitFailure, persistenceFailure := fixtureGit(t), fixtureGit(t)
	runGit(t, gitFailure.Path, "config", "branch.main.rebase", "raw-config-secret")
	runGit(t, persistenceFailure.Path, "config", "branch.main.vscode-merge-base", "origin/main")
	if _, err := s.db.Exec("CREATE TRIGGER fail_snapshot BEFORE INSERT ON snapshots BEGIN SELECT RAISE(ABORT,'raw-store-secret'); END"); err != nil {
		t.Fatal(err)
	}
	cfg := config.Radar{RepositoryRoots: []string{gitFailure.Path, persistenceFailure.Path},
		GitCollector: true, PollInterval: "5s", RetentionDays: 30}
	repos := Repositories(cfg)
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	finished := make(chan error, 1)
	go func() { finished <- s.Serve(ctx, cfg) }()
	t.Cleanup(func() {
		stop()
		if err := <-finished; err != nil {
			t.Error(err)
		}
	})
	client, err := Open(ctx, s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var health Health
	for health.LastCycleCompletedAt == nil {
		health, err = client.Health(ctx)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("monitor did not complete a cycle")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if health.Unavailable != 2 || len(health.LastCycleDiagnostics) != 2 {
		t.Fatalf("expected two classified failures: %+v", health)
	}
	gitIssue, persistenceIssue := health.LastCycleDiagnostics[0], health.LastCycleDiagnostics[1]
	if gitIssue.RepositoryID != repos[0].ID || gitIssue.Stage != "git_observation" || gitIssue.Code != "unsupported_local_git_config" ||
		persistenceIssue.RepositoryID != repos[1].ID || persistenceIssue.Stage != "event_persistence" ||
		persistenceIssue.Code != "event_persistence_failed" || gitIssue.Timestamp.IsZero() || persistenceIssue.Timestamp.IsZero() {
		t.Fatalf("incorrect diagnostics: %+v", health.LastCycleDiagnostics)
	}
	encoded, err := json.Marshal(health)
	if err != nil || strings.Contains(string(encoded), "raw-config-secret") || strings.Contains(string(encoded), "raw-store-secret") {
		t.Fatal("health exposed raw data")
	}
}
