package git

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"

	"boba/internal/tools"
	"boba/internal/workspace"
)

type query struct {
	runner                    *runner
	name, description, schema string
	args                      func(json.RawMessage) ([]string, error)
}

func (q query) Name() string                 { return q.name }
func (q query) Description() string          { return q.description }
func (q query) InputSchema() json.RawMessage { return json.RawMessage(q.schema) }
func (q query) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := q.args(raw)
	if err != nil {
		return "", err
	}
	return q.runner.run(ctx, args...)
}

// NewTools resolves Git once and builds the fixed read-only queries.
func NewTools(root *workspace.Root) ([]tools.Tool, error) {
	r, err := newRunner(root)
	if err != nil {
		return nil, err
	}
	return makeTools(r), nil
}

func newRunner(root *workspace.Root) (*runner, error) {
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	executable, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(executable) {
		return nil, errors.New("Git tools require a trusted Git executable on PATH")
	}
	return &runner{root: root, executable: executable, timeout: defaultTimeout}, nil
}

func makeTools(r *runner) []tools.Tool {
	const empty = `{"type":"object","additionalProperties":false}`
	const logSchema = `{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":25}},"additionalProperties":false}`
	const diffSchema = `{"type":"object","properties":{"staged":{"type":"boolean"}},"additionalProperties":false}`
	return []tools.Tool{
		query{r, "git_status", "Show repository status without updating the index.", empty,
			fixed("status", "--porcelain=v1", "--branch", "--untracked-files=normal", "--ignore-submodules=all")},
		query{r, "git_log", "Show recent commits from HEAD (default 5, maximum 25).", logSchema, logArgs},
		query{r, "git_diff", "Show bounded unstaged changes, or staged changes when staged is true.", diffSchema, diffArgs},
		query{r, "git_branches", "List local branch names.", empty,
			fixed("for-each-ref", "--format=%(refname:short)", "refs/heads/")},
	}
}

func fixed(args ...string) func(json.RawMessage) ([]string, error) {
	return func(json.RawMessage) ([]string, error) { return args, nil }
}

func logArgs(raw json.RawMessage) ([]string, error) {
	input := struct {
		Limit int `json:"limit"`
	}{Limit: 5}
	if err := json.Unmarshal(raw, &input); err != nil || input.Limit < 1 || input.Limit > 25 {
		return nil, errors.New("Git log limit must be between 1 and 25")
	}
	return []string{"log", "--no-notes", "--no-show-signature", "--format=%h %s", "--max-count=" + strconv.Itoa(input.Limit), "HEAD", "--"}, nil
}

func diffArgs(raw json.RawMessage) ([]string, error) {
	var input struct {
		Staged bool `json:"staged"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, err
	}
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all", "--no-color"}
	if input.Staged {
		args = append(args, "--cached")
	}
	return append(args, "--"), nil
}
