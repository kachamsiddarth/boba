package git

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"boba/internal/tools"
	"boba/internal/workspace"
)

// checkout builds a synthetic loose-object checkout without mutating Git commands.
func checkout(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(name string, data []byte) {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	object := func(kind string, data []byte) [20]byte {
		raw := append([]byte(fmt.Sprintf("%s %d\x00", kind, len(data))), data...)
		id := sha1.Sum(raw)
		name := hex.EncodeToString(id[:])
		var contents bytes.Buffer
		z := zlib.NewWriter(&contents)
		if _, err := z.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		write(".git/objects/"+name[:2]+"/"+name[2:], contents.Bytes())
		return id
	}
	blob := object("blob", []byte("before\n"))
	tree := object("tree", append([]byte("100644 example.txt\x00"), blob[:]...))
	commit := object("commit", fmt.Appendf(nil, "tree %x\nauthor Test <test@example.invalid> 1700000000 +0000\ncommitter Test <test@example.invalid> 1700000000 +0000\n\nInitial fixture\n", tree))
	write(".git/HEAD", []byte("ref: refs/heads/main\n"))
	write(".git/refs/heads/main", fmt.Appendf(nil, "%x\n", commit))
	write(".git/config", []byte("[core]\nrepositoryformatversion = 0\nbare = false\nfilemode = false\n"))
	var index bytes.Buffer
	index.WriteString("DIRC")
	index.Write(binary.BigEndian.AppendUint32(nil, 2))
	index.Write(binary.BigEndian.AppendUint32(nil, 1))
	entry := make([]byte, 62)
	binary.BigEndian.PutUint32(entry[24:28], 0100644)
	binary.BigEndian.PutUint32(entry[36:40], 7)
	copy(entry[40:60], blob[:])
	binary.BigEndian.PutUint16(entry[60:62], uint16(len("example.txt")))
	entry = append(entry, "example.txt"...)
	entry = append(entry, make([]byte, 8-len(entry)%8)...)
	index.Write(entry)
	check := sha1.Sum(index.Bytes())
	index.Write(check[:])
	write(".git/index", index.Bytes())
	write("example.txt", []byte("after\n"))
	return root
}

func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	data := map[string]string{}
	err := filepath.WalkDir(root, func(path string, item fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if item.IsDir() {
			return nil
		}
		content, err := os.ReadFile(path)
		data[path] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func toolSet(t *testing.T, root string) map[string]tools.Tool {
	t.Helper()
	anchor, err := workspace.New(root)
	if err != nil {
		t.Fatal(err)
	}
	set, err := NewTools(anchor)
	if err != nil {
		t.Skipf("Git fixture tests require Git: %v", err)
	}
	result := map[string]tools.Tool{}
	for _, tool := range set {
		result[tool.Name()] = tool
	}
	return result
}

func TestGitQueriesReadOnly(t *testing.T) {
	root := checkout(t)
	set := toolSet(t, root)
	before := snapshot(t, root)
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("GIT_WORK_TREE", t.TempDir())
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.worktree")
	t.Setenv("GIT_CONFIG_VALUE_0", t.TempDir())
	t.Setenv("GIT_EXTERNAL_DIFF", "must-not-run")
	configPath := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(configPath, []byte("[core]\nworktree = /not-the-workspace\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", configPath)
	t.Setenv("GIT_CONFIG_SYSTEM", configPath)
	for _, tc := range []struct{ name, input, want string }{
		{"git_status", "{}", " M example.txt"},
		{"git_log", `{"limit":1}`, "Initial fixture"},
		{"git_diff", "{}", "+after"},
		{"git_diff", `{"staged":true}`, ""},
		{"git_branches", "{}", "main"},
	} {
		got, err := set[tc.name].Execute(context.Background(), json.RawMessage(tc.input))
		if err != nil || (tc.want != "" && !strings.Contains(got, tc.want)) || (tc.want == "" && got != "") {
			t.Errorf("%s %s = %q, %v; want %q", tc.name, tc.input, got, err, tc.want)
		}
	}
	if after := snapshot(t, root); !reflect.DeepEqual(before, after) {
		t.Fatal("Git queries modified the checkout")
	}
}

func TestGitRejectsUnsafeRepositories(t *testing.T) {
	noRepo := t.TempDir()
	if _, err := toolSet(t, noRepo)["git_status"].Execute(context.Background(), json.RawMessage("{}")); err == nil {
		t.Fatal("accepted non-repository")
	}
	for _, tc := range []struct{ name, path, content string }{
		{"linked checkout", ".git", "gitdir: ../other"},
		{"nested repository", "nested/.git", "gitdir: ../outside"},
		{"alternate objects", ".git/objects/info/alternates", "outside"},
		{"shared metadata", ".git/commondir", "outside"},
		{"promisor pack", ".git/objects/pack/fake.promisor", ""},
		{"config include", ".git/config", "[core]\nrepositoryformatversion=0\n[include]\npath=outside\n"},
		{"filter command", ".git/config", "[core]\nrepositoryformatversion=0\n[filter \"custom\"]\nclean=outside\n"},
		{"external worktree", ".git/config", "[core]\nrepositoryformatversion=0\nworktree=outside\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.path != ".git" {
				root = checkout(t)
			}
			path := filepath.Join(root, filepath.FromSlash(tc.path))
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := toolSet(t, root)["git_status"].Execute(context.Background(), json.RawMessage("{}")); err == nil {
				t.Fatal("accepted unsafe checkout")
			}
		})
	}
}

func TestGitBounds(t *testing.T) {
	root := checkout(t)
	set := toolSet(t, root)
	if _, err := set["git_log"].Execute(context.Background(), json.RawMessage(`{"limit":26}`)); err == nil {
		t.Fatal("accepted invalid commit count")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := set["git_status"].Execute(ctx, json.RawMessage("{}")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled status error=%v", err)
	}
	r := set["git_status"].(query).runner
	copy := *r
	copy.timeout = time.Nanosecond
	if _, err := copy.run(context.Background(), "status"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout error=%v", err)
	}
	copy.executable = filepath.Join(root, "missing-git-executable")
	if _, err := copy.command(context.Background(), nil, "--version"); err == nil {
		t.Fatal("missing executable succeeded")
	}
	content := strings.Repeat("long diff line with different characters\n", 2000)
	if err := os.WriteFile(filepath.Join(root, "example.txt"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := set["git_diff"].Execute(context.Background(), json.RawMessage("{}")); output != "" || !errors.Is(err, errOutputLimit) {
		t.Fatalf("oversized output bytes=%d error=%v", len(output), err)
	}
}
