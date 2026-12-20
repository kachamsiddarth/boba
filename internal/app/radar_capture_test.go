package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/radar/events"
)

func TestRadarCapturesSDKBuildThroughBothManagers(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("Go toolchain unavailable")
	}
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	for _, manager := range []string{"application", "run_service"} {
		t.Run(manager, func(t *testing.T) {
			data, project := t.TempDir(), t.TempDir()
			t.Setenv("APPDATA", data)
			t.Setenv("XDG_CONFIG_HOME", data)
			for name, content := range map[string]string{
				"go.mod":         "module fixture.example/build\n\ngo 1.22\n",
				"boba-tool.json": `{"version":1,"language":"go","package":".","output":"fixture"}`,
				"main.go":        "package main\nfunc main() { missingDiagnostic() }\n",
			} {
				if err := os.WriteFile(filepath.Join(project, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := config.Default()
			cfg.Integrations.GitHub.Enabled = false
			cfg.Radar = config.Radar{EventsEnabled: true, RepositoryRoots: []string{project},
				ExecutionCollector: true, PollInterval: "5s", RetentionDays: 30}
			application, err := New(cfg, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			manage := application.ManageTools
			if manager == "run_service" {
				service, err := application.newWorkspaceRunService(fakeProvider(func(context.Context, llm.Request) (llm.Response, error) {
					return llm.Response{}, errors.New("build should not invoke the provider")
				}), "fake", nil)
				if err != nil {
					t.Fatal(err)
				}
				defer service.Close()
				manage = service.ManageTools
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			var console bytes.Buffer
			err = manage(ctx, "build", []string{project}, &console, nil)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() <= 0 || !strings.Contains(console.String(), "undefined: missingDiagnostic") {
				t.Fatalf("expected original build failure, got %v\n%s", err, &console)
			}
			path, err := events.DefaultPath()
			if err != nil {
				t.Fatal(err)
			}
			s, err := events.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			c, err := s.Capsules(ctx, events.CapsuleQuery{Limit: 10})
			if err != nil || len(c) != 1 || c[0].Title != "Go build execution failed" {
				t.Fatalf("build capsule: %+v %v", c, err)
			}
			e, err := s.CapsuleExecutions(ctx, c[0].ID, 0, 10)
			if err != nil || len(e) != 1 || e[0].WorkingDirectory != "." || len(e[0].Arguments) != 5 ||
				!slices.Equal(e[0].Arguments[:3], []string{"build", "-mod=mod", "-o"}) || e[0].Arguments[4] != "." ||
				!strings.Contains(filepath.Base(e[0].Arguments[3]), "fixture") ||
				e[0].ExitCode == nil || *e[0].ExitCode != exit.ExitCode() {
				t.Fatalf("build arguments or outcome: %+v %v", e, err)
			}
			stderr, err := s.CapsuleOutput(ctx, c[0].ID, e[0].OperationID, "stderr")
			if err != nil || !strings.Contains(string(stderr.Content), "missingDiagnostic") {
				t.Fatalf("build stderr: %q %v", stderr.Content, err)
			}
			stdout, err := s.CapsuleOutput(ctx, c[0].ID, e[0].OperationID, "stdout")
			if err != nil || len(stdout.Content) != 0 {
				t.Fatalf("unexpected build stdout: %q %v", stdout.Content, err)
			}
			if err := os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\nfunc main() {}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := manage(ctx, "build", []string{project}, &console, nil); err != nil {
				t.Fatalf("expected a successful build: %v\n%s", err, &console)
			}
			if capsules, err := s.Capsules(ctx, events.CapsuleQuery{Limit: 10}); err != nil || len(capsules) != 1 {
				t.Fatalf("successful build unexpectedly created a capsule: %+v %v", capsules, err)
			}
			recorded, err := s.Events(ctx, events.Query{Repo: c[0].RepositoryID, Limit: 10})
			if err != nil || len(recorded) != 4 || recorded[0].Kind != "BUILD_PASSED" || recorded[2].Kind != "BUILD_FAILED" ||
				recorded[2].Data.Operation != e[0].OperationID {
				t.Fatalf("build event history: %+v %v", recorded, err)
			}
			attempts, err := s.CapsuleExecutions(ctx, c[0].ID, 0, 10)
			if err != nil || len(attempts) != 2 || attempts[0].Outcome != events.CapsuleExecutionPassed ||
				attempts[0].OperationID != recorded[0].Data.Operation || attempts[1].OperationID != e[0].OperationID {
				t.Fatalf("build recovery evidence: %+v %v", attempts, err)
			}
		})
	}
}
