package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestCommands(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tt := range []struct {
		name    string
		args    []string
		want    string
		wantErr bool
	}{
		{"root", nil, "Usage:", false},
		{"help", []string{"--help"}, "version", false},
		{"version", []string{"version"}, "boba dev\n", false},
		{"version flag", []string{"--version"}, "boba dev\n", false},
		{"version help", []string{"version", "--help"}, "Print the Boba version", false},
		{"unknown command", []string{"tools"}, "", true},
		{"run missing message", []string{"run"}, "", true},
		{"run extra message", []string{"run", "one", "two"}, "", true},
		{"run blank message", []string{"run", " \t"}, "", true},
		{"run missing configuration", []string{"run", "hello"}, "", true},
		{"tui help", []string{"tui", "--help"}, "Open an interactive Boba conversation", false},
		{"tui redirected output", []string{"tui"}, "", true},
		{"tui extra argument", []string{"tui", "unexpected"}, "", true},
		{"unknown flag", []string{"--unknown"}, "", true},
		{"root argument", []string{"unexpected"}, "", true},
		{"version argument", []string{"version", "unexpected"}, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			cmd := newRootCommand(&out, &stderr, nil)
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v; want error %v", err, tt.wantErr)
			}
			if !strings.Contains(out.String(), tt.want) {
				t.Fatalf("output = %q; want %q", out.String(), tt.want)
			}
			if stderr.Len() != 0 {
				t.Fatalf("unexpected stderr: %s", &stderr)
			}
		})
	}
}

func TestHelpSkipsConfiguration(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"version", "--help"}, {"run", "--help"}, {"tui", "--help"}, {}} {
		var out bytes.Buffer
		cmd := newRootCommand(&out, &out, func(string) (string, bool) { t.Fatal("help read environment"); return "", false })
		cmd.SetArgs(append([]string{"--config", "nonexistent.yaml"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRootAndTUIExplainInteractiveLaunch(t *testing.T) {
	var help bytes.Buffer
	root := newRootCommand(&help, &help, nil)
	root.SetArgs([]string{})
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(help.String(), "Usage:") ||
		!strings.Contains(help.String(), "Open the interactive terminal with boba tui.") {
		t.Fatalf("bare command omitted the launch guidance: %s", &help)
	}

	var output bytes.Buffer
	command := newRootCommand(&output, &output, func(string) (string, bool) {
		t.Fatal("redirected TUI launch read the environment")
		return "", false
	})
	command.SetIn(strings.NewReader(""))
	command.SetArgs([]string{"--config", "missing.yaml", "tui"})
	err := command.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), "TUI terminal setup") ||
		!strings.Contains(err.Error(), "without piping or redirecting") {
		t.Fatalf("redirected launch did not explain the terminal requirement: %v", err)
	}
}

func TestLogLevelFlagOverridesEnvironment(t *testing.T) {
	var out, stderr bytes.Buffer
	cmd := newRootCommand(&out, &stderr, func(name string) (string, bool) {
		if name != "BOBA_LOG_LEVEL" {
			t.Fatalf("unexpected environment lookup: %s", name)
		}
		return "invalid", true
	})
	cmd.SetArgs([]string{"version", "--log-level", "debug"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if out.String() != "boba dev\n" || !strings.Contains(stderr.String(), `"level":"DEBUG"`) {
		t.Fatalf("stdout = %q; stderr = %q", &out, &stderr)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestVersionOutputFailure(t *testing.T) {
	want := errors.New("output unavailable")
	var stderr bytes.Buffer
	cmd := newRootCommand(failingWriter{want}, &stderr, nil)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); !errors.Is(err, want) {
		t.Fatalf("error = %v; want %v", err, want)
	}
}
