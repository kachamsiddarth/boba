package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func (m *model) inset() int {
	if m.width >= 34 {
		return 2
	}
	return 0
}

func (m *model) contentWidth() int { return max(1, m.width-2*m.inset()) }

func (m *model) headerHeight() int {
	if m.width < 38 || m.height < 9 {
		return 2
	}
	return 3
}

func (m *model) suggestionRows() []string {
	items := m.suggestions()
	if len(items) == 0 || m.height < m.headerHeight()+7 {
		return nil
	}
	width := m.contentWidth()
	// Keep the highlighted command visible even when the list cannot fit.
	selected := 0
	if m.commandSelected {
		selected = m.commandIndex
	}
	if lipgloss.Width(strings.Join(items, "  "))+3 <= width {
		badges := append([]string(nil), items...)
		badges[selected] = rose.Bold(true).Render(badges[selected])
		return []string{rose.Render("›") + "  " + strings.Join(badges, "  ")}
	}
	start := min(max(0, selected-1), max(0, len(items)-3))
	var rows []string
	for i := start; i < min(len(items), start+3); i++ {
		if i == selected {
			rows = append(rows, rose.Bold(true).Render("› "+items[i]))
		} else {
			rows = append(rows, "  "+items[i])
		}
	}
	return rows
}

func (m *model) dividerRows() int {
	if m.height >= m.headerHeight()+6 {
		return 1
	}
	return 0
}

func (m *model) editorHeightLimit() int {
	reserved := m.headerHeight() + len(m.suggestionRows()) + m.dividerRows() + 2
	return min(4, max(1, m.height-reserved))
}

func (m *model) conversationHeight() int {
	reserved := m.headerHeight() + len(m.editorRows()) + len(m.suggestionRows()) + m.dividerRows() + 1
	return max(1, m.height-reserved)
}

func (m *model) header() []string {
	status := m.status()
	statusStyle := green
	if m.runtime == nil || m.loading() || m.pending != nil {
		statusStyle = yellow
	}
	workspace := singleLine("Workspace  " + available(m.settings.Workspace))
	model := singleLine("Model  " + available(m.settings.Model))
	if m.loading() {
		status = "Working"
	}
	if m.mouseReporting {
		status = "Mouse on · " + status
	}
	badge := statusStyle.Bold(true).Render(singleLine(status))
	width := m.contentWidth()
	cup := [3]string{"  ╷  ", "╭───╮", "╰•••╯"}
	if m.settings.ASCII {
		cup = [3]string{"  |  ", "/---\\", "\\ooo/"}
	}
	if m.headerHeight() == 2 {
		return []string{pair(rose.Bold(true).Render("BOBA"), badge, width),
			pair(muted.Render(model), muted.Render(workspace), width)}
	}
	return []string{
		pair(rose.Render(cup[0])+"  "+rose.Bold(true).Render("BOBA"), badge, width),
		rose.Render(cup[1]) + "  " + muted.Render("YOUR LLM. YOUR TOOLS. YOUR RUNTIME."),
		rose.Render(cup[2]) + "  " + pair(muted.Render(model), muted.Render(workspace), width-7),
	}
}

func pair(left, right string, width int) string {
	right = ansi.Truncate(right, width/2, "…")
	left = ansi.Truncate(left, max(1, width-lipgloss.Width(right)-2), "…")
	return left + strings.Repeat(" ", max(0, width-lipgloss.Width(left)-lipgloss.Width(right))) + right
}

func (m *model) paint(row string) string {
	width := m.contentWidth()
	row = strings.Repeat(" ", m.inset()) + ansi.Truncate(row, width, "…")
	row += strings.Repeat(" ", max(0, m.width-lipgloss.Width(row)))
	row = sgr.ReplaceAllStringFunc(row, func(sequence string) string {
		// Child styles may reset or replace the background. Reassert the
		// frame color before the next cell, including the right-side padding.
		if sequence == "\x1b[m" || sequence == "\x1b[0m" {
			return sequence + frameText + frameBG
		}
		return sequence + frameBG
	})
	return frameText + frameBG + row + "\x1b[0m"
}

func (m *model) finishFrame(frame []string) string {
	for len(frame) < m.height {
		frame = append(frame, m.paint(""))
	}
	return strings.Join(frame[:min(m.height, len(frame))], "\n")
}

func (m *model) View() tea.View {
	view := tea.NewView(m.render())
	view.AltScreen = true
	view.BackgroundColor = lipgloss.Color(backgroundColor)
	if m.mouseReporting {
		view.MouseMode = tea.MouseModeCellMotion
	}
	return view
}

func (m *model) render() string {
	if m.height < 5 || m.width < 12 {
		if m.width <= 0 || m.height <= 0 {
			return ""
		}
		return m.finishFrame([]string{m.paint("Resize terminal")})
	}
	if m.contextPanel.open && (m.pending == nil || m.pending.ctx.Err() != nil) {
		return m.renderContext()
	}
	var frame []string
	for _, row := range m.header() {
		frame = append(frame, m.paint(row))
	}
	approving := m.pending != nil && m.pending.ctx.Err() == nil
	if approving {
		lines, safe := m.permissionPanel()
		if !safe {
			frame = append(frame, m.paint(yellow.Render("Permission preview unavailable")))
		} else if !m.approvalFits() {
			frame = append(frame, m.paint(yellow.Render("Resize to approve")))
		} else {
			for _, line := range lines {
				frame = append(frame, m.paint(line))
			}
		}
	} else if m.customScreen != nil {
		for _, row := range m.customToolRows() {
			frame = append(frame, m.paint(row))
		}
	} else {
		rows := m.conversation.visible()
		bar := m.conversation.scrollbar()
		for i := 0; i < m.conversationHeight(); i++ {
			row := ""
			if i < len(rows) {
				row = rows[i]
			}
			if bar.travel > 0 {
				width := m.conversation.width
				row = ansi.Truncate(row, width, "…")
				row += strings.Repeat(" ", max(0, width-lipgloss.Width(row))+1)
				if i >= bar.start && i < bar.start+bar.size {
					row += rose.Render("┃")
				} else {
					row += textStyle.Foreground(lipgloss.Color(borderColor)).Render("│")
				}
			}
			frame = append(frame, m.paint(row))
		}
	}
	for len(frame) < m.conversationHeight()+m.headerHeight() {
		frame = append(frame, m.paint(""))
	}
	for _, row := range m.suggestionRows() {
		frame = append(frame, m.paint(row))
	}
	if m.dividerRows() > 0 {
		divider := lipgloss.NewStyle().Foreground(lipgloss.Color(secondaryAccent)).Render(strings.Repeat("─", m.contentWidth()))
		if m.loading() && !approving {
			divider = rose.Bold(true).Render(m.loadingLabel(m.workStatus()))
		}
		frame = append(frame, m.paint(divider))
	}
	for _, line := range m.editorRows() {
		frame = append(frame, m.paint(line))
	}
	hints := "Enter send · ↑/↓ prompts · PgUp/PgDn scroll · /help"
	switch {
	case approving && m.approvalFits():
		hints = "[Y] Approve   [N] Deny   [Esc] Deny"
	case approving:
		hints = "N / Esc deny"
	case m.loading() && m.dividerRows() == 0:
		hints = m.loadingLabel(m.workStatus())
	case m.customScreen != nil:
		hints = m.customToolHints()
	case m.promptSearch != nil:
		matches := m.promptMatches()
		hints = "No matches · Esc cancel"
		if m.promptSearch.selected < len(matches) {
			hints = "Enter recall · Esc cancel · " + singleLine(matches[m.promptSearch.selected])
		}
	case !m.conversation.atBottom():
		hints = "↓ More below · PgDn scroll · Ctrl+End latest"
	case m.browsing:
		hints = "Conversation · ↑/↓ and PgUp/PgDn scroll · Tab input"
	case len(m.suggestions()) != 0:
		hints = "↑/↓ select · Enter run · Esc dismiss"
	case m.cancelTurn != nil:
		hints = "Ctrl+C cancel · PgUp/PgDn scroll · /help"
	}
	frame = append(frame, m.paint(muted.Render(hints)))
	return m.finishFrame(frame)
}

func singleLine(value string) string { return strings.ReplaceAll(cleanText(value), "\n", " ") }
