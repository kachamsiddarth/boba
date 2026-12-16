package inspector

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestBoundedWorkspaceScan(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{".git", "node_modules", "cmd"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"go.mod": "module example", "cmd/main.go": "package main\nfunc main() {}",
		".git/hidden.go": "package main", "node_modules/hidden.js": "secret",
		"credentials.go": "secret", "binary.go": "\x00binary",
	} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	report, err := Repository(context.Background(), Input{Workspace: root})
	if err != nil || report.FilesInspected != 2 || !slices.Contains(report.EntryPoints, "cmd/main.go") ||
		!slices.Contains(report.Manifests, "go.mod") {
		t.Fatalf("report=%+v error=%v", report, err)
	}
	if _, err := Module(context.Background(), Input{Workspace: root, Module: "../outside"}); err == nil {
		t.Fatal("accepted traversal")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Repository(ctx, Input{Workspace: root}); err == nil {
		t.Fatal("ignored cancellation")
	}
}
