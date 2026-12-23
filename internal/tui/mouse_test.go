package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

func TestWheelScrollsTranscriptWithoutChangingDraft(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	for i := range 60 {
		m.add("Note", fmt.Sprint(i))
	}
	if m.View().MouseMode != tea.MouseModeCellMotion {
		t.Fatal("wheel reporting must be enabled by default")
	}
	m.insert("unsent draft")
	m.rememberPrompt("previous prompt")
	bottom := m.conversation.top
	up := tea.MouseWheelMsg{X: 3, Y: m.headerHeight(), Button: tea.MouseWheelUp}
	m.Update(up)
	top := m.conversation.top
	if top >= bottom || !strings.Contains(m.View().Content, "┃") {
		t.Fatal("wheel up did not scroll the transcript")
	}
	m.add("Note", "new output")
	if m.conversation.top != top {
		t.Fatal("new output moved the viewport while reading")
	}
	up.Button = tea.MouseWheelDown
	m.Update(up)
	if m.conversation.top <= top || string(m.input) != "unsent draft" || m.recall.back != 0 {
		t.Fatal("wheel down did not scroll independently of the prompt")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyPgUp})
	if m.conversation.top >= bottom || !strings.Contains(m.View().Content, "┃") {
		t.Fatal("page scroll or indicator missing")
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl})
	if !m.conversation.atBottom() {
		t.Fatal("could not return to latest output")
	}
	m.Update(tea.WindowSizeMsg{Width: 12, Height: 6})
	if lipgloss.Width(m.View().Content) > 12 || lipgloss.Height(m.View().Content) > 6 {
		t.Fatal("narrow viewport overflow")
	}
}

func TestWheelDoesNotScrollBehindApproval(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	for range 60 {
		m.add("Note", "transcript")
	}
	m.pending = &approvalPrompt{ctx: t.Context()}
	top := m.conversation.top
	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelUp})
	if m.conversation.top != top {
		t.Fatal("wheel scrolled the transcript behind approval")
	}
}
