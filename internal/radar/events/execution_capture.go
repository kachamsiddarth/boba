package events

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"boba/internal/radar/indexing"
	"boba/internal/tools/git"
	"boba/internal/workspace"
)

// CaptureOptions supplies a local warning sink and optional credential to redact.
// Credentials are never included in capture metadata.
type CaptureOptions struct {
	ExecutionProfile      string
	Agent                 *AgentExecution
	OnCapsuleSaved        func(id string)
	Warn                  func(string)
	ProviderKeyEnv        string
	ProviderKey           string
	AdditionalProviderKey string // The credential of a child sharing the tool owner.
}

// AgentExecution contains only local correlation metadata, never raw tool IDs.
type AgentExecution struct {
	RunID           string `json:"run_id"`
	Tool            string `json:"tool"`
	CallFingerprint string `json:"call_fingerprint"`
}

func (o CaptureOptions) evidenceContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if o.ExecutionProfile != "agent_go" {
		ctx = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

func (o CaptureOptions) warning(message string) {
	if o.Warn != nil {
		o.Warn(message)
	}
}

type commandCapture struct {
	options   CaptureOptions
	root      *workspace.Root
	execution CapsuleExecution
	stdout    CapsuleOutput
	stderr    CapsuleOutput
	matchable bool
}

type executionProvenance struct {
	OS, Architecture, Git, ExecutableGoVersion string
	ExecutionProfile                           string          `json:",omitempty"`
	Agent                                      *AgentExecution `json:"agent,omitempty"`
}

type streamCapture struct {
	destination io.Writer
	mu          *sync.Mutex
	prefix      []byte
	truncated   bool
}

func (s *streamCapture) Write(p []byte) (int, error) {
	// Both streams can share a terminal writer or an in-memory TUI writer.
	s.mu.Lock()
	defer s.mu.Unlock()
	n := min(len(p), MaxCapsuleStreamBytes-len(s.prefix))
	if n > 0 && s.prefix == nil {
		s.prefix = make([]byte, 0, MaxCapsuleStreamBytes)
	}
	s.prefix = append(s.prefix, p[:n]...)
	s.truncated = s.truncated || n < len(p)
	if s.destination == nil {
		return len(p), nil
	}
	return s.destination.Write(p)
}

func (s *streamCapture) output(stream string, scrub captureRedactor) CapsuleOutput {
	prefix := s.prefix
	omittedTail := false
	if s.truncated && !bytes.HasSuffix(prefix, []byte{'\n'}) {
		// A partially captured line may end in a fragment of a credential.
		prefix = prefix[:bytes.LastIndexByte(prefix, '\n')+1]
		omittedTail = true
	}
	content := scrub.text(string(prefix))
	redactionApplied := content != string(prefix)
	if len(content) > MaxCapsuleStreamBytes {
		end := MaxCapsuleStreamBytes
		for !utf8.RuneStart(content[end]) {
			end--
		}
		content = content[:end]
		s.truncated = true
	}
	metadata, _ := json.Marshal(struct {
		OmittedIncompleteLine bool `json:"omitted_incomplete_line,omitempty"`
	}{omittedTail})
	return CapsuleOutput{Stream: stream, Content: []byte(content), Truncated: s.truncated, Redacted: redactionApplied, Metadata: metadata}
}

type captureGitState struct {
	head, branch string
	observed     bool
	paths        map[string]string
	fingerprints map[string]string
	partial      bool
}

func observeCaptureGit(ctx context.Context, root *workspace.Root) (state captureGitState) {
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	observation, err := git.Observe(check, root)
	if err != nil {
		return state
	}
	state.branch, state.paths = safeBranch(observation.Branch), observation.Paths
	state.partial = state.branch != observation.Branch
	if len(observation.Commits) != 0 {
		state.head = observation.Commits[0]
	}
	state.observed = true
	if len(state.paths) == 0 {
		return state
	}
	if len(state.paths) > 32 {
		state.partial = true
		return state
	}
	handle, err := root.Open()
	if err != nil {
		state.partial = true
		return state
	}
	defer handle.Close()
	state.fingerprints = make(map[string]string, len(state.paths))
	for path := range state.paths {
		fingerprint, err := indexing.EventFile(check, handle, path)
		if err != nil || fingerprint == "" {
			state.partial = true
			continue
		}
		state.fingerprints[path] = fingerprint
	}
	return state
}

func relativeCaptureDirectory(root *workspace.Root, directory string) (string, error) {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return "", ErrInvalidCapsule
	}
	canonical, err := filepath.EvalSymlinks(directory)
	if err != nil || !samePath(directory, canonical) {
		return "", ErrInvalidCapsule
	}
	relative, err := filepath.Rel(root.Path(), canonical)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", ErrInvalidCapsule
	}
	handle, err := root.Open()
	if err != nil {
		return "", ErrInvalidCapsule
	}
	defer handle.Close()
	info, err := handle.Stat(relative)
	if err != nil || !info.IsDir() {
		return "", ErrInvalidCapsule
	}
	return filepath.ToSlash(relative), nil
}

func captureOutcome(ctx context.Context, cmd *exec.Cmd, runErr error) (CapsuleExecutionOutcome, *int) {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return CapsuleExecutionTimedOut, nil
	case ctx.Err() != nil:
		return CapsuleExecutionCanceled, nil
	case cmd.ProcessState == nil:
		return CapsuleExecutionInfrastructure, nil
	}
	code := cmd.ProcessState.ExitCode()
	if runErr == nil && code == 0 {
		return CapsuleExecutionPassed, &code
	}
	if code > 0 {
		return CapsuleExecutionFailed, &code
	}
	return CapsuleExecutionInfrastructure, nil
}

func (c *commandCapture) run(ctx context.Context, cmd *exec.Cmd, run func() error) error {
	workingDirectory, err := relativeCaptureDirectory(c.root, cmd.Dir)
	if err != nil {
		c.options.warning("Radar could not verify the execution working directory. Bug Capsule capture was skipped.")
		return run()
	}
	scrub := newCaptureRedactor(append(os.Environ(), cmd.Environ()...), c.options.ProviderKeyEnv,
		c.options.ProviderKey, c.options.AdditionalProviderKey)
	before := observeCaptureGit(ctx, c.root)
	executableGoVersion := ""
	// Read the executable's build information without starting a second process.
	if build, err := buildinfo.ReadFile(cmd.Path); err == nil && strings.HasPrefix(build.GoVersion, "go") {
		executableGoVersion = scrub.text(build.GoVersion)
	}
	mu := new(sync.Mutex)
	stdout := &streamCapture{destination: cmd.Stdout, mu: mu}
	stderr := &streamCapture{destination: cmd.Stderr, mu: mu}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	e := &c.execution
	e.StartedAt = time.Now().UTC()
	runErr := run()
	e.FinishedAt = time.Now().UTC()
	e.Outcome, e.ExitCode = captureOutcome(ctx, cmd, runErr)
	if e.Outcome != CapsuleExecutionFailed && e.Outcome != CapsuleExecutionPassed {
		return runErr
	}

	gitState := "unknown"
	e.Commit, e.Branch, e.DirtyState = before.head, scrub.text(before.branch), CapsuleUnknown
	if before.observed {
		after := observeCaptureGit(ctx, c.root)
		switch {
		case !after.observed:
			gitState = "partial"
		case before.head != after.head || before.branch != after.branch || !maps.Equal(before.paths, after.paths) ||
			!maps.Equal(before.fingerprints, after.fingerprints):
			gitState = "changed"
		case before.partial || after.partial:
			gitState = "partial"
		case len(before.paths) > 0:
			gitState, e.DirtyState = "observed", CapsuleDirty
		default:
			gitState, e.DirtyState = "observed", CapsuleClean
		}
	}
	e.Executable, e.WorkingDirectory = scrub.text(cmd.Path), scrub.text(workingDirectory)
	e.Arguments = scrub.arguments(cmd.Args[1:])
	e.Provenance, _ = json.Marshal(executionProvenance{
		OS: runtime.GOOS, Architecture: runtime.GOARCH, Git: gitState,
		ExecutableGoVersion: executableGoVersion, ExecutionProfile: c.options.ExecutionProfile, Agent: c.options.Agent,
	})
	c.matchable = e.Executable == cmd.Path && e.WorkingDirectory == workingDirectory &&
		slices.Equal(e.Arguments, cmd.Args[1:])
	if e.Outcome == CapsuleExecutionFailed {
		c.stdout, c.stderr = stdout.output("stdout", scrub), stderr.output("stderr", scrub)
	}
	return runErr
}
