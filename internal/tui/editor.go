package tui

import (
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

var slashCommands = commandNames()

type promptRecall struct {
	prompts     []string
	back        int
	draft       string
	draftCursor int
}

func (m *model) rememberPrompt(prompt string) {
	h := &m.recall
	h.back, h.draft, h.draftCursor = 0, "", 0
	if n := len(h.prompts); n > 0 && h.prompts[n-1] == prompt {
		return
	}
	if len(h.prompts) == maxTurns {
		copy(h.prompts, h.prompts[1:])
		h.prompts = h.prompts[:len(h.prompts)-1]
	}
	h.prompts = append(h.prompts, prompt)
}

type promptSearch struct {
	input    string
	cursor   int
	selected int
}

func (m *model) promptMatches() []string {
	query := strings.ToLower(string(m.input))
	var matches []string
	for i := len(m.recall.prompts) - 1; i >= 0; i-- {
		if prompt := m.recall.prompts[i]; strings.Contains(strings.ToLower(prompt), query) {
			matches = append(matches, prompt)
		}
	}
	return matches
}

func (m *model) searchPromptKey(key tea.KeyPressMsg) {
	search := m.promptSearch
	switch key.Keystroke() {
	case "esc":
		m.input, m.cursor, m.promptSearch = []rune(search.input), search.cursor, nil
	case "enter":
		if matches := m.promptMatches(); search.selected < len(matches) {
			m.input = []rune(matches[search.selected])
			m.cursor, m.promptSearch = len(m.input), nil
		}
	case "up", "ctrl+r", "down":
		if matches := m.promptMatches(); len(matches) > 0 {
			direction := 1
			if key.Keystroke() == "down" {
				direction = -1
			}
			search.selected = (search.selected + direction + len(matches)) % len(matches)
		}
	case "backspace":
		if len(m.input) > 0 {
			m.input = m.input[:len(m.input)-1]
			m.cursor, search.selected = len(m.input), 0
		}
	default:
		if key.Text != "" {
			m.insert(key.Text)
		}
	}
}

func (m *model) recallPrompt(direction int) {
	h := &m.recall
	next := min(len(h.prompts), max(0, h.back-direction))
	if next == h.back {
		return
	}
	if h.back == 0 {
		h.draft, h.draftCursor = string(m.input), m.cursor
	}
	h.back = next
	if next == 0 {
		m.input, m.cursor = []rune(h.draft), h.draftCursor
		h.draft, h.draftCursor = "", 0
	} else {
		m.input = []rune(h.prompts[len(h.prompts)-next])
		m.cursor = len(m.input)
	}
	m.hideSuggestions = false
	m.resetSelection()
}

func isSlashCommand(value string) bool {
	return slices.Contains(slashCommands, strings.ToLower(value))
}

func (m *model) suggestions() []string {
	query := strings.ToLower(string(m.input))
	if m.customScreen != nil || m.pending != nil || m.promptSearch != nil || m.browsing || m.hideSuggestions || !strings.HasPrefix(query, "/") || strings.ContainsAny(query, " \n") {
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
	if m.promptSearch != nil {
		m.promptSearch.selected = 0
	}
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

type inputRow struct{ start, end int }

func (m *model) inputLayout() ([]inputRow, int) {
	width := max(2, m.contentWidth()-2)
	start, cells := 0, 0
	var rows []inputRow
	for i, r := range m.input {
		if r == '\n' {
			rows = append(rows, inputRow{start, i})
			start, cells = i+1, 0
			continue
		}
		size := lipgloss.Width(string(r))
		if cells+size > width {
			rows = append(rows, inputRow{start, i})
			start, cells = i, 0
		}
		cells += size
	}
	rows = append(rows, inputRow{start, len(m.input)})
	line := len(rows) - 1
	for line > 0 && rows[line].start > m.cursor {
		line--
	}
	return rows, line
}

func (m *model) moveInputLine(delta int) bool {
	rows, line := m.inputLayout()
	to := line + delta
	if to < 0 || to >= len(rows) {
		return false
	}
	column := lipgloss.Width(string(m.input[rows[line].start:m.cursor]))
	row := rows[to]
	end := row.end
	if to+1 < len(rows) && rows[to+1].start == end {
		end-- // A wrapped row's ending insertion point belongs to the next row.
	}
	m.cursor = row.start
	for cells := 0; m.cursor < end; m.cursor++ {
		cells += lipgloss.Width(string(m.input[m.cursor]))
		if cells > column {
			break
		}
	}
	return true
}

func (m *model) editorRows() []string {
	width := max(2, m.contentWidth()-2)
	if len(m.input) == 0 {
		prompt := "Ask Boba anything…"
		if m.browsing {
			prompt = "Tab to return to input"
		} else if m.promptSearch != nil {
			prompt = "Search previous prompts…"
		}
		return []string{rose.Render("› ") + ansi.Truncate(prompt, width, "…")}
	}
	rows, caretRow := m.inputLayout()
	limit := m.editorHeightLimit()
	start := max(0, caretRow-limit+1)
	var lines []string
	for i := start; i < min(len(rows), start+limit); i++ {
		row := rows[i]
		body := string(m.input[row.start:row.end])
		if i == caretRow && !m.browsing {
			if m.cursor < row.end {
				body = string(m.input[row.start:m.cursor]) + cursor.Render(string(m.input[m.cursor])) + string(m.input[m.cursor+1:row.end])
			} else if lipgloss.Width(body) < width {
				body += cursor.Render(" ")
			}
		}
		prefix := "  "
		if i == start {
			prefix = "› "
		}
		lines = append(lines, rose.Render(prefix)+body)
	}
	return lines
}
