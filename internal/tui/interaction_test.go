package tui

import (
	"strings"
	"testing"
	"time"

	"boba/internal/permissions"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestHistoryAndTranscriptHaveIndependentNavigation(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	for range 40 {
		m.add("Note", "old output")
	}
	m.rememberPrompt("first")
	m.rememberPrompt("second")
	m.insert("draft\nsecond line")
	m.cursor = 3
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	top := m.conversation.top
	for _, step := range []struct {
		key  rune
		want string
	}{{tea.KeyUp, "second"}, {tea.KeyUp, "first"}, {tea.KeyDown, "second"}, {tea.KeyDown, "draft\nsecond line"}} {
		m.Update(tea.KeyPressMsg{Code: step.key})
		if string(m.input) != step.want || m.conversation.top != top {
			t.Fatalf("history or viewport changed unexpectedly: %q", m.input)
		}
	}
	if m.cursor != 3 {
		t.Fatal("draft cursor lost")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl})
	if !m.conversation.atBottom() || string(m.input) != "draft\nsecond line" {
		t.Fatal("scrolling changed the draft")
	}
}

func TestApprovalSelectionAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		keys []tea.KeyPressMsg
		want permissions.Outcome
	}{
		{[]tea.KeyPressMsg{{Code: tea.KeyEnter}}, permissions.Rejected},
		{[]tea.KeyPressMsg{{Code: tea.KeyUp}, {Code: tea.KeyEnter}}, permissions.Approved},
		{[]tea.KeyPressMsg{{Code: tea.KeyUp}, {Code: tea.KeyEsc}}, permissions.Rejected},
	} {
		m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
		p := approvalPrompt{ctx: t.Context(), reply: make(chan permissions.Outcome, 1), request: permissions.ApprovalRequest{Tool: "run_tests", Preview: permissions.Preview{Operation: "Run tests", Details: []permissions.Detail{{Label: "Command", Value: "go test ./..."}, {Label: "Working directory", Value: "workspace"}}}}}
		m.Update(p)
		view := ansi.Strip(m.View().Content)
		if !strings.Contains(view, "› 2. Deny") || !strings.Contains(view, "go test ./...") {
			t.Fatal("missing safe default or command")
		}
		for _, key := range tc.keys {
			m.Update(key)
		}
		if got := <-p.reply; got != tc.want {
			t.Fatalf("got %v want %v", got, tc.want)
		}
	}
}
