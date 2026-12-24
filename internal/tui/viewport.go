package tui

import (
	"regexp"
	"slices"
	"strings"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/styles"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// The viewport tracks the first visible row. Appends leave that row in place
// unless the reader was already at the bottom.
type viewport struct {
	rows               []string
	starts             []int
	top, height, width int
	markdown           *glamour.TermRenderer
	lastTool           bool
}

func (v *viewport) atBottom() bool { return v.top == max(0, len(v.rows)-v.height) }
func (v *viewport) bottom()        { v.top = max(0, len(v.rows)-v.height) }
func (v *viewport) move(rows int)  { v.top = min(max(0, v.top+rows), max(0, len(v.rows)-v.height)) }

func (v *viewport) adjust(height int, follow bool) {
	v.height = height
	if follow {
		v.bottom()
	} else {
		v.move(0)
	}
}

func (v *viewport) visible() []string {
	return v.rows[v.top:min(len(v.rows), v.top+v.height)]
}

func (v *viewport) dropFirst() {
	if len(v.starts) < 2 {
		return
	}
	n := v.starts[1]
	clear(v.rows[:n])
	v.rows, v.starts = v.rows[n:], v.starts[1:]
	if strings.HasPrefix(ansi.Strip(v.rows[0]), "├") {
		edge := textStyle.Foreground(lipgloss.Color("#806267"))
		v.rows[0] = edge.Render("╭" + strings.Repeat("─", v.width-2) + "╮")
	}
	for i := range v.starts {
		v.starts[i] -= n
	}
	v.top = max(0, v.top-n)
}

func (m *model) reflow() {
	old := &m.conversation
	follow := old.atBottom()
	index, offset := 0, 0
	if len(old.starts) > 0 {
		if i, exact := slices.BinarySearch(old.starts, old.top); exact {
			index = i
		} else {
			index = max(0, i-1)
		}
		offset = old.top - old.starts[index]
	}
	// Reserve a gutter so showing the scrollbar never reflows the transcript.
	width := max(1, m.contentWidth()-2)
	next := viewport{width: width}
	style := styles.DarkStyleConfig
	accent, body, border := accentColor, textColor, separatorColor
	style.Document.Color = &body
	style.H1.Color, style.H1.BackgroundColor = &accent, nil
	style.Heading.Color, style.H6.Color = &accent, &accent
	style.H2.Prefix, style.H3.Prefix, style.H4.Prefix, style.H5.Prefix, style.H6.Prefix = "", "", "", "", ""
	style.Link.Color, style.LinkText.Color, style.Image.Color = &accent, &accent, &accent
	style.ImageText.Color = &body
	style.HorizontalRule.Color, style.Table.Color = &border, &body
	style.Code.Color, style.Code.BackgroundColor = &accent, nil
	style.CodeBlock.Color, style.CodeBlock.BackgroundColor = &body, nil
	style.CodeBlock.Chroma, style.CodeBlock.Theme = nil, ""
	next.markdown, _ = glamour.NewTermRenderer(glamour.WithStyles(style),
		glamour.WithWordWrap(max(32, width-2)), glamour.WithTableWrap(true))
	for _, item := range m.entries {
		next.append(item)
	}
	if index < len(next.starts) {
		end := len(next.rows)
		if index+1 < len(next.starts) {
			end = next.starts[index+1]
		}
		next.top = min(next.starts[index]+offset, end-1)
	}
	next.adjust(m.conversationHeight(), follow)
	m.conversation = next
}

func (v *viewport) append(item entry) {
	if v.width < 10 {
		v.appendContent(item)
		v.lastTool = false
		return
	}
	tool := item.label == "Tool" || item.label == "Tool result" || item.label == "Tool error" || item.label == "Tool interrupted"
	border := "#806267"
	switch item.label {
	case "You":
		border = "#72505E"
	case "Boba":
		border = "#8F6664"
	}
	edge := textStyle.Foreground(lipgloss.Color(border))
	// Render the existing content at the available inner width.
	content := viewport{width: v.width - 4, markdown: v.markdown}
	content.appendContent(item)
	join := tool && v.lastTool && len(v.rows) > 0
	if join {
		// Reuse the preceding bottom edge as an internal separator.
		// Each entry keeps its own start for viewport navigation and eviction.
		v.starts = append(v.starts, len(v.rows)-1)
		v.rows[len(v.rows)-1] = edge.Render("├" + strings.Repeat("─", v.width-2) + "┤")
	} else {
		v.starts = append(v.starts, len(v.rows))
		if len(v.rows) > 0 {
			v.rows = append(v.rows, "")
		}
		v.rows = append(v.rows, edge.Render("╭"+strings.Repeat("─", v.width-2)+"╮"))
	}
	for _, row := range content.rows {
		padding := max(0, content.width-lipgloss.Width(row))
		v.rows = append(v.rows, edge.Render("│")+" "+row+strings.Repeat(" ", padding)+" "+edge.Render("│"))
	}
	v.rows = append(v.rows, edge.Render("╰"+strings.Repeat("─", v.width-2)+"╯"))
	v.lastTool = tool
}

func (v *viewport) appendContent(item entry) {
	v.starts = append(v.starts, len(v.rows))
	if len(v.rows) > 0 {
		v.rows = append(v.rows, "")
	}
	style := textStyle
	label := item.label
	body := item.text
	switch item.label {
	case "You":
		style = rose
	case "Warning", "Canceled":
		style = yellow
	case "Tool", "Tool interrupted":
		style, label = yellow, "◇"
	case "Error", "Tool error":
		style = red
		if item.label == "Tool error" {
			label = "✕"
		}
	case "Boba":
		style = rose
	case "Tool result":
		style, label = green, "✓"
	case "Bug Capsules", "Radar", "Radar events", "Help", "Radar help", "Capsule help", "GitHub help", "MOM", "Child agent":
		style = rose
	}
	if item.label == "Tool" || item.label == "Tool result" || item.label == "Tool error" || item.label == "Tool interrupted" {
		summary, details, _ := strings.Cut(body, "\n")
		body = style.Bold(true).Render("╭─ " + label + " " + summary)
		if details != "" {
			body += "\n│ " + strings.ReplaceAll(details, "\n", "\n│ ")
		}
		body += "\n" + style.Render("╰─")
	} else {
		v.rows = append(v.rows, style.Bold(true).Render(label))
	}
	if item.label == "Boba" && v.markdown != nil {
		if rendered, err := v.markdown.Render(body); err == nil {
			body = strings.Trim(onlyTextAndSGR(rendered), "\n")
		}
	}
	for _, line := range strings.Split(body, "\n") {
		if item.label == "Help" || strings.HasSuffix(item.label, " help") {
			v.appendReferenceLine(line)
			continue
		}
		if item.label == "Bug Capsules" {
			switch line {
			case "ID", "Original failure", "Recovery and relationships", "Executable", "Arguments (ordered)":
				line = rose.Bold(true).Render(line)
			}
		}
		plain := strings.TrimRight(ansi.Strip(line), " ")
		if lipgloss.Width(plain) > v.width {
			// Reflow oversized table and code rows without dropping text.
			line = ansi.Wrap(plain, v.width, "")
		} else if lipgloss.Width(line) > lipgloss.Width(plain) {
			line = ansi.Truncate(line, lipgloss.Width(plain), "")
		}
		v.rows = append(v.rows, strings.Split(line, "\n")...)
	}
}

func (v *viewport) appendReferenceLine(line string) {
	style, indent := textStyle, ""
	switch {
	case strings.HasPrefix(line, "    "):
		style, indent = muted, "    "
	case strings.HasPrefix(line, "  "):
		style, indent = rose.Bold(true), "  "
	case line != "" && (line == strings.ToUpper(line) || line == "Example"):
		style = rose.Bold(true)
	}
	indent = indent[:min(len(indent), v.width/3)]
	for _, row := range strings.Split(ansi.Wrap(strings.TrimSpace(line), max(1, v.width-len(indent)), ""), "\n") {
		v.rows = append(v.rows, indent+style.Render(row))
	}
}

var sgr = regexp.MustCompile("\x1b\\[[0-9:;]*m")

// Allow styling generated by Glamour, while removing OSC links and all other
// terminal instructions. Input text was already scrubbed before Markdown.
func onlyTextAndSGR(rendered string) string {
	var out strings.Builder
	start := 0
	for _, match := range sgr.FindAllStringIndex(rendered, -1) {
		out.WriteString(cleanText(ansi.Strip(rendered[start:match[0]])))
		out.WriteString(rendered[match[0]:match[1]])
		start = match[1]
	}
	out.WriteString(cleanText(ansi.Strip(rendered[start:])))
	return out.String()
}
