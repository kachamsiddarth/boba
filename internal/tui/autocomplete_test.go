package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestSlashPopupNavigationAndDismissal(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.key(tea.KeyPressMsg{Text: "/"})
	rows := ansi.Strip(strings.Join(m.suggestionRows(), "\n"))
	for _, want := range []string{"╭", "╯", "/help", "Show this command reference."} {
		if !strings.Contains(rows, want) {
			t.Fatalf("popup missing %q", want)
		}
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyDown})
	if m.suggestedCommand() != "/model" {
		t.Fatal("down did not select the next command")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyTab})
	if string(m.input) != "/model" || len(m.suggestionRows()) != 0 {
		t.Fatal("Tab did not complete and close the popup")
	}
	m.input, m.cursor = nil, 0
	m.key(tea.KeyPressMsg{Text: "/per"})
	if got := m.suggestions(); len(got) != 1 || got[0] != "/permissions" {
		t.Fatalf("unexpected filtered commands: %v", got)
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyEsc})
	if len(m.suggestionRows()) != 0 {
		t.Fatal("Escape did not close the popup")
	}
}
