package events

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"boba/internal/commandrun"
	"boba/internal/config"
	"boba/internal/radar/indexing"
	"boba/internal/tools/git"
	"boba/internal/workspace"
)

type Snapshot struct {
	Branch, Head     string
	Branches, Recent []string
	Paths            map[string]string
	Dependencies     map[string]string
	Sequence         int64
}

type Repository struct {
	ID, Path string
}

var dependencyFiles = []string{"go.mod", "go.sum", "go.work", "package.json", "package-lock.json", "pnpm-lock.yaml", "yarn.lock", "Cargo.toml", "Cargo.lock", "pyproject.toml", "requirements.txt"}

func dependencies(ctx context.Context, root *os.Root) (map[string]string, error) {
	files := make(map[string]string)
	for _, path := range dependencyFiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hash, err := indexing.EventFile(ctx, root, path)
		if err != nil {
			return nil, err
		}
		if hash != "" {
			files[path] = hash
		}
	}
	return files, nil
}

func Repositories(cfg config.Radar) []Repository {
	repos := make([]Repository, 0, len(cfg.RepositoryRoots))
	seen := make(map[string]bool)
	for _, requested := range cfg.RepositoryRoots {
		root := filepath.Clean(requested)
		result, err := filepath.EvalSymlinks(root)
		if err == nil && !samePath(result, root) {
			continue
		}
		key := root
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		id := digest(key)
		if !seen[id] {
			seen[id] = true
			repos = append(repos, Repository{id, root})
		}
	}
	return repos
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func (r Repository) open() (*workspace.Root, error) {
	resolved, err := filepath.EvalSymlinks(r.Path)
	if err != nil || !samePath(resolved, r.Path) {
		return nil, errors.New("configured checkout unavailable")
	}
	return workspace.New(r.Path)
}

var safeBranchPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,100}$`)
var secretLabel = regexp.MustCompile(`(?i)(gh[pousr]_|github_pat_|gsk_|sk-(proj-)?[a-z0-9_-]{12,}|akia[a-z0-9]{16}|password|credential|private[_-]?key|secret|token)`)

func safeBranch(branch string) string {
	if !safeBranchPattern.MatchString(branch) || secretLabel.MatchString(branch) {
		return ""
	}
	return branch
}

func (s *Store) snapshot(ctx context.Context, repo string) (Snapshot, error) {
	var encoded []byte
	var value Snapshot
	err := s.db.QueryRowContext(ctx, "SELECT data FROM snapshots WHERE repo=?", repo).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return value, nil
	}
	if err != nil || len(encoded) > 128<<10 || json.Unmarshal(encoded, &value) != nil {
		return Snapshot{}, ErrStore
	}
	return value, nil
}

func (s *Store) Collect(ctx context.Context, repo Repository) error {
	root, err := repo.open()
	if err != nil {
		return collectionFailure{"repository_access", "repository_unavailable", err}
	}
	observed, err := git.Observe(ctx, root)
	if err != nil {
		return observationFailure(err)
	}
	prior, err := s.snapshot(ctx, repo.ID)
	if err != nil {
		return collectionFailure{"event_store_read", "snapshot_read_failed", err}
	}
	handle, err := root.Open()
	if err != nil {
		return collectionFailure{"repository_access", "repository_unavailable", err}
	}
	defer handle.Close()
	next := Snapshot{Branch: safeBranch(observed.Branch), Recent: observed.Commits,
		Paths: make(map[string]string), Dependencies: make(map[string]string), Sequence: prior.Sequence + 1}
	if len(next.Recent) != 0 {
		next.Head = next.Recent[0]
	}
	for _, branch := range observed.Branches {
		if safe := safeBranch(branch); safe != "" {
			next.Branches = append(next.Branches, safe)
		}
	}
	for path, status := range observed.Paths {
		if !indexing.EventPath(path) || secretLabel.MatchString(path) {
			continue
		}
		hash, err := indexing.EventFile(ctx, handle, path)
		if err != nil {
			return collectionFailure{"source_snapshot", "source_snapshot_failed", err}
		}
		if hash != "" {
			next.Paths[path] = status + ":" + hash
		}
	}
	next.Dependencies, err = dependencies(ctx, handle)
	if err != nil {
		return collectionFailure{"source_snapshot", "source_snapshot_failed", err}
	}
	at := s.now().UTC()
	var batch []Event
	add := func(kind, key, branch, commit string, paths []string, outcome string) {
		batch = append(batch, Event{Repo: repo.ID, Kind: kind, Source: "git", At: at, Branch: branch, Commit: commit,
			Fingerprint: digest(repo.ID + "\x00" + kind + "\x00" + key), Data: Metadata{Paths: paths, Outcome: outcome}})
	}
	if prior.Sequence != 0 {
		for _, branch := range next.Branches {
			if !slices.Contains(prior.Branches, branch) {
				add("BRANCH_CREATED", fmt.Sprintf("%d:%s", next.Sequence, branch), branch, observed.Tips[branch], nil, "")
			}
		}
		key := fmt.Sprint(next.Sequence)
		if next.Branch != prior.Branch {
			add("BRANCH_SWITCHED", key, next.Branch, next.Head, nil, "")
		}
		if paths := changed(prior.Paths, next.Paths); len(paths) != 0 {
			add("WORKTREE_CHANGED", key, next.Branch, next.Head, paths, "")
		}
		if paths := changed(prior.Dependencies, next.Dependencies); len(paths) != 0 {
			add("DEPENDENCY_CHANGED", key, next.Branch, next.Head, paths, "")
		}
		if next.Head != prior.Head && next.Head != "" {
			newCount := len(next.Recent)
			for i, sha := range next.Recent {
				if slices.Contains(prior.Recent, sha) {
					newCount = i
					break
				}
			}
			gap := len(prior.Recent) != 0 && newCount == len(next.Recent)
			if gap || newCount > 32 {
				add("WORKTREE_CHANGED", key+":history", next.Branch, next.Head, nil, "history_gap")
			} else if next.Branch == prior.Branch || prior.Head == "" || (next.Branch != "" && !slices.Contains(prior.Branches, next.Branch)) {
				for i := newCount - 1; i >= 0; i-- {
					sha := next.Recent[i]
					paths, err := git.ChangedPaths(ctx, root, sha)
					if err != nil {
						return observationFailure(err)
					}
					slices.Sort(paths)
					paths = slices.DeleteFunc(paths, func(path string) bool {
						return !indexing.EventPath(path) || secretLabel.MatchString(path)
					})
					add("GIT_COMMIT", sha, next.Branch, sha, paths[:min(8, len(paths))], "")
				}
			}
		}
	}
	if err := s.append(ctx, repo.ID, batch, &next); err != nil {
		return collectionFailure{"event_persistence", "event_persistence_failed", err}
	}
	return nil
}

type collectionFailure struct {
	stage, code string
	cause       error
}

func (e collectionFailure) Error() string { return e.code }
func (e collectionFailure) Unwrap() error { return e.cause }

func observationFailure(err error) error {
	code := "git_observation_failed"
	switch {
	case errors.Is(err, git.ErrUnsupportedConfig):
		code = "unsupported_local_git_config"
	case errors.Is(err, context.DeadlineExceeded):
		code = "git_observation_timeout"
	}
	return collectionFailure{"git_observation", code, err}
}

func changed(a, b map[string]string) []string {
	var paths []string
	for path, old := range a {
		if b[path] != old {
			paths = append(paths, path)
		}
	}
	for path := range b {
		if _, ok := a[path]; !ok {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths[:min(8, len(paths))]
}

func MatchRepository(cfg config.Radar, directory string) (Repository, bool) {
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return Repository{}, false
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil || !samePath(absolute, canonical) {
		return Repository{}, false
	}
	for _, repo := range Repositories(cfg) {
		if samePath(repo.Path, canonical) {
			return repo, true
		}
	}
	return Repository{}, false
}

// RecordExecution wraps an explicitly requested command. It records no raw
// arguments, environment or output, and never retries the command.
func (s *Store) RecordExecution(ctx context.Context, repo Repository, kind, command string, run func() error) error {
	return s.recordExecution(ctx, repo, kind, command, func(context.Context) error { return run() }, nil)
}

// RecordCapturedExecution keeps Radar's existing event identity and preserves
// the command result if capture or event storage fails.
func (s *Store) RecordCapturedExecution(ctx context.Context, repo Repository, kind, command string, opts CaptureOptions, run func(context.Context) error) error {
	return s.recordExecution(ctx, repo, kind, command, run, &commandCapture{options: opts})
}

func (s *Store) recordExecution(ctx context.Context, repo Repository, kind, command string, run func(context.Context) error, capture *commandCapture) error {
	switch {
	case kind == "TEST" && command == "go test ./...":
	case kind == "TEST" && capture != nil && capture.options.ExecutionProfile == "agent_go":
		target, prefixed := strings.CutPrefix(command, "go test ")
		if _, valid := commandrun.GoTestDirectory(target); !prefixed || !valid {
			return errors.New("unsupported Radar execution source")
		}
		scrub := newCaptureRedactor(os.Environ(), capture.options.ProviderKeyEnv, capture.options.ProviderKey)
		if scrub.text(target) != target {
			command = "go test " + redacted
		}
	case kind == "BUILD" && (command == "boba tools build" || command == "go build ./..."):
	default:
		return errors.New("unsupported Radar execution source")
	}
	origin, err := repo.open()
	if err != nil {
		if capture != nil {
			capture.options.warning("Radar could not prepare execution recording for this checkout.")
			return run(ctx)
		}
		return err
	}
	dependencyState := func(check context.Context) map[string]string {
		root, err := origin.Open()
		if err != nil {
			return nil
		}
		defer root.Close()
		result, err := dependencies(check, root)
		if err != nil {
			return nil
		}
		return result
	}
	observe := ctx
	if capture != nil && capture.options.ExecutionProfile == "agent_go" {
		var cancel context.CancelFunc
		observe, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
	}
	before := dependencyState(observe)
	var branch, commit string
	if observed, err := git.Observe(observe, origin); err == nil {
		branch = safeBranch(observed.Branch)
		if len(observed.Commits) != 0 {
			commit = observed.Commits[0]
		}
	}
	begin, id := s.now(), rand.Text()
	event := func(suffix string, data Metadata) Event {
		data.Command, data.Operation = command, id
		if capture != nil {
			data.Agent = capture.options.Agent
		}
		return Event{Repo: repo.ID, Kind: kind + "_" + suffix, At: s.now().UTC(), Source: "boba",
			Branch: branch, Commit: commit, Fingerprint: digest(id + suffix), Data: data}
	}
	prepare := ctx
	if capture != nil && capture.options.ExecutionProfile == "agent_go" {
		var cancel context.CancelFunc
		prepare, cancel = context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
	}
	if err := s.append(prepare, repo.ID, []Event{event("STARTED", Metadata{})}, nil); err != nil {
		if capture != nil {
			capture.options.warning("Radar could not record the execution start. Bug Capsule capture was skipped.")
			return run(ctx)
		}
		return err
	}
	runContext := ctx
	if capture != nil {
		capture.root = origin
		capture.execution = CapsuleExecution{OperationID: id, RepositoryID: repo.ID}
		runContext = commandrun.WithRecorder(ctx, capture.run)
	}
	runErr := run(runContext)
	finished, outcome, exitCode := "PASSED", "command succeeded", 0
	if runErr != nil {
		finished, outcome, exitCode = "FAILED", "command failed before an exit status was available", -1
		var exit *exec.ExitError
		if errors.As(runErr, &exit) {
			outcome, exitCode = "command returned a nonzero exit status", exit.ExitCode()
		}
		if capture != nil && capture.execution.Outcome == CapsuleExecutionTimedOut {
			outcome, exitCode = "command timed out", -1
		} else if (capture == nil && ctx.Err() != nil) ||
			(capture != nil && capture.execution.Outcome == CapsuleExecutionCanceled) {
			outcome, exitCode = "command canceled", -1
		}
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	end := s.now()
	if capture != nil && !capture.execution.FinishedAt.IsZero() {
		end = capture.execution.FinishedAt
	}
	data := Metadata{Outcome: outcome, ExitCode: &exitCode, DurationMS: max(0, end.Sub(begin).Milliseconds())}
	if after := dependencyState(persist); before != nil && after != nil {
		data.Paths = changed(before, after)
	}
	terminal := event(finished, data)
	recordErr := s.append(persist, repo.ID, []Event{terminal}, nil)
	if capture == nil {
		return errors.Join(runErr, recordErr)
	}
	if recordErr != nil {
		capture.options.warning("Radar could not record the execution outcome.")
	}
	if runErr != nil {
		s.saveFailedCapture(ctx, kind, capture, digest(id+"STARTED"), terminal.Fingerprint)
	} else if capture.matchable && capture.execution.Outcome == CapsuleExecutionPassed {
		s.savePassedCapture(ctx, kind, capture)
	}
	return runErr
}

func RunGoTests(ctx context.Context, repo Repository, output io.Writer) error {
	if _, err := repo.open(); err != nil {
		return err
	}
	executable, err := exec.LookPath("go")
	if err != nil || !filepath.IsAbs(executable) {
		return errors.New("Go executable unavailable")
	}
	cmd := exec.CommandContext(ctx, executable, "test", "./...")
	cmd.Dir, cmd.Stdout, cmd.Stderr = repo.Path, output, output
	cmd.WaitDelay = time.Second
	// Tests are explicit and can run project code. Supply only toolchain and
	// temporary-directory settings instead of inheriting provider credentials.
	for _, key := range []string{"PATH", "SystemRoot", "TEMP", "TMP", "TMPDIR", "HOME", "USERPROFILE", "LOCALAPPDATA", "GOCACHE", "GOMODCACHE"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.Env = append(cmd.Env, "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off", "GOVCS=*:off", "GOFLAGS=-mod=readonly")
	return commandrun.Run(ctx, cmd)
}
