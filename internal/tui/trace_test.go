package tui

import (
	"strings"
	"testing"
	"time"

	"boba/internal/radar/events"
	"github.com/charmbracelet/x/ansi"
)

func TestAgentTraceRendersActivityWithoutChangingConversation(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	for _, event := range []events.AgentTrace{
		{ExecutionID: "example", Role: "mom", Stage: "started"},
		{ExecutionID: "example", Role: "mom", Stage: "delegation_requested"},
		{ExecutionID: "example", Role: "child", AgentID: "reviewer", Assignment: 1, Stage: "started"},
		{ExecutionID: "example", Role: "child", AgentID: "reviewer", Assignment: 1, Stage: "deadline_exceeded", ProviderRequests: 1},
		{ExecutionID: "example", Role: "mom", Stage: "completed", ProviderRequests: 2, ToolAttempts: 1, ChildAdmissions: 1},
	} {
		m.Update(agentTraceNotice(event))
	}
	// Branding occupies more rows, so trace entries may require scrolling.
	view := ansi.Strip(strings.Join(m.conversation.rows, "\n"))
	for _, want := range []string{"execution example", "Requested a child batch", "reviewer · assignment 1 · running",
		"deadline exceeded", "provider requests 2", "tool attempts 1", "children 1"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing trace detail %q", want)
		}
	}
	if len(m.history) != 0 || m.pending != nil {
		t.Fatal("trace messages changed the conversation or approval state")
	}
}
