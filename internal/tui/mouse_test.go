package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

func TestMouseWheelAndScrollbarFollowViewport(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	for i := range 60 {
		m.add("Note", fmt.Sprint(i))
	}
	if m.View().MouseMode != tea.MouseModeNone {
		t.Fatal("native terminal selection requires mouse reporting off by default")
	}
	topBeforeWheel := m.conversation.top
	m.Update(tea.MouseWheelMsg{X: 3, Y: m.headerHeight(), Button: tea.MouseWheelUp})
	if m.conversation.top != topBeforeWheel {
		t.Fatal("native selection mode consumed a mouse event")
	}
	m.slash("/mouse")
	view := m.View()
	if view.MouseMode != tea.MouseModeCellMotion || !strings.Contains(view.Content, "┃") || !strings.Contains(view.Content, "│") {
		t.Fatal("missing scrollbar or mouse reporting")
	}
	wheel := tea.MouseWheelMsg{X: 3, Y: m.headerHeight(), Button: tea.MouseWheelUp}
	bottom := m.conversation.top
	m.Update(wheel)
	if m.conversation.top != bottom-3 || !strings.Contains(m.View().Content, "More below") {
		t.Fatal("wheel up did not scroll three lines")
	}
	top := m.conversation.top
	m.add("Boba", "A later reply")
	if m.conversation.top != top {
		t.Fatal("response moved a manually scrolled viewport")
	}
	wheel.Y = m.height - 1
	m.Update(wheel)
	if m.conversation.top != top {
		t.Fatal("wheel on the footer scrolled the conversation")
	}
	x := m.inset() + m.contentWidth() - 1
	y := m.headerHeight()
	m.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	if m.conversation.top != 0 {
		t.Fatal("clicking the top of the track did not jump to the beginning")
	}
	m.Update(tea.MouseMotionMsg{X: x, Y: y + m.conversation.height - 1, Button: tea.MouseLeft})
	if !m.conversation.atBottom() {
		t.Fatal("dragging to the bottom did not restore following")
	}
	m.Update(tea.MouseReleaseMsg{X: x, Y: y, Button: tea.MouseLeft})
	m.Update(tea.MouseMotionMsg{X: x, Y: y, Button: tea.MouseLeft})
	if !m.conversation.atBottom() {
		t.Fatal("released scrollbar kept dragging")
	}
	m.Update(tea.WindowSizeMsg{Width: 12, Height: 6})
	if lipgloss.Width(m.View().Content) > 12 || lipgloss.Height(m.View().Content) > 6 {
		t.Fatal("scrollbar overflowed a narrow terminal")
	}
	if !m.conversation.atBottom() {
		t.Fatal("resizing while following lost the latest reply")
	}
	m.slash("/mouse")
	if m.View().MouseMode != tea.MouseModeNone {
		t.Fatal("toggle did not restore native selection mode")
	}
}
