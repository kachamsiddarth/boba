package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestBrandRasterAndLayoutResize(t *testing.T) {
	logo := logoRaster()
	if len(logo) != logoHeight {
		t.Fatal("embedded PNG could not be decoded")
	}
	for _, row := range logo {
		if lipgloss.Width(row) != logoWidth || !strings.Contains(row, ";48;2;") {
			t.Fatal("logo row does not contain the expected pixel cells")
		}
	}
	m := newModel(t.Context(), nil, Settings{Model: "test", Workspace: "workspace"}, NewApproval(time.Second), nil)
	for _, size := range []tea.WindowSizeMsg{{Width: 100, Height: 30}, {Width: 60, Height: 19}, {Width: 40, Height: 12}, {Width: 15, Height: 10}} {
		m.Update(size)
		view := m.View().Content
		rows := strings.Split(view, "\n")
		if len(rows) != size.Height || len(m.header())+1 != m.headerHeight() {
			t.Fatalf("incorrect header or frame height for %+v", size)
		}
		for _, row := range rows {
			if lipgloss.Width(row) != size.Width {
				t.Fatalf("incorrect row width for %+v", size)
			}
		}
		if strings.Contains(view, logo[0]) != m.showLogo() {
			t.Fatalf("unexpected logo visibility for %+v", size)
		}
		for _, i := range []int{m.headerHeight() - 1, m.headerHeight() + m.conversationHeight()} {
			corner := "┣"
			if i == m.headerHeight()-1 {
				corner = "╰"
			}
			if i == m.headerHeight()+m.conversationHeight() && m.boxedEditor() {
				corner = "╭"
			}
			if !strings.Contains(ansi.Strip(rows[i]), corner) || !strings.Contains(ansi.Strip(rows[i]), "━") {
				t.Fatalf("missing joined separator at row %d for %+v", i, size)
			}
		}
		if !strings.Contains(ansi.Strip(rows[m.headerHeight()-1]), "╯") {
			t.Fatal("header divider is missing its right rounded junction")
		}
		if m.boxedEditor() {
			bottom := m.headerHeight() + m.conversationHeight() + 1 + len(m.editorRows())
			if !strings.Contains(ansi.Strip(rows[bottom]), "╰") || !strings.Contains(ansi.Strip(rows[bottom+1]), "Enter send") {
				t.Fatal("input border or shortcuts missing")
			}
		}
	}
}
