package tui

import (
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestMessageOutlinesAndToolGrouping(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	for _, item := range []entry{{label: "You", text: "Hello"}, {label: "Boba", text: "Response"},
		{label: "Tool", text: "read_file"}, {label: "Tool result", text: "read_file\nresult"}} {
		m.add(item.label, item.text)
	}
	v := &m.conversation
	if len(v.starts) != 4 {
		t.Fatal("each entry must retain a navigation start")
	}
	for _, row := range v.rows {
		if lipgloss.Width(row) > v.width {
			t.Fatal("message exceeds viewport width")
		}
	}
	if !strings.HasPrefix(ansi.Strip(v.rows[v.starts[3]]), "├") {
		t.Fatal("adjacent tool activity should share an outline")
	}
	for range 3 {
		v.dropFirst()
	}
	if !strings.HasPrefix(ansi.Strip(v.rows[0]), "╭") {
		t.Fatal("remaining tool section lost its top border after eviction")
	}
}
