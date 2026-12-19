package git

import (
	"context"
	"errors"
	"strings"

	"boba/internal/workspace"
)

type Observation struct {
	Branch   string
	Branches []string
	Tips     map[string]string
	Commits  []string
	Paths    map[string]string
}

// Observe uses the same hardened Git runner as the read-only agent tools.
func Observe(ctx context.Context, root *workspace.Root) (Observation, error) {
	var result Observation
	r, err := newRunner(root)
	if err != nil {
		return result, err
	}
	status, err := r.run(ctx, "status", "--porcelain=v1", "-z", "--branch", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return result, err
	}
	records := strings.Split(strings.TrimSuffix(status, "\x00"), "\x00")
	if !strings.HasPrefix(records[0], "## ") {
		return result, errors.New("invalid Git status")
	}
	header := strings.TrimPrefix(records[0], "## ")
	if branch, ok := strings.CutPrefix(header, "No commits yet on "); ok {
		result.Branch = branch
	} else {
		result.Branch, _, _ = strings.Cut(header, "...")
		if strings.HasPrefix(result.Branch, "HEAD ") {
			result.Branch = ""
		}
		recent, err := r.run(ctx, "log", "--no-notes", "--no-show-signature", "--format=%H", "--first-parent", "--max-count=65", "HEAD", "--")
		if err != nil {
			return result, err
		}
		result.Commits = strings.Fields(recent)
	}
	branches, err := r.run(ctx, "for-each-ref", "--count=257", "--format=%(refname:short) %(objectname)", "refs/heads/")
	if err != nil {
		return result, err
	}
	result.Tips = make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSpace(branches), "\n") {
		if line == "" {
			continue
		}
		branch, sha, ok := strings.Cut(line, " ")
		if !ok || !validCommit(sha) {
			return result, errors.New("invalid Git reference")
		}
		result.Branches = append(result.Branches, branch)
		result.Tips[branch] = sha
	}
	if len(result.Branches) > 256 || len(records) > 513 {
		return result, errors.New("Git observation exceeds limits")
	}
	result.Paths = make(map[string]string)
	for i := 1; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 || record[2] != ' ' {
			return result, errors.New("invalid Git status path")
		}
		result.Paths[record[3:]] = record[:2]
		if strings.ContainsAny(record[:2], "RC") {
			i++
			if i >= len(records) {
				return result, errors.New("invalid Git rename")
			}
			result.Paths[records[i]] = " D"
		}
	}
	if len(result.Commits) > 0 {
		head, err := r.run(ctx, "rev-parse", "--verify", "HEAD")
		if err != nil || strings.TrimSpace(head) != result.Commits[0] {
			return result, errors.New("Git HEAD changed during observation")
		}
		if result.Branch != "" && result.Tips[result.Branch] != result.Commits[0] {
			return result, errors.New("Git branch changed during observation")
		}
	}
	return result, nil
}

func validCommit(commit string) bool {
	return (len(commit) == 40 || len(commit) == 64) && strings.Trim(commit, "0123456789abcdef") == ""
}

func ChangedPaths(ctx context.Context, root *workspace.Root, commit string) ([]string, error) {
	if !validCommit(commit) {
		return nil, errors.New("invalid Git commit ID")
	}
	r, err := newRunner(root)
	if err != nil {
		return nil, err
	}
	result, err := r.run(ctx, "diff-tree", "--root", "--first-parent", "-m", "-r", "--no-ext-diff", "--no-textconv", "--no-commit-id",
		"--name-only", "--no-renames", "-z", commit, "--")
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(result, "\x00"), "\x00"), nil
}
