package tui

import (
	"slices"
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
)

var slashCommands = []string{"/help", "/model", "/tools", "/status", "/config", "/workspace", "/clear", "/exit"}

func isSlashCommand(value string) bool {
	return slices.Contains(slashCommands, strings.ToLower(value))
}

func (m *model) suggestions() []string {
	query := strings.ToLower(string(m.input))
	if m.browsing || m.hideSuggestions || !strings.HasPrefix(query, "/") || strings.ContainsAny(query, " \n") {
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

func (m *model) insert(text string) {
	m.hideSuggestions = false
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
	width := max(2, m.width-2)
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
	limit := min(4, max(1, m.height-4))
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
