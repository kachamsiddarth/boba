// Package git exposes fixed read-only Git queries for a trusted checkout.
package git

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"boba/internal/workspace"
)

const (
	maxOutput      = 48 << 10
	maxStderr      = 8 << 10
	defaultTimeout = 5 * time.Second
)

var errOutputLimit = errors.New("Git output limit exceeded")

// ErrUnsupportedConfig reports that the local Git configuration failed isolation checks.
var ErrUnsupportedConfig = errors.New("unsupported local Git configuration")

type runner struct {
	root       *workspace.Root
	executable string
	timeout    time.Duration
}

type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.buf.Len() {
		b.overflow = true
		return 0, errOutputLimit
	}
	return b.buf.Write(data)
}

func isolatedEnv() []string {
	env := []string{
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_SYSTEM=" + os.DevNull, "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	}
	if systemRoot := os.Getenv("SystemRoot"); systemRoot != "" {
		env = append(env, "SystemRoot="+systemRoot)
	}
	return env
}

func (r *runner) command(ctx context.Context, input []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, r.executable, args...)
	cmd.Dir = r.root.Path()
	cmd.Env = isolatedEnv()
	cmd.WaitDelay = 250 * time.Millisecond
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	stdout := limitedBuffer{limit: maxOutput}
	stderr := limitedBuffer{limit: maxStderr}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if stdout.overflow || stderr.overflow {
		return "", errOutputLimit
	}
	if err != nil {
		return "", errors.New("read-only Git command failed")
	}
	return stdout.buf.String(), nil
}

func (r *runner) run(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	root, err := r.root.Open()
	if err != nil {
		return "", errors.New("Git workspace is unavailable")
	}
	defer root.Close()
	config, err := checkLayout(ctx, root)
	if err != nil {
		return "", err
	}
	// Parse the inspected bytes without following include directives or
	// discovering the real repository. Only the key/value checks below see output.
	configOutput, err := r.command(ctx, config, "--no-pager",
		"--git-dir="+filepath.Join(r.root.Path(), ".git", "boba-no-repository"),
		"config", "--file", "-", "--no-includes", "--null", "--list")
	if err != nil {
		return "", err
	}
	if !supportedConfig(configOutput) {
		return "", ErrUnsupportedConfig
	}
	if args[0] == "status" || (args[0] == "diff" && !slices.Contains(args, "--cached")) {
		if err := checkWorktree(ctx, root); err != nil {
			return "", err
		}
	}
	options := []string{"--no-pager", "--no-optional-locks", "--no-replace-objects",
		"--git-dir=" + filepath.Join(r.root.Path(), ".git"), "--work-tree=" + r.root.Path(),
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.attributesFile=" + os.DevNull, "-c", "core.excludesFile=" + os.DevNull,
		"-c", "color.ui=false", "-c", "maintenance.auto=false", "-c", "gc.auto=0"}
	return r.command(ctx, nil, append(options, args...)...)
}

func checkWorktree(ctx context.Context, root *os.Root) error {
	visited := 0
	err := fs.WalkDir(root.FS(), ".", func(path string, item fs.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			return err
		}
		if path == ".git" {
			return fs.SkipDir
		}
		visited++
		if visited > 100000 || strings.EqualFold(filepath.Base(path), ".git") ||
			(!item.IsDir() && !item.Type().IsRegular()) {
			return errors.New("unsupported working tree layout")
		}
		return nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errors.New("Git status and unstaged diff require a bounded working tree without nested repositories or links")
	}
	return nil
}

func checkLayout(ctx context.Context, root *os.Root) ([]byte, error) {
	metadata, err := root.Lstat(".git")
	if err != nil || !metadata.IsDir() {
		return nil, errors.New("workspace must be the root of an ordinary Git checkout")
	}
	repo, err := root.OpenRoot(".git")
	if err != nil {
		return nil, errors.New("Git metadata directory is unavailable")
	}
	defer repo.Close()
	// Walk only metadata. Reject indirections rather than asking Git to resolve them.
	count := 0
	err = fs.WalkDir(repo.FS(), ".", func(path string, item fs.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		count++
		if err != nil || count > 100000 || (!item.IsDir() && !item.Type().IsRegular()) {
			return errors.New("unsupported Git metadata layout")
		}
		switch strings.ToLower(path) {
		case "commondir", "gitdir", "config.worktree", "objects/info/alternates", "objects/info/http-alternates", "boba-no-repository":
			return errors.New("linked worktrees and external Git metadata are unsupported")
		}
		if strings.HasSuffix(strings.ToLower(path), ".promisor") {
			return errors.New("partial clones are unsupported")
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("unsupported Git metadata layout or repository indirection")
	}
	for _, name := range []string{"objects", "refs"} {
		info, err := repo.Lstat(name)
		if err != nil || !info.IsDir() {
			return nil, errors.New("unsupported Git metadata layout")
		}
	}
	for _, name := range []string{"HEAD", "config"} {
		info, err := repo.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("unsupported Git metadata layout")
		}
	}
	file, err := repo.Open("config")
	if err != nil {
		return nil, errors.New("Git configuration is unavailable")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxOutput+1))
	if err != nil || len(data) > maxOutput {
		return nil, errors.New("Git configuration could not be read within limits")
	}
	return data, nil
}

func supportedConfig(output string) bool {
	for _, record := range strings.Split(strings.TrimSuffix(output, "\x00"), "\x00") {
		key, value, ok := strings.Cut(record, "\n")
		if !ok {
			return false
		}
		switch key {
		case "core.repositoryformatversion":
			if value != "0" {
				return false
			}
		case "core.bare":
			if value != "false" {
				return false
			}
		case "core.filemode", "core.logallrefupdates", "core.ignorecase", "core.symlinks", "core.precomposeunicode",
			"core.autocrlf", "core.eol", "core.safecrlf", "core.protectntfs", "core.protecthfs",
			"user.name", "user.email":
		default:
			section, rest, _ := strings.Cut(key, ".")
			lastDot := strings.LastIndexByte(rest, '.')
			if lastDot < 1 {
				return false
			}
			field := rest[lastDot+1:]
			switch section {
			case "remote":
				if field != "url" && field != "pushurl" && field != "fetch" && field != "push" {
					return false
				}
			case "branch":
				switch field {
				case "remote", "merge":
				case "vscode-merge-base":
					// Git does not use this editor metadata to run commands
					// or resolve references for Boba's read-only queries.
					if !validBranchSubsection(rest[:lastDot]) {
						return false
					}
				default:
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

// Match Git's literal branch-name rules without interpreting shorthand,
// expanding checkout syntax, or passing configuration to another command.
func validBranchSubsection(name string) bool {
	if name == "" || name == "HEAD" || name[0] == '-' || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") {
		return false
	}
	for _, c := range name {
		if c <= ' ' || c == 127 || strings.ContainsRune("~^:?*[\\", c) {
			return false
		}
	}
	for component := range strings.SplitSeq(name, "/") {
		if component == "" || strings.HasPrefix(component, ".") || strings.HasSuffix(component, ".lock") {
			return false
		}
	}
	return true
}
