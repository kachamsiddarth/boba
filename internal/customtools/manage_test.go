package customtools

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreAndManagement(t *testing.T) {
	store := Store{Path: filepath.Join(t.TempDir(), "registry.json")}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	manage := func(action string, args ...string) error {
		return Manage(context.Background(), store, nil, action, args, &out, nil)
	}
	if err := manage("add", "first", "--command", exe); err != nil {
		t.Fatal(err)
	}
	if err := manage("add", "second", "--command", exe, "--env", "EXAMPLE=EXAMPLE_SOURCE"); err != nil {
		t.Fatal(err)
	}
	if err := manage("add", "first", "--command", exe); err == nil {
		t.Fatal("overwrote existing server")
	}
	if err := manage("add", "../bad", "--command", exe); err == nil {
		t.Fatal("accepted invalid name")
	}
	if err := manage("add", "bad", "--command", exe, "--env", "TOKEN=literal secret"); err == nil {
		t.Fatal("accepted invalid env")
	}
	if err := manage("remove", "second"); err != nil {
		t.Fatal(err)
	}
	entries, err := store.Load()
	if err != nil || len(entries) != 1 || entries["first"].Command != exe {
		t.Fatalf("entries=%v error=%v", entries, err)
	}
	if err := manage("list"); err != nil || !strings.Contains(out.String(), "first") {
		t.Fatalf("list: %v", err)
	}
}

func TestWizardCreatesStandaloneStarter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "starter")
	answers := []string{"starter", "Inspect a project", "go", path, "inspect", "read-only"}
	var out bytes.Buffer
	i := 0
	err := Manage(context.Background(), Store{}, nil, "create", nil, &out, func(string) (string, error) {
		value := answers[i]
		i++
		return value, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"go.mod", "main.go", "tools/example.go", "tests/example_test.go", "README.md", "boba-tool.json"} {
		if _, err := os.Stat(filepath.Join(path, filepath.FromSlash(name))); err != nil {
			t.Fatal(err)
		}
	}
	mod, _ := os.ReadFile(filepath.Join(path, "go.mod"))
	if strings.Contains(string(mod), path) || !strings.Contains(string(mod), "github.com/boba-ai/boba/toolsdk") {
		t.Fatal("invalid module reference")
	}
	if err := Create(Project{Name: "starter", Description: "test", Language: "go", Directory: path, Tool: "inspect", Capability: "read"}); err == nil {
		t.Fatal("overwrote project")
	}
}

func TestSplitArguments(t *testing.T) {
	args, err := SplitArguments(`add weather --command "C:\Tools Dir\weather.exe"`)
	if err != nil || len(args) != 4 || args[3] != `C:\Tools Dir\weather.exe` {
		t.Fatalf("%q %v", args, err)
	}
	if _, err := SplitArguments(`"unfinished`); err == nil {
		t.Fatal("accepted unclosed quote")
	}
}
