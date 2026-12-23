package tui

import (
	"strings"
	"testing"
	"time"

	"boba/internal/llm"
	"boba/internal/radar/events"
	"boba/internal/skills"
)

func TestSkillActivityDoesNotShowInstructions(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.Update(agentTraceNotice(events.AgentTrace{Role: "mom", Stage: "skill_loaded", SkillName: "review"}))
	m.addToolResult(llm.Message{ToolName: skills.LoadTool, Content: "private instructions fixture"})
	m.addToolResult(llm.Message{ToolName: skills.ResourceTool, Content: "private resource fixture"})
	text := m.View().Content
	if !strings.Contains(text, "MOM loaded skill review") || strings.Contains(text, "private") {
		t.Fatal("skill activity absent or content exposed")
	}
}
