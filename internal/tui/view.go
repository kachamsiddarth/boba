package tui

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	backgroundColor = "#030712"
	surfaceColor    = "#0B1426"
	borderColor     = "#172554"
	primaryColor    = "#2563EB"
	accentColor     = "#22D3EE"
	textColor       = "#DBEAFE"
	successColor    = "#4ADE80"
	warningColor    = "#FACC15"
	errorColor      = "#FB7185"
)

var (
	textStyle = lipgloss.NewStyle().Foreground(lipgloss.Color(textColor))
	blue      = textStyle.Foreground(lipgloss.Color(accentColor))
	yellow    = textStyle.Foreground(lipgloss.Color(warningColor))
	green     = textStyle.Foreground(lipgloss.Color(successColor))
	red       = textStyle.Foreground(lipgloss.Color(errorColor))
	cursor    = textStyle.Background(lipgloss.Color(primaryColor)).Bold(true)
)

func (m *model) inset() int {
	if m.width >= 34 {
		return 2
	}
	return 0
}

func (m *model) contentWidth() int { return max(1, m.width-2*m.inset()) }

func (m *model) fullHeader() bool { return m.width >= 48 && m.height >= 17 }

func (m *model) headerHeight() int {
	if m.fullHeader() {
		return 7
	}
	if m.height >= 10 {
		return 3
	}
	return 2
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
		badges[selected] = blue.Bold(true).Render(badges[selected])
		return []string{blue.Render("›") + "  " + strings.Join(badges, "  ")}
	}
	start := min(max(0, selected-1), max(0, len(items)-3))
	var rows []string
	for i := start; i < min(len(items), start+3); i++ {
		if i == selected {
			rows = append(rows, blue.Bold(true).Render("› "+items[i]))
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

func (m *model) approvalLines() []string {
	req := m.pending.request
	lines := []string{"Approval required · " + strconv.QuoteToASCII(req.Tool), strconv.QuoteToASCII(req.Preview.Operation)}
	for _, detail := range req.Preview.Details {
		lines = append(lines, singleLine(detail.Label)+": "+strconv.QuoteToASCII(detail.Value))
	}
	return strings.Split(ansi.Wrap(strings.Join(lines, "\n"), m.contentWidth(), ""), "\n")
}

func (m *model) approvalFits() bool {
	if m.width < 24 || m.height < 5 {
		return false
	}
	lines := m.approvalLines()
	for _, line := range lines {
		if lipgloss.Width(line) > m.contentWidth() {
			return false
		}
	}
	return len(lines) <= m.conversationHeight()
}

func (m *model) header() []string {
	status := m.status()
	statusStyle := green
	if m.runtime == nil || m.cancelTurn != nil || m.pending != nil {
		statusStyle = yellow
	}
	workspace := singleLine("Workspace  " + available(m.settings.Workspace))
	model := singleLine("Model  " + available(m.settings.Model))
	title := textStyle.Bold(true).Render("BOBA")
	badge := statusStyle.Bold(true).Render(singleLine(status))
	if !m.fullHeader() {
		header := []string{title + "  " + badge, model}
		if m.headerHeight() == 3 {
			header = append(header, workspace)
		} else {
			header[1] += " · " + workspace
		}
		return header
	}
	bottle := []string{"   ╷    ", " ╭─┴─╮  ", " │•••│  ", " ╰───╯  "}
	brand := []string{"", title, blue.Render("YOUR LLM. YOUR TOOLS. YOUR RUNTIME."), ""}
	var header []string
	for i, row := range bottle {
		header = append(header, blue.Render(row)+brand[i])
	}
	width := m.contentWidth()
	info := pair(model, workspace, width)
	header = append(header, info, strings.Repeat("─", width))
	caption := blue.Bold(true).Render("CONVERSATION")
	header = append(header, pair(caption, badge, width))
	return header
}

func pair(left, right string, width int) string {
	right = ansi.Truncate(right, width/2, "…")
	left = ansi.Truncate(left, max(1, width-lipgloss.Width(right)-2), "…")
	return left + strings.Repeat(" ", max(0, width-lipgloss.Width(left)-lipgloss.Width(right))) + right
}

func (m *model) paint(row, color string) string {
	width := m.contentWidth()
	row = strings.Repeat(" ", m.inset()) + ansi.Truncate(row, width, "…")
	return textStyle.Background(lipgloss.Color(color)).Width(m.width).Render(row)
}

func (m *model) View() tea.View {
	view := tea.NewView(m.render())
	view.AltScreen = true
	view.MouseMode = tea.MouseModeCellMotion
	return view
}

func (m *model) render() string {
	if m.height < 5 || m.width < 12 {
		return ansi.Truncate("Resize terminal", max(0, m.width), "")
	}
	if m.contextPanel.open && (m.pending == nil || m.pending.ctx.Err() != nil) {
		return m.renderContext()
	}
	var frame []string
	for i, row := range m.header() {
		if m.fullHeader() && i == 5 {
			row = textStyle.Foreground(lipgloss.Color(borderColor)).Render(row)
		}
		frame = append(frame, m.paint(row, backgroundColor))
	}
	approving := m.pending != nil && m.pending.ctx.Err() == nil
	if approving {
		if !m.approvalFits() {
			frame = append(frame, m.paint(yellow.Render("Resize to approve"), surfaceColor))
		} else {
			for _, line := range m.approvalLines() {
				frame = append(frame, m.paint(yellow.Render(line), surfaceColor))
			}
		}
	} else if m.customScreen != nil {
		for _, row := range m.customToolRows() {
			frame = append(frame, m.paint(row, surfaceColor))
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
					row += blue.Render("┃")
				} else {
					row += textStyle.Foreground(lipgloss.Color(borderColor)).Render("│")
				}
			}
			frame = append(frame, m.paint(row, backgroundColor))
		}
	}
	for len(frame) < m.conversationHeight()+m.headerHeight() {
		frame = append(frame, m.paint("", backgroundColor))
	}
	for _, row := range m.suggestionRows() {
		frame = append(frame, m.paint(row, surfaceColor))
	}
	if m.dividerRows() > 0 {
		divider := textStyle.Foreground(lipgloss.Color(primaryColor)).Render(strings.Repeat("─", m.contentWidth()))
		frame = append(frame, m.paint(divider, surfaceColor))
	}
	for _, line := range m.editorRows() {
		frame = append(frame, m.paint(line, surfaceColor))
	}
	hints := "Enter send · Shift+Enter newline · Wheel scroll · /help"
	switch {
	case approving && m.approvalFits():
		hints = "Y approve · N deny · Esc deny"
	case approving:
		hints = "N / Esc deny"
	case m.customScreen != nil:
		hints = m.customToolHints()
	case m.capsuleBusy:
		hints = "Loading capsule data…"
	case !m.conversation.atBottom():
		hints = "↓ More below · Wheel / PgDn scroll · Ctrl+End latest"
	case m.browsing:
		hints = "History · ↑/↓ scroll · Home/End · Tab input"
	case len(m.suggestions()) != 0:
		hints = "↑/↓ select · Enter run · Esc dismiss"
	case m.cancelTurn != nil:
		hints = "Ctrl+C cancel · PgUp/PgDn scroll · /help"
	}
	frame = append(frame, m.paint(hints, backgroundColor))
	return strings.Join(frame, "\n")
}

func singleLine(value string) string { return strings.ReplaceAll(cleanText(value), "\n", " ") }
