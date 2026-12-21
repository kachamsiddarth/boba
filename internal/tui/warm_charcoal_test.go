package tui

import (
	"strings"
	"testing"
	"time"

	"boba/internal/permissions"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestPermissionPanelKeepsPreviewVisibleAndFailsClosed(t *testing.T) {
	for _, name := range []string{"write_file", "edit_file", "create_directory", "run_tests", "run_build", "run_command"} {
		t.Run(name, func(t *testing.T) {
			m := newModel(t.Context(), nil, Settings{ExportProviderCredential: "sensitive-fixture-key"}, NewApproval(time.Second), nil)
			m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
			detail := permissions.Detail{Label: "Path", Value: `D:\Projects\boba\` + strings.Repeat("project", 13)}
			p := approvalPrompt{ctx: t.Context(), reply: make(chan permissions.Outcome, 1), request: permissions.ApprovalRequest{
				Tool: name, Preview: permissions.Preview{Operation: "Run a workspace operation", Details: []permissions.Detail{detail}},
			}}
			m.Update(p)
			view := ansi.Strip(m.View().Content)
			for _, want := range []string{"Permission required", toolTitle(name), name, "TARGET PATH", "[Y] Approve"} {
				if !strings.Contains(view, want) {
					t.Errorf("missing %q from permission panel", want)
				}
			}
			m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
			if got := <-p.reply; got != permissions.Approved {
				t.Fatal("complete preview should allow approval")
			}
			p.request.Preview.Details = nil
			m.Update(p)
			m.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
			if got := <-p.reply; got != permissions.Rejected {
				t.Fatal("N should deny a preview with optional fields omitted")
			}
			p.request.Preview.Details = []permissions.Detail{{Label: "Command", Value: "sensitive-fixture-key"}}
			m.Update(p)
			if view := ansi.Strip(m.View().Content); strings.Contains(view, "sensitive-fixture-key") || strings.Contains(view, "[Y]") {
				t.Fatal("secret-bearing preview rendered or appeared approvable")
			}
			m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
			if got := <-p.reply; got != permissions.Rejected {
				t.Fatal("redaction must never hide evidence and still allow approval")
			}
		})
	}
}

func TestCommandReferencesGroupAndWrap(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	for _, tc := range []struct {
		command string
		want    []string
	}{
		{"/help", []string{"WORKSPACE AND TOOLS", "/mouse [on|off]", "TERMINAL"}},
		{"/radar", []string{"SEARCH AND INSPECTION", "BUG CAPSULES", "CAPSULE LIFECYCLE", "/radar capsule output <id>", "--stream"}},
	} {
		m.slash(tc.command)
		body := m.entries[len(m.entries)-1].text
		for _, want := range tc.want {
			if !strings.Contains(body, want) {
				t.Errorf("%s missing %q", tc.command, want)
			}
		}
	}
	for _, width := range []int{28, 80, 100, 120} {
		m.Update(tea.WindowSizeMsg{Width: width, Height: 9})
		for _, row := range m.conversation.rows {
			if lipgloss.Width(row) > m.conversation.width {
				t.Fatalf("reference row overflowed at %d columns: %q", width, ansi.Strip(row))
			}
		}
		for _, row := range strings.Split(m.View().Content, "\n") {
			if lipgloss.Width(row) != width || !strings.HasPrefix(row, frameText+frameBG) {
				t.Fatalf("incomplete charcoal frame at %d columns", width)
			}
		}
	}
}

func TestExplicitMouseModesClearDragAndIgnoreInvalidOptions(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.slash("/mouse on")
	m.slash("/mouse on")
	if view := m.View(); view.MouseMode != tea.MouseModeCellMotion || !strings.Contains(view.Content, "Mouse on") {
		t.Fatal("explicit enable should be idempotent and visible")
	}
	m.slash("/mouse bad")
	if m.View().MouseMode != tea.MouseModeCellMotion {
		t.Fatal("invalid option changed mouse mode")
	}
	m.scrollDragging, m.scrollGrab = true, 3
	m.slash("/mouse off")
	if m.View().MouseMode != tea.MouseModeNone || m.scrollDragging || m.scrollGrab != 0 {
		t.Fatal("disable did not reset reporting and drag state")
	}
}
