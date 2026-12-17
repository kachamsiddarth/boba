package tui

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"boba/internal/contextusage"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type contextPanel struct {
	open, help bool
	offset     int
	contextMetrics
}

type contextMetrics struct {
	latest, lastCompleted, priorCompleted contextusage.Snapshot
	hasLatest                             bool
}

// The worker publishes aggregates without blocking on rendering or approvals.
// A single queued notification is sufficient to fetch the latest metrics.
type contextFeed struct {
	mu      sync.Mutex
	metrics contextMetrics
	changed chan struct{}
}

func (f *contextFeed) record(snapshot contextusage.Snapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metrics.latest, f.metrics.hasLatest = snapshot, true
	if snapshot.Stage == contextusage.Completed {
		f.metrics.priorCompleted, f.metrics.lastCompleted = f.metrics.lastCompleted, snapshot
	}
	select {
	case f.changed <- struct{}{}:
	default:
	}
}

func (f *contextFeed) clear() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metrics = contextMetrics{}
}

type contextChanged struct{}

func (m *model) waitContext() tea.Cmd {
	ctx, changed := m.ctx, m.contextFeed.changed
	return func() tea.Msg {
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
			return contextChanged{}
		}
	}
}

func (m *model) refreshContext() {
	m.contextFeed.mu.Lock()
	m.contextPanel.contextMetrics = m.contextFeed.metrics
	m.contextFeed.mu.Unlock()
	if m.contextPanel.open {
		m.scrollContext(0)
	}
}

func (m *model) contextKey(key tea.KeyPressMsg) {
	panel := &m.contextPanel
	stroke := key.Keystroke()
	if key.Mod&^tea.ModShift == 0 {
		switch text := strings.ToLower(key.Text); text {
		case "r", "h":
			stroke = text
		}
	}
	switch stroke {
	case "esc":
		panel.open = false
	case "r", "shift+r":
		panel.offset = 0
		m.refreshContext()
	case "home":
		panel.offset = 0
	case "h", "shift+h":
		panel.help = !panel.help
		panel.offset = 0
	case "up":
		m.scrollContext(-1)
	case "down":
		m.scrollContext(1)
	case "pgup":
		m.scrollContext(-m.contextBodyHeight())
	case "pgdown":
		m.scrollContext(m.contextBodyHeight())
	case "end":
		panel.offset = max(0, len(m.contextRows())-m.contextBodyHeight())
	}
}

func (m *model) contextHints() []string {
	return strings.Split(ansi.Wrap("Esc close · R refresh · H help · ↑/↓ scroll", m.contentWidth(), ""), "\n")
}

func (m *model) contextBodyHeight() int { return max(1, m.height-1-len(m.contextHints())) }

func (m *model) scrollContext(amount int) {
	panel := &m.contextPanel
	panel.offset = min(max(0, panel.offset+amount), max(0, len(m.contextRows())-m.contextBodyHeight()))
}

func (m *model) renderContext() string {
	heading := "BOBA CONTEXT MICROSCOPE"
	if m.contentWidth() < len(heading) {
		heading = "CONTEXT"
	}
	rows := m.contextRows()
	height := m.contextBodyHeight()
	start := min(m.contextPanel.offset, max(0, len(rows)-height))
	frame := []string{m.paint(blue.Bold(true).Render(heading), surfaceColor)}
	for i := 0; i < height; i++ {
		row := ""
		if start+i < len(rows) {
			row = rows[start+i]
		}
		frame = append(frame, m.paint(row, backgroundColor))
	}
	for _, hint := range m.contextHints() {
		frame = append(frame, m.paint(hint, surfaceColor))
	}
	return strings.Join(frame[:min(len(frame), m.height)], "\n")
}

func (m *model) contextRows() []string {
	var rows []string
	add := func(line string) { rows = append(rows, strings.Split(ansi.Wrap(line, m.contentWidth(), ""), "\n")...) }
	heading := func(line string) { add(blue.Bold(true).Render(line)) }
	panel := m.contextPanel
	add("Model: " + singleLine(available(m.settings.Model)))
	add("Provider: " + singleLine(available(m.settings.Provider)))
	limit := m.settings.ContextWindowTokens
	capacity := "Unknown"
	if limit > 0 {
		capacity = tokenCount(limit) + " tokens"
	}
	add("Context capacity: " + capacity)
	if m.settings.ContextBudget > 0 {
		add(fmt.Sprintf("Boba budget: %s tokens (%s reserved for response)", tokenCount(m.settings.ContextBudget), tokenCount(m.settings.ContextReserve)))
	}
	add("")
	if panel.help {
		heading("READING THE DASHBOARD")
		add("Usage shows the latest model request, after Boba selects context. Earlier conversation may have been left out of that request.")
		add("Actual totals come from the provider or a compatible tokenizer. Breakdown values use Boba's conservative estimate and may add up to a different total.")
		add("Conversation history covers earlier user and assistant messages. Current request includes the latest prompt and associated assistant tool calls. Tool results are counted separately.")
		add("Retrieved knowledge is only shown separately when the request identifies it.")
		add("The dashboard updates as requests run. R returns to the top of the latest snapshot.")
		return rows
	}
	heading("CONTEXT UTILIZATION")
	if !panel.hasLatest {
		add("No model request yet. Send a message to measure usage.")
		return rows
	}
	snapshot := panel.latest
	used, source, availableTotal := snapshot.Total()
	switch snapshot.Stage {
	case contextusage.Assembled:
		add("Request assembled · awaiting provider")
	case contextusage.Completed:
		add("Latest completed request")
	case contextusage.Failed:
		add("Latest request did not complete")
	}
	if availableTotal {
		add("Context used: " + tokenCount(used) + " tokens")
		add(source)
		if limit > 0 {
			percent, remaining, status := contextusage.Utilization(used, limit)
			style := green
			switch status {
			case "Moderate":
				style = yellow
			case "High", "Critical":
				style = red
			}
			add(style.Bold(true).Render(fmt.Sprintf("%s · %.0f%% used", status, math.Floor(percent))))
			add(contextBar(min(46, m.contentWidth()), percent/100, style))
			add("Context remaining: " + tokenCount(remaining) + " tokens")
		}
		previous := panel.lastCompleted
		if snapshot.Stage == contextusage.Completed {
			previous = panel.priorCompleted
		}
		if prior, priorSource, ok := previous.Total(); ok && priorSource == source {
			add(fmt.Sprintf("Since previous request: %+d tokens", used-prior))
		}
	} else {
		add("Token usage unavailable")
	}
	if !snapshot.HasBreakdown {
		return rows
	}
	if source != "Estimated" {
		heading("BREAKDOWN · PARTIALLY MEASURED")
	} else {
		heading("BREAKDOWN · ESTIMATED")
	}
	add("Category bars show shares of the estimated prompt.")
	breakdown := snapshot.Breakdown
	for _, item := range []struct {
		label string
		cost  int
	}{
		{"System instructions", breakdown.System},
		{"Conversation history", breakdown.History},
		{"Tool definitions", breakdown.ToolDefinitions},
		{"Tool results", breakdown.ToolResults},
		{"Current request", breakdown.Current},
		{"Other context", breakdown.Other},
	} {
		add(item.label + " · " + tokenCount(item.cost) + " tokens")
		share := float64(item.cost) / float64(max(1, snapshot.Estimated))
		add(contextBar(min(28, m.contentWidth()), share, blue))
	}
	add("Retrieved knowledge · not identified separately")
	return rows
}

func contextBar(width int, share float64, filled lipgloss.Style) string {
	count := int(math.Round(float64(width) * min(1, max(0, share))))
	empty := textStyle.Foreground(lipgloss.Color(borderColor))
	return filled.Render(strings.Repeat("█", count)) + empty.Render(strings.Repeat("░", width-count))
}

func tokenCount(value int) string {
	digits := strconv.Itoa(value)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return digits
}
