package tui

import (
	"slices"
	"strings"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

var slashCommands = []string{"/help", "/model", "/tools", "/custom-tool", "/github", "/radar", "/status", "/config", "/context", "/workspace", "/export", "/retry", "/abandon", "/clear", "/exit"}

func isSlashCommand(value string) bool {
	return slices.Contains(slashCommands, strings.ToLower(value))
}

func (m *model) suggestions() []string {
	query := strings.ToLower(string(m.input))
	if m.customScreen != nil || m.pending != nil || m.browsing || m.hideSuggestions || !strings.HasPrefix(query, "/") || strings.ContainsAny(query, " \n") {
		return nil
	}
	var matches []string
	for _, command := range slashCommands {
		if strings.HasPrefix(command, query) {
			matches = append(matches, command)
		}
	}
	return matches
}

func (m *model) suggestedCommand() string {
	matches := m.suggestions()
	if len(matches) == 1 {
		return matches[0]
	}
	if m.commandSelected && m.commandIndex < len(matches) {
		return matches[m.commandIndex]
	}
	return ""
}

func (m *model) resetSelection() {
	m.commandSelected, m.commandIndex = false, 0
}

func (m *model) insert(text string) {
	m.hideSuggestions = false
	m.resetSelection()
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	for _, r := range text {
		if len(m.input) >= maxInput {
			return
		}
		if r != '\n' && unicode.IsSpace(r) {
			r = ' '
		}
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			continue
		}
		m.input = slices.Insert(m.input, m.cursor, r)
		m.cursor++
	}
}

func (m *model) inputLineBounds() (start, end int) {
	start, end = m.cursor, m.cursor
	for start > 0 && m.input[start-1] != '\n' {
		start--
	}
	for end < len(m.input) && m.input[end] != '\n' {
		end++
	}
	return start, end
}

func (m *model) moveInputLine(delta int) {
	start, end := m.inputLineBounds()
	column := m.cursor - start
	if delta < 0 && start > 0 {
		m.cursor = start - 1
	} else if delta > 0 && end < len(m.input) {
		m.cursor = end + 1
	} else {
		return
	}
	start, end = m.inputLineBounds()
	m.cursor = min(start+column, end)
}

func (m *model) editorRows() []string {
	width := max(2, m.contentWidth()-2)
	if len(m.input) == 0 {
		prompt := "Ask Boba anything…"
		if m.browsing {
			prompt = "Tab to return to input"
		}
		return []string{blue.Render("› ") + ansi.Truncate(prompt, width, "…")}
	}
	var lines []string
	var row strings.Builder
	column, caretRow := 0, 0
	for i := 0; i <= len(m.input); i++ {
		atEnd := i == len(m.input)
		text := " "
		lineBreak := !atEnd && m.input[i] == '\n'
		if !atEnd && !lineBreak {
			text = string(m.input[i])
		}
		caret := i == m.cursor
		if caret || (!atEnd && !lineBreak) {
			cells := lipgloss.Width(text)
			if column+cells > width {
				lines = append(lines, row.String())
				row.Reset()
				column = 0
			}
			if caret {
				caretRow = len(lines)
				if !m.browsing {
					text = cursor.Render(text)
				}
			}
			row.WriteString(text)
			column += cells
		}
		if atEnd || lineBreak {
			lines = append(lines, row.String())
			row.Reset()
			column = 0
		}
	}
	limit := m.editorHeightLimit()
	start := max(0, caretRow-limit+1)
	lines = lines[start:min(len(lines), start+limit)]
	for i := range lines {
		prefix := "  "
		if i == 0 {
			prefix = "› "
		}
		lines[i] = blue.Render(prefix) + lines[i]
	}
	return lines
}
