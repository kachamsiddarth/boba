package tui

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boba/internal/app"
	"boba/internal/config"
	tea "charm.land/bubbletea/v2"
)

func TestToolManagementUsesApplicationServices(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	cfg := config.Default()
	application, err := app.New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	service, err := application.BuildRunService(&config.LLM{Provider: "openai-compatible", BaseURL: "http://localhost", Model: "fake", APIKeyEnv: "TEST_KEY", Timeout: "5s"}, func(string) string { return "test" }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	m := newModel(t.Context(), service, Settings{}, NewApproval(time.Second), nil)
	submit(m, "/tools create")
	if m.toolWizard == nil {
		t.Fatal("wizard did not start")
	}
	project := filepath.Join(dir, "project")
	var command tea.Cmd
	for _, answer := range []string{"starter", "Example tool", "go", project, "inspect", "read"} {
		m.key(tea.KeyPressMsg{Text: answer})
		command = m.key(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	if command == nil {
		t.Fatal("wizard did not finish")
	}
	m.Update(command())
	if _, err := os.Stat(filepath.Join(project, "go.mod")); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command = m.slash(`/tools add helper --command "` + exe + `"`)
	if command == nil {
		t.Fatal("add did not dispatch")
	}
	m.Update(command())
	command = m.slash("/tools list")
	m.Update(command())
	if !strings.Contains(m.entries[len(m.entries)-1].text, "helper") {
		t.Fatal("server missing from list")
	}
	command = m.slash("/tools remove helper")
	m.Update(command())
	if m.entries[len(m.entries)-1].label == "Tools error" {
		t.Fatal("remove failed")
	}
}
