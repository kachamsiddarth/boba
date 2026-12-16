package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolsManagementCommands(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("APPDATA", configDir)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("HOME", configDir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(input string, args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		cmd := newRootCommand(&out, &stderr, os.LookupEnv)
		cmd.SetIn(strings.NewReader(input))
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v (%s)", args, err, &stderr)
		}
		return out.String()
	}
	project := filepath.Join(t.TempDir(), "starter")
	if out := run("starter\nTest tool\ngo\n"+project+"\ninspect\nread\n", "tools", "create"); !strings.Contains(out, "Starter project created") {
		t.Fatal(out)
	}
	run("", "tools", "add", "helper", "--command", exe)
	if out := run("", "tools", "list"); !strings.Contains(out, "helper") || !strings.Contains(out, "calculator") {
		t.Fatal(out)
	}
	run("", "tools", "remove", "helper")
	if out := run("", "tools", "list"); strings.Contains(out, "helper") {
		t.Fatal(out)
	}
}
