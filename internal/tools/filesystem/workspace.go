// Package filesystem implements bounded workspace inspection and edits.
package filesystem

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

const maxReadBytes = 48 << 10

func localPath(input string) (string, error) {
	if len(input) > 1024 || !filepath.IsLocal(input) || strings.ContainsAny(input, ":\x00") {
		return "", errors.New("expected a workspace-relative path")
	}
	input = strings.ReplaceAll(input, "\\", "/")
	for _, part := range strings.Split(input, "/") {
		if part == ".." || (part != "." && strings.TrimRight(part, " .") != part) || hidden(part) {
			return "", errors.New("workspace path is not allowed")
		}
	}
	// Revalidate after normalizing both kinds of separators.
	input = filepath.FromSlash(input)
	if !filepath.IsLocal(input) {
		return "", errors.New("expected a workspace-relative path")
	}
	return filepath.Clean(input), nil
}

func hidden(name string) bool {
	lower := strings.ToLower(name)
	switch lower {
	case ".git", ".gitconfig", ".git-credentials", ".ssh", ".aws", ".azure", ".gnupg", ".docker", ".kube",
		".netrc", "_netrc", ".npmrc", ".env", ".envrc", ".boba", "credentials", "credentials.json",
		"secrets", "secrets.json", "secrets.yaml", "secrets.yml":
		return true
	}
	if strings.HasPrefix(lower, ".env.") || strings.HasPrefix(lower, ".boba-write-") ||
		(runtime.GOOS == "windows" && strings.Contains(lower, "~")) {
		return true
	}
	database := lower
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		database = strings.TrimSuffix(database, suffix)
	}
	switch filepath.Ext(database) {
	case ".db", ".sqlite", ".sqlite3", ".pem", ".key", ".p12", ".pfx":
		return true
	}
	return false
}

func inspect(root *os.Root, path string) (fs.FileInfo, error) {
	current := "."
	var info fs.FileInfo
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		var err error
		info, err = root.Lstat(current)
		if err != nil {
			return nil, safePathError(err)
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return nil, errors.New("only regular files and directories are supported")
		}
	}
	return info, nil
}

func safePathError(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("workspace path does not exist")
	case errors.Is(err, fs.ErrPermission):
		return errors.New("permission denied for workspace path")
	default:
		return errors.New("could not access workspace path")
	}
}

func read(ctx context.Context, root *os.Root, path string, info fs.FileInfo) (string, error) {
	if !info.Mode().IsRegular() || info.Size() > maxReadBytes {
		return "", errors.New("expected a regular text file no larger than 48 KiB")
	}
	file, err := openRead(root, path)
	if err != nil {
		return "", safePathError(err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return "", errors.New("workspace file changed during open")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxReadBytes+1))
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", safePathError(err)
	}
	if len(data) > maxReadBytes || !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 {
		return "", errors.New("expected UTF-8 text no larger than 48 KiB")
	}
	return string(data), nil
}
