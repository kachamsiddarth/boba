package filesystem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"boba/internal/workspace"
)

func workspaceRoot(t *testing.T, path string) *workspace.Root {
	t.Helper()
	root, err := workspace.New(path)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func execute(t *testing.T, root, name, input string) (string, error) {
	t.Helper()
	for _, tool := range NewTools(workspaceRoot(t, root)) {
		if tool.Name() == name {
			return tool.Execute(context.Background(), json.RawMessage(input))
		}
	}
	t.Fatalf("missing tool %s", name)
	return "", nil
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceTools(t *testing.T) {
	root := t.TempDir()
	put(t, filepath.Join(root, "README.md"), "hello\n")
	put(t, filepath.Join(root, "src", "main.go"), "// TODO: finish")
	put(t, filepath.Join(root, "src", "done.go"), "package src")
	put(t, filepath.Join(root, ".env"), "secret")
	put(t, filepath.Join(root, ".git", "config"), "unavailable")
	for _, name := range []string{"sessions.db", "sessions.db-journal", "sessions.db-wal", "sessions.db-shm"} {
		put(t, filepath.Join(root, name), "private session data")
		raw, _ := json.Marshal(options{Path: name})
		if _, err := execute(t, root, "read_file", string(raw)); err == nil {
			t.Errorf("read session storage %s", name)
		}
	}
	for _, tc := range []struct{ name, input, want string }{
		{"list_directory", `{"path":"."}`, `{"paths":["README.md","src"],"truncated":false}`},
		{"read_file", `{"path":"README.md"}`, "hello\n"},
		{"search_files", `{"path":".","pattern":"*.go","contains":"TODO"}`, `{"paths":["src/main.go"],"truncated":false}`},
	} {
		got, err := execute(t, root, tc.name, tc.input)
		if err != nil || got != tc.want {
			t.Errorf("%s = %q,%v; want %q", tc.name, got, err, tc.want)
		}
	}
	got, err := execute(t, root, "file_info", `{"path":"README.md"}`)
	var info struct {
		Name, Type, Modified string
		Size                 int
	}
	if err != nil || json.Unmarshal([]byte(got), &info) != nil || info.Name != "README.md" || info.Type != "file" || info.Size != 6 || info.Modified == "" {
		t.Fatalf("metadata=%q error=%v", got, err)
	}
}

func TestWorkspaceBlocksInvalidPaths(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "private.txt")
	put(t, outside, "outside sentinel")
	put(t, filepath.Join(root, "large.txt"), strings.Repeat("x", maxReadBytes+1))
	put(t, filepath.Join(root, "binary.txt"), "hi\x00there")
	put(t, filepath.Join(root, ".env"), "hidden")
	for _, path := range []string{"", "..", "sub/../../private.txt", "..\\private.txt", outside, "C:secret", "sample:stream", ".env", ".git/config", "missing", "large.txt", "binary.txt", "."} {
		raw, _ := json.Marshal(options{Path: path})
		if result, err := execute(t, root, "read_file", string(raw)); err == nil || result != "" || strings.Contains(err.Error(), root) {
			t.Errorf("read %q returned %q,%v", path, result, err)
		}
	}
	t.Run("symlink escapes", func(t *testing.T) {
		if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := execute(t, root, "read_file", `{"path":"link"}`); err == nil {
			t.Fatal("read external symlink")
		}
		if err := os.Symlink(filepath.Dir(outside), filepath.Join(root, "linked-dir")); err != nil {
			t.Skipf("directory symlinks unavailable: %v", err)
		}
		if _, err := execute(t, root, "read_file", `{"path":"linked-dir/private.txt"}`); err == nil {
			t.Fatal("followed external directory symlink")
		}
		got, err := execute(t, root, "search_files", `{"path":".","pattern":"private.txt"}`)
		if err != nil || strings.Contains(got, "private.txt") {
			t.Fatalf("search=%q error=%v", got, err)
		}
	})
}

func TestSearchLimitsAndCancellation(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, filepath.FromSlash(strings.Repeat("d/", maxDepth+1)), "deep.go")
	put(t, deep, "package deep")
	result := func() entries {
		got, err := execute(t, root, "search_files", `{"path":".","pattern":"*.go"}`)
		var out entries
		if err != nil || json.Unmarshal([]byte(got), &out) != nil {
			t.Fatalf("search=%q error=%v", got, err)
		}
		return out
	}
	if got := result(); !got.Truncated || len(got.Paths) != 0 {
		t.Fatalf("depth limit output=%+v", got)
	}
	for i := 0; i <= maxMatches; i++ {
		put(t, filepath.Join(root, fmt.Sprintf("%03d.go", i)), "package x")
	}
	if got := result(); !got.Truncated || len(got.Paths) != maxMatches || !slices.IsSorted(got.Paths) {
		t.Fatalf("result limit output=%+v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewTools(workspaceRoot(t, root))[0].Execute(ctx, json.RawMessage(`{"path":"."}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error=%v", err)
	}
}
