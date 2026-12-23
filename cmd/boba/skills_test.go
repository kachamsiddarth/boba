package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillsCommands(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	dir := filepath.Join(root, ".agents", "skills", "review")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: review\ndescription: Review Go code\n---\nPrivate fixture body"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guide.md"), []byte("guide"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(root, "boba.yaml")
	if err := os.WriteFile(cfg, []byte("workspace:\n  root: .\nskills:\n  enabled: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, string, error) {
		var out, diagnostics bytes.Buffer
		cmd := newRootCommand(&out, &diagnostics, nil)
		cmd.SetArgs(append([]string{"--config", cfg, "skills"}, args...))
		err := cmd.ExecuteContext(t.Context())
		return out.String(), diagnostics.String(), err
	}
	if out, _, err := run("list"); err != nil || !strings.Contains(out, "review [valid metadata]") {
		t.Fatalf("%q, %v", out, err)
	}
	out, _, err := run("show", "review")
	if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, "guide.md") || strings.Contains(out, "Private fixture body") {
		t.Fatalf("%q, %v", out, err)
	}
	if out, _, err := run("validate"); err != nil || !strings.Contains(out, "1 valid") {
		t.Fatalf("%q, %v", out, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("broken secret fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, diagnostic, err := run("validate"); err == nil || strings.Contains(diagnostic, "secret fixture") {
		t.Fatalf("unexpected validation: %q, %v", diagnostic, err)
	}
}
