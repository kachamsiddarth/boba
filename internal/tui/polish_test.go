package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestConversationViewportFollowsOnlyAtBottom(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	for i := range 30 {
		m.add("Note", fmt.Sprintf("message %02d", i))
	}
	if !m.conversation.atBottom() || !strings.Contains(m.View().Content, "message 29") {
		t.Fatal("the latest entry should be visible")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyPgUp, Mod: tea.ModAlt})
	top := m.conversation.top
	visible := strings.Join(m.conversation.visible(), "\n")
	if m.conversation.atBottom() || !strings.Contains(m.View().Content, "More below") {
		t.Fatal("missing scroll or more-below indicator")
	}
	m.add("Note", "new message")
	if m.conversation.top != top || strings.Join(m.conversation.visible(), "\n") != visible {
		t.Fatal("incoming output moved the manually scrolled viewport")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if m.conversation.top <= top {
		t.Fatal("PageDown did not advance")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyHome, Mod: tea.ModCtrl})
	m.key(tea.KeyPressMsg{Code: tea.KeyDown})
	if m.conversation.top != 0 {
		t.Fatal("prompt navigation moved the transcript")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyPgUp})
	if m.conversation.top != 0 {
		t.Fatal("Page Up did not preserve the top boundary")
	}
	m.Update(tea.WindowSizeMsg{Width: 39, Height: 9})
	if !strings.Contains(m.View().Content, "message 00") {
		t.Fatal("resize lost the viewport position")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl})
	if !m.conversation.atBottom() || !strings.Contains(m.View().Content, "new message") {
		t.Fatal("End did not return to the latest entry")
	}
}

func TestMarkdownAndLayoutAtMultipleWidths(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{Model: "mock-model"}, NewApproval(time.Second), nil)
	m.add("Boba", "# Heading\n\n**bold** and *italic* and `inline`\n\n- bullet\n\n1. numbered\n\n---\n\n"+
		"> A useful quote\n\n```go\n    package example\n```\n\n| Package | Description |\n| --- | --- |\n| Boba | "+strings.Repeat("wide ", 20)+" |\n\n[example](https://example.invalid)")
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
		rendered := m.View().Content
		if lipgloss.Height(rendered) > size.Height || lipgloss.Width(rendered) > size.Width || !strings.Contains(rendered, "›") {
			t.Fatalf("layout overflow or missing editor at size %+v", size)
		}
	}
}

func TestLongResponseNavigation(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{Model: "mock-model", Workspace: "boba"}, NewApproval(time.Second), nil)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m.add("You", "Earlier prompt")
	var body strings.Builder
	for i := range 450 {
		fmt.Fprintf(&body, "\n- Row %03d of the long answer\n", i)
	}
	m.add("Boba", body.String())
	m.add("Boba", "Latest response")
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "Latest response") || !strings.Contains(view, "›") || lipgloss.Height(view) != 24 {
		t.Fatal("latest response or fixed editor missing")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyPgUp, Mod: tea.ModAlt})
	if view := ansi.Strip(m.View().Content); strings.Contains(view, "Latest response") || !strings.Contains(view, "More below") {
		t.Fatal("PageUp did not reveal earlier output")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyHome, Mod: tea.ModCtrl})
	if !strings.Contains(m.View().Content, "Earlier prompt") {
		t.Fatal("Home did not reach the beginning")
	}
	m.add("Boba", "New output while browsing")
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "Earlier prompt") || strings.Contains(view, "New output while browsing") {
		t.Fatal("new output disrupted browsing")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl})
	if !strings.Contains(ansi.Strip(m.View().Content), "New output while browsing") || !m.conversation.atBottom() {
		t.Fatal("Ctrl+End did not resume following")
	}
}

func TestKeyboardSelectionAndBrand(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{Model: "mock-model", Workspace: "boba"}, NewApproval(time.Second), nil)
	view := ansi.Strip(m.View().Content)
	for _, fragment := range []string{"╰•••╯", "BOBA", "YOUR LLM. YOUR TOOLS. YOUR RUNTIME.", "Model  mock-model", "Workspace  boba", "Ask Boba anything…"} {
		if !strings.Contains(view, fragment) {
			t.Errorf("header or editor missing %q", fragment)
		}
	}
	m.key(tea.KeyPressMsg{Text: "/"})
	m.key(tea.KeyPressMsg{Code: tea.KeyDown})
	m.key(tea.KeyPressMsg{Code: tea.KeyDown})
	if m.suggestedCommand() != "/model" || !strings.Contains(ansi.Strip(m.View().Content), "/model") {
		t.Fatal("keyboard selection was not visible")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(m.entries) != 1 || m.entries[0].label != "Model" {
		t.Fatal("Enter did not run the selected slash command")
	}
	m.key(tea.KeyPressMsg{Text: "/"})
	m.key(tea.KeyPressMsg{Code: tea.KeyUp})
	m.key(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.commandSelected || len(m.suggestions()) != 0 {
		t.Fatal("Escape left a command selected")
	}
}

func TestMultilineEditorAndFailedSubmit(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.key(tea.KeyPressMsg{Text: "line one"})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	m.Update(tea.PasteMsg{Content: "line two\r\nline three"})
	if got := string(m.input); got != "line one\nline two\nline three" || len(m.entries) != 0 {
		t.Fatalf("multiline editing sent or changed the draft: %q", got)
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt})
	m.key(tea.KeyPressMsg{Code: tea.KeyHome})
	m.key(tea.KeyPressMsg{Text: "> "})
	want := "line one\n> line two\nline three"
	m.key(tea.KeyPressMsg{Code: tea.KeyEnter})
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
	m.key(tea.KeyPressMsg{Text: "/wo"})
	if !strings.Contains(m.View().Content, "/workspace") {
		t.Fatal("missing prefix suggestion")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyTab})
	if string(m.input) != "/workspace" {
		t.Fatal("Tab did not complete the single match")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyEsc})
	if len(m.suggestions()) > 0 {
		t.Fatal("Esc did not dismiss suggestions")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(m.entries) != 1 || m.entries[0].label != "Workspace" || len(m.input) != 0 {
		t.Fatal("slash command did not run")
	}
	if redraw := m.key(tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl}); redraw == nil || len(m.entries) != 1 {
		t.Fatal("redraw did not preserve the conversation")
	}
}
