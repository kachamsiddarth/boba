// Package projectexec runs a fixed set of approved workspace Go operations.
package projectexec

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
	"time"
	"unicode/utf8"

	"boba/internal/commandrun"
	"boba/internal/permissions"
	"boba/internal/tools"
	"boba/internal/workspace"
)

const (
	toolDeadline    = time.Minute
	processDeadline = 55 * time.Second
	streamLimit     = 4 << 10
)

type runner struct {
	root   *workspace.Root
	redact func(string) string
	record Recorder
}

// Recorder wraps the same command boundary used for the tool's live output.
// It receives the approved Go subcommand and target used by the process.
type Recorder func(ctx context.Context, action, target string, run func(context.Context) error) (capsuleID string, err error)

type executionTool struct {
	runner
	name, description string
}

func NewTools(root *workspace.Root, redact func(string) string, record ...Recorder) []tools.Tool {
	r := runner{root: root, redact: redact}
	if len(record) != 0 {
		r.record = record[0]
	}
	return []tools.Tool{
		executionTool{r, "run_tests", "Run Go tests from the workspace root. Prefer target ./path for one package or ./path/... for a project subtree while developing. Omit target for go test ./... when repository-wide verification is needed. Requires approval. Report the tested scope and actual status, exit_code, stdout, and stderr."},
		executionTool{r, "run_build", "Run go build ./... from the Go workspace root. Requires approval. Report the actual outcome using status, exit_code, stdout, and stderr."},
		executionTool{r, "run_command", "Run one approved Go command preset, go_test or go_build. Arbitrary commands and flags are unavailable."},
	}
}

func (t executionTool) Name() string               { return t.name }
func (t executionTool) Description() string        { return t.description }
func (t executionTool) ToolTimeout() time.Duration { return toolDeadline }
func (t executionTool) InputSchema() json.RawMessage {
	if t.name == "run_tests" {
		return json.RawMessage(fmt.Sprintf(`{"type":"object","properties":{"target":{"type":"string","minLength":1,"maxLength":%d,"description":"One workspace-relative Go package (./path or .) or subtree (./path/...). Omit to test the full workspace module. No flags or additional arguments."}},"additionalProperties":false}`, commandrun.MaxGoTestTargetBytes))
	}
	if t.name == "run_command" {
		return json.RawMessage(`{"type":"object","required":["command"],"properties":{"command":{"enum":["go_test","go_build"]}},"additionalProperties":false}`)
	}
	return json.RawMessage(`{"type":"object","additionalProperties":false}`)
}

type invocation struct {
	action, target string
}

func (i invocation) command() string { return "go " + i.action + " " + i.target }

func (t executionTool) invocation(raw []byte) (invocation, error) {
	var input map[string]json.RawMessage
	if json.Unmarshal(raw, &input) != nil || input == nil {
		return invocation{}, errors.New("expected a command argument object")
	}
	switch t.name {
	case "run_command":
		var preset string
		if len(input) == 1 && json.Unmarshal(input["command"], &preset) == nil {
			switch preset {
			case "go_test":
				return invocation{"test", "./..."}, nil
			case "go_build":
				return invocation{"build", "./..."}, nil
			}
		}
	case "run_tests":
		if len(input) == 0 {
			return invocation{"test", "./..."}, nil
		}
		var target string
		if len(input) == 1 && json.Unmarshal(input["target"], &target) == nil {
			if _, ok := commandrun.GoTestDirectory(target); ok {
				return invocation{"test", target}, nil
			}
		}
		return invocation{}, errors.New("expected one local Go test target such as ./package or ./package/...")
	case "run_build":
		if len(input) == 0 {
			return invocation{"build", "./..."}, nil
		}
	}
	return invocation{}, errors.New("unsupported Go command preset or arguments")
}

func (t executionTool) Preview(snapshot string) (permissions.Preview, error) {
	call, err := t.invocation([]byte(snapshot))
	if err != nil {
		return permissions.Preview{}, err
	}
	if call.action == "test" && call.target != "./..." && call.target != "." {
		root, err := t.root.Open()
		if err != nil {
			return permissions.Preview{}, err
		}
		defer root.Close()
		if err := checkTarget(root, call.target); err != nil {
			return permissions.Preview{}, err
		}
	}
	return permissions.Preview{Operation: "Run a fixed Go workspace command", Details: []permissions.Detail{
		{Label: "Working directory", Value: t.root.Path()},
		{Label: "Command", Value: call.command()},
		{Label: "Access", Value: "Runs with your OS account privileges. Project tests can execute code. Approve only for a trusted workspace."},
	}}, nil
}

type result struct {
	Status          string `json:"status"`
	Message         string `json:"message,omitempty"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	RadarCapsuleID  string `json:"radar_capsule_id,omitempty"`
}

func (t executionTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	call, err := t.invocation(raw)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(t.runner.run(ctx, call))
	return string(data), err
}

func checkTarget(root *os.Root, target string) error {
	path, ok := commandrun.GoTestDirectory(target)
	if !ok {
		return errors.New("invalid Go test target")
	}
	if path == "." {
		return nil
	}
	current := "."
	for part := range strings.SplitSeq(path, "/") {
		current = filepath.Join(current, part)
		info, err := root.Lstat(current)
		if err != nil || !info.IsDir() {
			return errors.New("Go test target must be an existing workspace directory without symbolic links or junctions")
		}
	}
	return nil
}

func (r runner) run(parent context.Context, call invocation) result {
	ctx, cancel := context.WithTimeout(parent, processDeadline)
	defer cancel()
	if ctx.Err() != nil {
		return processResult(ctx.Err(), nil)
	}
	root, err := r.root.Open()
	if err != nil {
		return result{Status: "launch_failed", Message: "configured workspace is unavailable"}
	}
	defer root.Close()
	module, err := root.Lstat("go.mod")
	if err != nil || !module.Mode().IsRegular() {
		return result{Status: "launch_failed", Message: "the workspace root must contain a regular go.mod"}
	}
	if call.action == "test" {
		if err := checkTarget(root, call.target); err != nil {
			return result{Status: "launch_failed", Message: err.Error()}
		}
	}
	executable, err := exec.LookPath("go")
	if err != nil || !filepath.IsAbs(executable) {
		return result{Status: "launch_failed", Message: "a Go toolchain must be available on the trusted process PATH"}
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil || withinWorkspace(r.root.Path(), executable) {
		return result{Status: "launch_failed", Message: "the Go executable must resolve outside the workspace"}
	}
	cmd := exec.CommandContext(ctx, executable, call.action, call.target)
	cmd.Dir = r.root.Path()
	cmd.Env = goEnvironment()
	return r.captureProcess(ctx, cmd, call)
}

func withinWorkspace(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func goEnvironment() []string {
	env := []string{"GOENV=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off", "GOVCS=*:off",
		"GOFLAGS=-mod=readonly -buildvcs=false", "CGO_ENABLED=0"}
	for _, key := range []string{"SystemRoot", "TEMP", "TMP", "TMPDIR", "HOME", "USERPROFILE", "LOCALAPPDATA", "GOCACHE", "GOMODCACHE"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func (r runner) runProcess(ctx context.Context, cmd *exec.Cmd) result {
	return r.captureProcess(ctx, cmd, invocation{})
}

func (r runner) captureProcess(ctx context.Context, cmd *exec.Cmd, call invocation) result {
	var stdout, stderr streamCapture
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	var processContextErr error
	run := func(ctx context.Context) error {
		var err error
		err, processContextErr = commandrun.RunObserved(ctx, cmd)
		return err
	}
	var err error
	var capsuleID string
	if call.action != "" && r.record != nil {
		capsuleID, err = r.record(ctx, call.action, call.target, run)
	} else {
		err = run(ctx)
	}
	out := processResult(processContextErr, err)
	out.RadarCapsuleID = capsuleID
	out.Stdout, out.StdoutTruncated = stdout.finish(r.redact)
	out.Stderr, out.StderrTruncated = stderr.finish(r.redact)
	return out
}

func processResult(contextErr, err error) result {
	var exit *exec.ExitError
	switch {
	case errors.Is(contextErr, context.DeadlineExceeded):
		return result{Status: "timed_out", Message: "the project command exceeded its deadline"}
	case contextErr != nil:
		return result{Status: "canceled", Message: "the project command was canceled"}
	case errors.As(err, &exit):
		code := exit.ExitCode()
		return result{Status: "failed", ExitCode: &code}
	case errors.Is(err, exec.ErrWaitDelay):
		return result{Status: "failed", Message: "the command exited but its output streams did not close"}
	case err != nil:
		return result{Status: "launch_failed", Message: "the project command could not start or its output could not be read"}
	default:
		zero := 0
		return result{Status: "passed", ExitCode: &zero}
	}
}

type streamCapture struct {
	data      []byte
	truncated bool
}

func (s *streamCapture) Write(p []byte) (int, error) {
	n := min(len(p), streamLimit-len(s.data))
	s.data = append(s.data, p[:n]...)
	s.truncated = s.truncated || n < len(p)
	return len(p), nil
}

func (s *streamCapture) finish(redact func(string) string) (string, bool) {
	data := s.data
	if s.truncated && !bytes.HasSuffix(data, []byte("\n")) {
		data = data[:bytes.LastIndexByte(data, '\n')+1]
	}
	text := strings.ToValidUTF8(string(data), "\uFFFD")
	if redact != nil {
		text = redact(text)
	}
	if len(text) <= streamLimit {
		return text, s.truncated
	}
	end := streamLimit
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end], true
}
