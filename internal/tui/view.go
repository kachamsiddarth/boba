package tui

import (
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

var (
	blue   = lipgloss.NewStyle().Foreground(lipgloss.Color("75"))
	muted  = lipgloss.NewStyle().Foreground(lipgloss.Color("111"))
	bar    = lipgloss.NewStyle().Background(lipgloss.Color("234"))
	yellow = lipgloss.NewStyle().Foreground(lipgloss.Color("221"))
	green  = lipgloss.NewStyle().Foreground(lipgloss.Color("114"))
	red    = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	cursor = lipgloss.NewStyle().Reverse(true)
)

func (m *model) suggestionLine() string {
	if suggestions := m.suggestions(); m.height >= 8 && len(suggestions) > 0 {
		return "Commands  " + strings.Join(suggestions, "  ")
	}
	return ""
}

func (m *model) conversationHeight() int {
	reserved := 3 + len(m.editorRows())
	if m.suggestionLine() != "" {
		reserved++
	}
	return max(1, m.height-reserved)
}

func (m *model) approvalLines() []string {
	req := m.pending.request
	lines := []string{"Approve " + strconv.QuoteToASCII(req.Tool) + "?", strconv.QuoteToASCII(req.Preview.Operation)}
	for _, detail := range req.Preview.Details {
		lines = append(lines, singleLine(detail.Label)+": "+strconv.QuoteToASCII(detail.Value))
	}
	return strings.Split(ansi.Wrap(strings.Join(lines, "\n"), max(1, m.width), ""), "\n")
}

func (m *model) approvalFits() bool {
	return m.width >= 24 && m.height >= 5 && len(m.approvalLines()) <= m.height-3
}

func (m *model) View() string {
	if m.height < 5 || m.width < 12 {
		return ansi.Truncate("Resize terminal", max(0, m.width), "")
	}
	width := m.width
	header := " Boba  ·  " + available(m.settings.Model) + "  ·  " + m.status()
	frame := []string{
		bar.Width(width).Foreground(lipgloss.Color("75")).Bold(true).Render(ansi.Truncate(singleLine(header), width, "…")),
		muted.Render(ansi.Truncate(singleLine(" "+available(m.settings.Workspace)), width, "…")),
	}
	if m.pending != nil && m.pending.ctx.Err() == nil {
		if !m.approvalFits() {
			return strings.Join(append(frame, yellow.Render(ansi.Truncate("Resize to approve | n denies", width, "…"))), "\n")
		}
		for _, line := range m.approvalLines() {
			frame = append(frame, yellow.Render(line))
		}
		return strings.Join(append(frame, yellow.Render("y approve · n deny")), "\n")
	}

	height := m.conversationHeight()
	frame = append(frame, m.conversation.visible()...)
	for len(frame) < height+2 {
		frame = append(frame, "")
	}
	if hint := m.suggestionLine(); hint != "" {
		frame = append(frame, muted.Render(ansi.Truncate(hint, width, "…")))
	}
	for _, line := range m.editorRows() {
		frame = append(frame, bar.Width(width).Render(line))
	}
	hints := "Enter send · Ctrl+J newline · Tab history · /help"
	switch {
	case !m.conversation.atBottom():
		hints = "↓ More below · PgDn or End in history · Tab focus"
	case m.browsing:
		hints = "History · ↑/↓ scroll · Home/End · Tab input"
	case m.cancelTurn != nil:
		hints = "Ctrl+C cancel · PgUp/PgDn scroll · /help"
	}
	frame = append(frame, muted.Render(ansi.Truncate(hints, width, "…")))
	return strings.Join(frame, "\n")
}

func singleLine(value string) string { return strings.ReplaceAll(cleanText(value), "\n", " ") }
