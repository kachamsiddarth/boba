package skills

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writePackage(t *testing.T, root, name, document string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func document(name, description, body string) string {
	return "---\nname: " + name + "\ndescription: " + description + "\n---\n" + body
}

func TestDiscoveryPrecedenceAndLazyLoading(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	dir := writePackage(t, first, "a", document("a", "First", "first body"))
	writePackage(t, second, "a", document("a", "Duplicate", "duplicate body"))
	writePackage(t, first, "z", document("z", "Last", "last body"))
	c, err := Discover(t.Context(), []string{filepath.Join(first, "missing"), first, second})
	if err != nil {
		t.Fatal(err)
	}
	got := c.Entries()
	if len(got) != 2 || got[0].Name != "a" || got[1].Name != "z" || got[0].Description != "First" || len(c.Diagnostics()) != 1 {
		t.Fatalf("unexpected catalog: %+v, %+v", got, c.Diagnostics())
	}
	writePackage(t, first, "a", document("a", "First", "updated body"))
	for range 2 {
		if body, err := c.Load(t.Context(), "a"); err != nil || body != "updated body" {
			t.Fatalf("%q, %v", body, err)
		}
	}
	if _, err := c.Restrict([]string{"z"}).Load(t.Context(), "a"); err == nil {
		t.Fatal("out-of-scope skill loaded")
	}
	if _, err := c.Load(t.Context(), "missing"); err == nil {
		t.Fatal("unknown skill loaded")
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Load(t.Context(), "a"); err == nil {
		t.Fatal("changed malformed skill loaded")
	}
}

func TestMetadataValidation(t *testing.T) {
	for _, tc := range []struct{ dir, header string }{
		{"invalid--name", "name: invalid--name\ndescription: Works"},
		{"valid", "name: different\ndescription: Works"},
		{"valid", "name: valid\ndescription: ''"},
		{"valid", "name: valid"},
		{"valid", "name: valid\ndescription: ["},
		{"valid", "name: valid\ndescription: Good\ndescription: Duplicate"},
		{"valid", "name: valid\ndescription: " + strings.Repeat("x", 1025)},
		{"valid", "name: valid\ndescription: Good\nmetadata: {key: false}"},
	} {
		if _, err := parseMetadata(tc.header, tc.dir); err == nil {
			t.Errorf("accepted invalid header for %s", tc.dir)
		}
	}
	m, err := parseMetadata("name: valid\ndescription: Good\nlicense: MIT\ncompatibility: Go\nmetadata: {version: '1'}\nallowed-tools: run_command", "valid")
	if err != nil || m.Metadata["version"] != "1" || m.License != "MIT" || m.Compatibility != "Go" {
		t.Fatalf("%+v, %v", m, err)
	}
}

func TestResourcesStayWithinPackage(t *testing.T) {
	root := t.TempDir()
	dir := writePackage(t, root, "alpha", document("alpha", "Alpha", "alpha body"))
	writePackage(t, root, "oversized", document("oversized", "Oversized", strings.Repeat("a", maxFile)))
	if err := os.Mkdir(filepath.Join(dir, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	script := "package main"
	if err := os.WriteFile(filepath.Join(dir, "scripts", "check.go"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "large.txt"), []byte(strings.Repeat("a", maxFile+1)), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Discover(t.Context(), []string{root})
	if err != nil || len(c.Entries()) != 1 || len(c.Diagnostics()) != 1 {
		t.Fatalf("%+v, %v", c, err)
	}
	if content, err := c.Resource(t.Context(), "alpha", "scripts/check.go"); err != nil || content != script {
		t.Fatalf("%q, %v", content, err)
	}
	for _, path := range []string{"../oversized/SKILL.md", "/etc/passwd", "C:/Windows/file", "scripts\\check.go", "large.txt", "SKILL.md"} {
		if _, err := c.Resource(t.Context(), "alpha", path); err == nil {
			t.Errorf("allowed %q", path)
		}
	}
}

func TestSymlinkEscape(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	dir := writePackage(t, root, "alpha", document("alpha", "Alpha", "body"))
	out := writePackage(t, outside, "outside", document("outside", "Outside", "secret"))
	link := filepath.Join(dir, "escape")
	if err := os.Symlink(out, link); err != nil {
		if runtime.GOOS != "windows" {
			t.Skipf("symlink unavailable: %v", err)
		}
		cmd := exec.CommandContext(t.Context(), filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"),
			"/d", "/c", "mklink", "/j", link, out)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("junction unavailable: %v (%s)", err, output)
		}
	}
	c, err := Discover(t.Context(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resource(t.Context(), "alpha", "escape/SKILL.md"); err == nil {
		t.Fatal("symlink escaped skill directory")
	}
}
