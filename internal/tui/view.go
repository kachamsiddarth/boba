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
	if m.width >= 12 {
		return 1
	}
	return 0
}

func (m *model) contentWidth() int { return max(1, m.width-2*m.inset()) }

func (m *model) headerHeight() int {
	rows := m.textHeaderHeight()
	if m.showLogo() {
		rows = logoHeight
	}
	if m.height >= 7 {
		rows++
	}
	return rows
}

func (m *model) textHeaderHeight() int {
	if m.width < 38 || m.height < 9 {
		return 2
	}
	return 3
}

func (m *model) suggestionRows() []string {
	items := m.suggestions()
	limit := min(4, m.height-m.headerHeight()-7)
	if len(items) == 0 || limit < 1 || m.contentWidth() < 24 {
		return nil
	}
	width := m.contentWidth()
	selected := 0
	if m.commandSelected {
		selected = min(m.commandIndex, len(items)-1)
	}
	start := min(max(0, selected-limit+1), max(0, len(items)-limit))
	edge := textStyle.Foreground(lipgloss.Color(borderColor))
	rows := []string{edge.Render("╭" + strings.Repeat("━", width-2) + "╮")}
	for i := start; i < min(len(items), start+limit); i++ {
		name := items[i]
		desc := ansi.Truncate(commandDescription(name), max(0, width-5-lipgloss.Width(name)), "…")
		nameStyle := textStyle
		if i == selected {
			nameStyle = rose.Bold(true)
		}
		content := nameStyle.Render(name) + strings.Repeat(" ", max(1, width-4-lipgloss.Width(name)-lipgloss.Width(desc))) + muted.Render(desc)
		rows = append(rows, edge.Render("┃")+" "+content+" "+edge.Render("┃"))
	}
	return append(rows, edge.Render("╰"+strings.Repeat("━", width-2)+"╯"))
}

func (m *model) dividerRows() int {
	if m.boxedEditor() {
		return 2
	}
	if m.height >= m.headerHeight()+6 {
		return 1
	}
	return 0
}

func (m *model) boxedEditor() bool {
	return m.contentWidth() >= 16 && m.height >= m.headerHeight()+8
}

func (m *model) editorTextWidth() int {
	if m.boxedEditor() {
		return max(2, m.contentWidth()-6)
	}
	return max(2, m.contentWidth()-2)
}

func (m *model) editorBorder(top bool, label string) string {
	left, right := "╰", "╯"
	if top {
		left, right = "╭", "╮"
	}
	edge := textStyle.Foreground(lipgloss.Color(separatorColor))
	inside := ""
	if top && label != "" {
		inside = " " + ansi.Truncate(label, m.contentWidth()-6, "…") + " "
	}
	return edge.Render(left) + inside + edge.Render(strings.Repeat("━", max(0, m.contentWidth()-2-lipgloss.Width(inside)))+right)
}

func (m *model) editorBoxRow(row string) string {
	edge := textStyle.Foreground(lipgloss.Color(separatorColor)).Render("┃")
	width := m.contentWidth() - 4
	row = ansi.Truncate(row, width, "…")
	return edge + " " + row + strings.Repeat(" ", max(0, width-lipgloss.Width(row))) + " " + edge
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
	badge := statusStyle.Bold(true).Render(singleLine(status))
	width := m.contentWidth()
	if m.showLogo() {
		rows := make([]string, logoHeight)
		rows[0] = pair(rose.Bold(true).Render("BOBA"), badge, width-logoWidth-2)
		rows[1] = muted.Render("YOUR LLM. YOUR TOOLS. YOUR RUNTIME.")
		rows[2] = muted.Render(model)
		rows[3] = muted.Render(workspace)
		return rows
	}
	if m.textHeaderHeight() == 2 {
		return []string{pair(rose.Bold(true).Render("BOBA"), badge, width),
			pair(muted.Render(model), muted.Render(workspace), width)}
	}
	return []string{
		pair(rose.Bold(true).Render("BOBA"), badge, width),
		muted.Render("YOUR LLM. YOUR TOOLS. YOUR RUNTIME."),
		pair(muted.Render(model), muted.Render(workspace), width),
	}
}

func pair(left, right string, width int) string {
	right = ansi.Truncate(right, width/2, "…")
	left = ansi.Truncate(left, max(1, width-lipgloss.Width(right)-2), "…")
	return left + strings.Repeat(" ", max(0, width-lipgloss.Width(left)-lipgloss.Width(right))) + right
}

func (m *model) paint(row string) string {
	return m.paintBorder(row, false)
}

func (m *model) paintBorder(row string, roundedJunction bool) string {
	width := m.contentWidth()
	prefix := ""
	if m.inset() > 0 {
		border := "┃" + strings.Repeat(" ", m.inset()-1)
		if roundedJunction {
			border = "╰" + strings.Repeat("━", m.inset()-1)
		}
		prefix = textStyle.Foreground(lipgloss.Color(borderColor)).Render(border)
	}
	row = prefix + ansi.Truncate(row, width, "…")
	if m.inset() > 0 {
		fill, right := " ", "┃"
		if roundedJunction {
			fill, right = "━", "╯"
		}
		row += strings.Repeat(fill, max(0, m.width-lipgloss.Width(row)-1))
		row += textStyle.Foreground(lipgloss.Color(borderColor)).Render(right)
	} else {
		row += strings.Repeat(" ", max(0, m.width-lipgloss.Width(row)))
	}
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

// rule joins the horizontal separator to the left boundary. A status label
// can occupy part of the input separator while work is in progress.
func (m *model) rule(label string) string {
	width := m.contentWidth()
	line := ""
	if label != "" {
		line = ansi.Truncate(label+" ", width, "…")
	}
	line += textStyle.Foreground(lipgloss.Color(separatorColor)).Render(strings.Repeat("━", max(0, width-lipgloss.Width(line))))
	painted := m.paint(line)
	if i := strings.LastIndex(painted, "┃"); i >= 0 {
		painted = painted[:i] + "┫" + painted[i+len("┃"):]
	}
	return strings.Replace(painted, "┃", "┣", 1)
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
	view.MouseMode = tea.MouseModeCellMotion
	view.BackgroundColor = lipgloss.Color(backgroundColor)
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
	for i, row := range m.header() {
		if m.showLogo() {
			frame = append(frame, m.paintLogo(row, i))
		} else {
			frame = append(frame, m.paint(row))
		}
	}
	if m.height >= 7 {
		line := textStyle.Foreground(lipgloss.Color(separatorColor)).Render(strings.Repeat("━", m.contentWidth()))
		frame = append(frame, m.paintBorder(line, true))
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
		divider := ""
		if m.loading() && !approving {
			divider = rose.Bold(true).Render(m.loadingLabel(m.workStatus()))
		}
		if m.boxedEditor() {
			frame = append(frame, m.paint(m.editorBorder(true, divider)))
		} else {
			frame = append(frame, m.rule(divider))
		}
	}
	for _, line := range m.editorRows() {
		if m.boxedEditor() {
			line = m.editorBoxRow(line)
		}
		frame = append(frame, m.paint(line))
	}
	if m.boxedEditor() {
		frame = append(frame, m.paint(m.editorBorder(false, "")))
	}
	hints := "Enter send · ↑/↓ prompts · PgUp/PgDn scroll · /help"
	switch {
	case approving && m.approvalFits():
		hints = "↑/↓ select · Enter confirm · Esc deny · [Y] approve once"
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
	case len(m.suggestions()) != 0:
		hints = "↑/↓ select · Enter run · Esc dismiss"
	case m.cancelTurn != nil:
		hints = "Ctrl+C cancel · PgUp/PgDn scroll · /help"
	}
	frame = append(frame, m.paint(muted.Render(hints)))
	return m.finishFrame(frame)
}

func singleLine(value string) string { return strings.ReplaceAll(cleanText(value), "\n", " ") }
