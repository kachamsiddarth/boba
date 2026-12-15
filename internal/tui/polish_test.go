package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestConversationViewportFollowsOnlyAtBottom(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	for i := range 30 {
		m.add("Note", fmt.Sprintf("message %02d", i))
	}
	if !m.conversation.atBottom() || !strings.Contains(m.View(), "message 29") {
		t.Fatal("the latest entry should be visible")
	}
	m.key(tea.KeyMsg{Type: tea.KeyPgUp})
	top := m.conversation.top
	visible := strings.Join(m.conversation.visible(), "\n")
	if m.conversation.atBottom() || !strings.Contains(m.View(), "More below") {
		t.Fatal("missing scroll or more-below indicator")
	}
	m.add("Note", "new message")
	if m.conversation.top != top || strings.Join(m.conversation.visible(), "\n") != visible {
		t.Fatal("incoming output moved the manually scrolled viewport")
	}
	m.key(tea.KeyMsg{Type: tea.KeyPgDown})
	if m.conversation.top <= top {
		t.Fatal("PageDown did not advance")
	}
	m.key(tea.KeyMsg{Type: tea.KeyTab})
	m.key(tea.KeyMsg{Type: tea.KeyHome})
	m.key(tea.KeyMsg{Type: tea.KeyDown})
	if !m.browsing || m.conversation.top != 1 {
		t.Fatal("Home/Down did not navigate history")
	}
	m.key(tea.KeyMsg{Type: tea.KeyUp})
	if m.conversation.top != 0 {
		t.Fatal("Up did not scroll one line")
	}
	m.Update(tea.WindowSizeMsg{Width: 39, Height: 9})
	if !strings.Contains(m.View(), "message 00") {
		t.Fatal("resize lost the viewport position")
	}
	m.key(tea.KeyMsg{Type: tea.KeyEnd})
	if !m.conversation.atBottom() || !strings.Contains(m.View(), "new message") {
		t.Fatal("End did not return to the latest entry")
	}
}

func TestMarkdownAndLayoutAtMultipleWidths(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{Model: "mock-model"}, NewApproval(time.Second), nil)
	m.add("Boba", "# Heading\n\n**bold** and *italic* and `inline`\n\n- bullet\n\n1. numbered\n\n---\n\n"+
		"```go\n    package example\n```\n\n| Package | Description |\n| --- | --- |\n| Boba | "+strings.Repeat("wide ", 20)+" |\n\n[example](https://example.invalid)")
	for _, size := range []tea.WindowSizeMsg{{Width: 100, Height: 35}, {Width: 27, Height: 8}, {Width: 12, Height: 5}} {
		m.Update(size)
		body := ansi.Strip(strings.Join(m.conversation.rows, "\n"))
		for _, raw := range []string{"# Heading", "**bold**", "*italic*", "`inline`", "```", "| --- |"} {
			if strings.Contains(body, raw) {
				t.Errorf("width %d showed unrendered Markdown %q", size.Width, raw)
			}
		}
		for _, rendered := range []string{"Heading", "bold", "italic", "inline", "bullet", "numbered", "Boba", "wide"} {
			if !strings.Contains(body, rendered) {
				t.Errorf("width %d lost rendered text %q", size.Width, rendered)
			}
		}
		for _, row := range m.conversation.rows {
			if lipgloss.Width(row) > size.Width || strings.Contains(row, "\x1b]") {
				t.Fatalf("row exceeds width or contains an OSC sequence at width %d", size.Width)
			}
		}
		rendered := m.View()
		if lipgloss.Height(rendered) > size.Height || lipgloss.Width(rendered) > size.Width || !strings.Contains(rendered, "›") {
			t.Fatalf("layout overflow or missing editor at size %+v", size)
		}
	}
}

func TestMultilineEditorAndFailedSubmit(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("line one")})
	m.key(tea.KeyMsg{Type: tea.KeyCtrlJ})
	m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("line two\r\nline three"), Paste: true})
	if got := string(m.input); got != "line one\nline two\nline three" || len(m.entries) != 0 {
		t.Fatalf("multiline editing sent or changed the draft: %q", got)
	}
	m.key(tea.KeyMsg{Type: tea.KeyUp})
	m.key(tea.KeyMsg{Type: tea.KeyHome})
	m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("> ")})
	want := "line one\n> line two\nline three"
	m.key(tea.KeyMsg{Type: tea.KeyEnter})
	if string(m.input) != want {
		t.Fatal("the failed submission discarded the draft")
	}
	m.submitted, m.input, m.cursor = want, nil, 0
	m.Update(turnDone{err: errors.New("provider unavailable")})
	if string(m.input) != want {
		t.Fatal("the runtime error did not restore the submitted prompt")
	}
}

func TestSlashSuggestionsAndRedraw(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/wo")})
	if !strings.Contains(m.View(), "/workspace") {
		t.Fatal("missing prefix suggestion")
	}
	m.key(tea.KeyMsg{Type: tea.KeyTab})
	if string(m.input) != "/workspace" {
		t.Fatal("Tab did not complete the single match")
	}
	m.key(tea.KeyMsg{Type: tea.KeyEsc})
	if len(m.suggestions()) > 0 {
		t.Fatal("Esc did not dismiss suggestions")
	}
	m.key(tea.KeyMsg{Type: tea.KeyEnter})
	if len(m.entries) != 1 || m.entries[0].label != "Workspace" || len(m.input) != 0 {
		t.Fatal("slash command did not run")
	}
	if redraw := m.key(tea.KeyMsg{Type: tea.KeyCtrlL}); redraw == nil || len(m.entries) != 1 {
		t.Fatal("redraw did not preserve the conversation")
	}
}
