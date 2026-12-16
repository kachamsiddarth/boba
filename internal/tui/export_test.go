package tui

import (
	"os"
	"strings"
	"testing"
	"time"

	"boba/internal/llm"
)

func TestExportSlashUsesHistorySnapshot(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{Workspace: t.TempDir(), Model: "test"}, NewApproval(time.Second), nil)
	submit(m, "/export")
	if m.exporting || !strings.Contains(m.entries[len(m.entries)-1].text, "no completed conversation") {
		t.Fatal("empty export did not show feedback")
	}
	m.history = []llm.Message{
		{Role: llm.RoleUser, Content: "old prompt missing from viewport"},
		{Role: llm.RoleAssistant, Content: "old answer"},
	}
	m.add("Boba", "visible UI entry")
	submit(m, "/export")
	if !m.exporting {
		t.Fatal("export did not begin asynchronously")
	}
	submit(m, "/clear")
	select {
	case event := <-m.approval.events:
		done, ok := event.(exportDone)
		if !ok || done.err != nil {
			t.Fatalf("export failed: %#v", event)
		}
		m.Update(done)
		data, err := os.ReadFile(done.path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "old prompt missing from viewport") || strings.Contains(string(data), "visible UI entry") {
			t.Fatal("export used rendered entries instead of the history snapshot")
		}
		if m.exporting || !strings.Contains(m.entries[len(m.entries)-1].text, done.path) {
			t.Fatal("export completion did not show its path")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no export completion event")
	}
	m.worker.Wait()
}
