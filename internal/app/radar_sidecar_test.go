package app

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/radar/sidecar"
)

func TestChatSurvivesRadarStartupFailure(t *testing.T) {
	if os.Getenv("BOBA_TEST_RADAR_NODE") != "1" {
		t.Skip("set BOBA_TEST_RADAR_NODE=1 for the real Node process test")
	}
	path := filepath.Join(t.TempDir(), "failing.js")
	if err := os.WriteFile(path, []byte("process.exit(3);"), 0600); err != nil {
		t.Fatal(err)
	}
	command, err := sidecar.Development("", path)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := sidecar.New(sidecar.Config{Command: command})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Integrations.GitHub.Enabled = false
	application, err := New(cfg, io.Discard, WithRadarSidecar(manager))
	if err != nil {
		t.Fatal(err)
	}
	if application.RadarSidecar() != manager {
		t.Fatal("injected diagnostics dependency was lost")
	}
	service, err := application.newWorkspaceRunService(fakeProvider(func(_ context.Context, _ llm.Request) (llm.Response, error) {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "chat still works"}}, nil
	}), "fake", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(t.Context()); !errors.Is(err, sidecar.ErrStartup) {
		t.Fatal(err)
	}
	result, err := service.Run(t.Context(), "hello")
	if err != nil || result.Message.Content != "chat still works" {
		t.Fatalf("chat failed: %v", err)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(t.Context()); !errors.Is(err, sidecar.ErrClosed) {
		t.Fatal("run service did not close sidecar")
	}
}
