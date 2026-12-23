package tui

import (
	"strings"

	"boba/internal/radar/events"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func toolTitle(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "_", " "))
}

func (m *model) permissionPanel() ([]string, bool) {
	req := m.pending.request
	display := events.NewCapsuleDisplay("", m.settings.ExportProviderCredential)
	safe := func(text string) bool {
		return display.Text(text) == text && singleLine(text) == text
	}
	if req.Tool == "" || req.Preview.Operation == "" || !safe(req.Tool) || !safe(req.Preview.Operation) {
		return nil, false
	}
	width := max(1, m.contentWidth()-2)
	edge, diamond := "│", "◇"
	if m.settings.ASCII {
		edge, diamond = "|", "*"
	}
	lines := []string{yellow.Bold(true).Render("Permission required · Boba wants to execute")}
	add := func(text string, style lipgloss.Style) {
		for _, row := range strings.Split(ansi.Wrap(text, width, ""), "\n") {
			lines = append(lines, rose.Render(edge)+" "+style.Render(row))
		}
	}
	add(diamond+" "+toolTitle(req.Tool), rose.Bold(true))
	add(req.Tool, muted)
	add(req.Preview.Operation, textStyle)
	for _, detail := range req.Preview.Details {
		if !safe(detail.Label) || !safe(detail.Value) {
			return nil, false
		}
		label := detail.Label
		switch label {
		case "Path":
			label = "Target path"
		}
		add(strings.ToUpper(label), muted.Bold(true))
		style := textStyle
		if detail.Label == "Access" {
			style = yellow
		}
		add(detail.Value, style)
	}
	for i, choice := range []string{"1. Allow once", "2. Deny"} {
		if m.approvalChoice == i {
			lines = append(lines, rose.Bold(true).Render("› "+choice))
		} else {
			lines = append(lines, muted.Render("  "+choice))
		}
	}
	return lines, true
}

func (m *model) approvalFits() bool {
	if m.width < 24 || m.height < 5 {
		return false
	}
	lines, safe := m.permissionPanel()
	if !safe || len(lines) > m.conversationHeight() {
		return false
	}
	for _, line := range lines {
		if lipgloss.Width(line) > m.contentWidth() {
			return false
		}
	}
	return true
}
