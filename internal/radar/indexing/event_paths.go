package indexing

import (
	"context"
	"errors"
	"os"
	"strings"
)

// EventPath permits only portable paths with safe names. Present source files
// are inspected separately with the same root-anchored rules as retrieval.
func EventPath(path string) bool {
	if !portablePath(path) || sensitive.MatchString(path) {
		return false
	}
	parts := strings.Split(path, "/")
	for _, part := range parts[:len(parts)-1] {
		if excludedDirectory(part) {
			return false
		}
	}
	base := strings.ToLower(parts[len(parts)-1])
	return language(path) != "" || DependencyPath(path) || base == "go.work.sum"
}

func DependencyPath(path string) bool {
	switch path {
	case "go.mod", "go.sum", "go.work", "package.json", "package-lock.json", "pnpm-lock.yaml", "yarn.lock", "Cargo.toml", "Cargo.lock", "pyproject.toml", "requirements.txt":
		return true
	}
	return false
}

func EventFile(ctx context.Context, root *os.Root, path string) (string, error) {
	if !EventPath(path) {
		return "", nil
	}
	if DependencyPath(path) || path == "go.work.sum" {
		info, err := root.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return "missing", nil
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() > 256<<10 {
			return "", nil
		}
		data, err := readRegular(root, path, info, 256<<10)
		if err != nil || !safeSource(data) {
			return "", nil
		}
		return sum(data), nil
	}
	checked, err := inspectIndexedPath(ctx, root, path)
	switch {
	case err != nil:
		return "", err
	case checked.missing:
		return "missing", nil
	case checked.data != nil:
		return sum(checked.data), nil
	default:
		return "", nil
	}
}
