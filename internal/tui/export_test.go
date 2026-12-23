package tui

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"boba/internal/llm"
)

func TestExportSlashUsesHistorySnapshot(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{Workspace: t.TempDir(), Model: "test"}, NewApproval(time.Second), nil)
	submit(m, "/export")
	if m.exporting || !strings.Contains(m.entries[len(m.entries)-1].text, "no conversation or activity") {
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
		body := string(data)
		if !strings.Contains(body, "old prompt missing from viewport") || !strings.Contains(body, "visible UI entry") {
			t.Fatal("export lost the history or the supplemental activity snapshot")
		}
		if strings.Contains(body, "no conversation or activity") || strings.Contains(body, "Exporting conversation") {
			t.Fatal("export included its own status messages")
		}
		if m.exporting || !strings.Contains(m.entries[len(m.entries)-1].text, done.path) {
			t.Fatal("export completion did not show its path")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no export completion event")
	}
	m.worker.Wait()
}

func TestExportWithNoCompletedTurn(t *testing.T) {
	for _, active := range []bool{false, true} {
		m := newModel(t.Context(), nil, Settings{Workspace: t.TempDir(), ExportProviderCredential: "private-fixture-key"},
			NewApproval(time.Second), nil)
		m.add("You", "Recover this prompt")
		m.add("Tool result", "Result with private-fixture-key")
		if active {
			_, m.cancelTurn = context.WithCancel(t.Context())
			defer m.cancelTurn()
		} else {
			m.add("Error", "Provider request failed")
		}
		submit(m, "/export")
		body := readExport(t, m)
		for _, expected := range []string{"INCOMPLETE TURNS", "Recover this prompt", "Result with [REDACTED]"} {
			if !strings.Contains(body, expected) {
				t.Fatalf("incomplete export missed %q", expected)
			}
		}
		if strings.Contains(body, "private-fixture-key") || (!active && !strings.Contains(body, "Provider request failed")) {
			t.Fatal("export disclosed a credential or omitted the error")
		}
	}
}

func TestExportKeepsFailedActivityAlongsideCompletedHistory(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{Workspace: t.TempDir()}, NewApproval(time.Second), nil)
	m.add("You", "earlier failed prompt")
	m.add("Error", "earlier diagnostic")
	m.turnEntryStart = len(m.entries)
	m.add("You", "completed prompt")
	m.addToolResult(llm.Message{ToolName: "calculator", Content: "tool answer 42"})
	m.shownToolResults = 1
	assistant := llm.Message{Role: llm.RoleAssistant, Content: "completed reply"}
	m.Update(turnDone{response: llm.Response{Message: assistant}, turn: []llm.Message{
		{Role: llm.RoleUser, Content: "completed prompt"},
		{Role: llm.RoleTool, ToolName: "calculator", Content: "tool answer 42"},
		assistant,
	}})
	submit(m, "/export")
	body := readExport(t, m)
	for _, expected := range []string{"earlier failed prompt", "earlier diagnostic", "completed prompt", "tool answer 42", "completed reply"} {
		if strings.Count(body, expected) != 1 {
			t.Fatalf("export omitted or duplicated %q", expected)
		}
	}
}

func readExport(t *testing.T, m *model) string {
	t.Helper()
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
		m.worker.Wait()
		return string(data)
	case <-time.After(5 * time.Second):
		t.Fatal("export completion did not arrive")
		return ""
	}
}
