package filesystem

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"boba/internal/tools"
	"boba/internal/workspace"
)

func TestWorkspaceWriteTools(t *testing.T) {
	dir := t.TempDir()
	root, err := workspace.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]tools.Tool{}
	for _, tool := range NewWriteTools(root) {
		entries[tool.Name()] = tool
	}
	run := func(name string, args map[string]string, status, detail string) {
		t.Helper()
		data, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		output, err := entries[name].Execute(t.Context(), data)
		if err != nil || !strings.Contains(output, `"status":"`+status+`"`) || !strings.Contains(output, detail) {
			t.Fatalf("%s %v: %q, %v", name, args, output, err)
		}
	}
	run("create_directory", map[string]string{"path": "pkg"}, "ok", "pkg")
	run("create_directory", map[string]string{"path": "pkg"}, "error", "already exists")
	run("write_file", map[string]string{"path": "pkg/code.go", "content": "package pkg\nvar v = 41\n"}, "ok", "code.go")
	run("write_file", map[string]string{"path": "pkg/code.go", "content": "overwrite"}, "error", "already exists")
	path := filepath.Join(dir, "pkg", "code.go")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	run("edit_file", map[string]string{"path": "pkg/code.go", "old_text": "41", "new_text": "42"}, "ok", "code.go")
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "package pkg\nvar v = 42\n" {
		t.Fatalf("edited bytes: %q, %v", got, err)
	}
	after, err := os.Stat(path)
	if err != nil || after.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("file permissions changed: %v, %v", after, err)
	}
	run("edit_file", map[string]string{"path": "pkg/code.go", "old_text": "41", "new_text": "43"}, "error", "match exactly once")
	run("write_file", map[string]string{"path": "many.txt", "content": "aaa"}, "ok", "many.txt")
	run("edit_file", map[string]string{"path": "many.txt", "old_text": "aa", "new_text": "b"}, "error", "match exactly once")
	run("write_file", map[string]string{"path": "large.txt", "content": strings.Repeat("é", maxReadBytes)}, "error", "48 KiB")
	for _, path := range []string{"../escape.go", `..\escape.go`, filepath.Join(dir, "absolute.go"), ".git/config", ".env", "secret.sqlite3-wal", ".aws/credentials", "server.key"} {
		run("write_file", map[string]string{"path": path, "content": "x"}, "error", "workspace path")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := entries["write_file"].Execute(canceled, json.RawMessage(`{"path":"canceled.go","content":"x"}`)); err != context.Canceled {
		t.Fatalf("canceled write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "canceled.go")); !os.IsNotExist(err) {
		t.Fatalf("canceled write published a file: %v", err)
	}
}

func TestWorkspaceWritesRejectSymlinkEscape(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	file := filepath.Join(outside, "target.go")
	if err := os.WriteFile(file, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "linked")
	if err := os.Symlink(outside, link); err != nil {
		if runtime.GOOS != "windows" {
			t.Skipf("symlinks unavailable: %v", err)
		}
		system := os.Getenv("SystemRoot")
		if !filepath.IsAbs(system) {
			t.Skip("Windows directory unavailable for junction test")
		}
		powershell := filepath.Join(system, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		cmd := exec.CommandContext(t.Context(), powershell, "-NoProfile", "-NonInteractive", "-Command",
			"New-Item -ItemType Junction -Path $env:BOBA_TEST_LINK -Target $env:BOBA_TEST_TARGET -ErrorAction Stop | Out-Null")
		cmd.Env = append(os.Environ(), "BOBA_TEST_LINK="+link, "BOBA_TEST_TARGET="+outside)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("junction creation unavailable: %v (%s)", err, output)
		}
		t.Log("used a directory junction because symbolic-link creation requires extra privileges")
	}
	root, err := workspace.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range NewWriteTools(root) {
		args := map[string]string{"path": "linked/new"}
		switch tool.Name() {
		case "write_file":
			args["content"] = "changed"
		case "edit_file":
			args["path"], args["old_text"], args["new_text"] = "linked/target.go", "original", "mutated"
		}
		data, _ := json.Marshal(args)
		got, err := tool.Execute(t.Context(), data)
		if err != nil || !strings.Contains(got, `"status":"error"`) {
			t.Fatalf("%s: %q, %v", tool.Name(), got, err)
		}
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "original" {
		t.Fatalf("outside file changed: %q, %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "new")); !os.IsNotExist(err) {
		t.Fatalf("outside mutation: %v", err)
	}
}
