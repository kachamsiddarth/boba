package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"boba/internal/contextusage"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestContextPanelLifecycle(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{Model: "model", Provider: "provider"}, NewApproval(time.Second), nil)
	m.Update(tea.WindowSizeMsg{Width: 88, Height: 40})
	m.add("You", "conversation content")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.cancelTurn = cancel
	submit(m, "/context")
	if !m.contextPanel.open || !strings.Contains(m.render(), "No model request yet") {
		t.Fatal("empty dashboard not opened")
	}
	for _, count := range []int{800, 1200} {
		m.contextFeed.record(contextusage.Snapshot{Estimated: 2000, HasBreakdown: true, Reported: count, Stage: contextusage.Completed})
	}
	m.key(tea.KeyPressMsg{Text: "r"})
	output := ansi.Strip(m.render())
	for _, part := range []string{"Context capacity: Unknown", "Context used: 1,200 tokens", "provider reported", "PARTIALLY MEASURED", "+400 tokens", "Retrieved knowledge · not identified separately"} {
		if !strings.Contains(output, part) {
			t.Errorf("missing %q", part)
		}
	}
	if strings.Contains(output, "Context remaining") || strings.Contains(output, "conversation content") {
		t.Fatal("dashboard rendered unknown capacity math or private content")
	}
	m.Update(tea.WindowSizeMsg{Width: 18, Height: 8})
	m.key(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if m.contextPanel.offset == 0 {
		t.Fatal("unable to scroll on narrow terminal")
	}
	m.key(tea.KeyPressMsg{Text: "h"})
	for _, line := range strings.Split(m.render(), "\n") {
		if lipgloss.Width(line) > 18 {
			t.Fatal("dashboard exceeded terminal width")
		}
	}
	m.key(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.contextPanel.open || ctx.Err() != nil {
		t.Fatal("closing the panel canceled the active turn or failed to return")
	}
}

func TestContextKnownCapacityAndLiveUpdate(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{ContextWindowTokens: 1000, ContextBudget: 800, ContextReserve: 100}, NewApproval(time.Second), nil)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	submit(m, "/context")
	m.contextFeed.record(contextusage.Snapshot{Estimated: 950, HasBreakdown: true, Stage: contextusage.Assembled})
	m.Update(m.waitContext()())
	output := ansi.Strip(m.render())
	for _, part := range []string{"1,000 tokens", "800 tokens", "Critical · 95% used", "Context remaining: 50 tokens", "awaiting provider"} {
		if !strings.Contains(output, part) {
			t.Errorf("missing %q", part)
		}
	}
}
