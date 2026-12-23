package tui

import (
	"fmt"
	"strings"
	"time"

	"boba/internal/radar/events"
)

type agentTraceNotice events.AgentTrace

func (m *model) showAgentTrace(event events.AgentTrace) {
	if stage, ok := strings.CutPrefix(event.Stage, "mcp_"); ok {
		detail := strings.ReplaceAll(stage, "_", " ")
		if event.MCPTool != "" {
			detail = event.MCPTool + " · " + detail
		}
		m.add("MCP · "+singleLine(event.MCPServer), singleLine(detail))
		return
	}
	if strings.HasPrefix(event.Stage, "skill_") {
		actor := "MOM"
		if event.Role == "child" {
			actor = singleLine(event.AgentID)
		}
		switch event.Stage {
		case "skill_loaded":
			m.add("Skill", strings.TrimSpace(actor+" loaded skill "+singleLine(event.SkillName)))
		case "skill_resource_read":
			m.add("Skill", strings.TrimSpace(actor+" read a resource for "+singleLine(event.SkillName)))
		case "skill_load_failed":
			if event.Role == "child" {
				m.add("Skill", actor+" could not read the skill or resource. Check the package with boba skills validate.")
			}
		}
		return
	}
	stage := strings.ReplaceAll(event.Stage, "_", " ")
	if event.Role == "mom" {
		switch event.Stage {
		case "started", "resumed":
			m.add("MOM", fmt.Sprintf("%s · execution %s", stage, event.ExecutionID))
		case "delegation_requested":
			m.add("MOM", fmt.Sprintf("Requested a child batch %s", event.BatchID[:min(8, len(event.BatchID))]))
		case "delegation_rejected":
			m.add("MOM", "Delegation returned no child results")
		case "completed", "failed", "cancelled", "deadline_exceeded", "paused":
			m.add("MOM", fmt.Sprintf("%s · provider requests %d · tool attempts %d · children %d · %s",
				stage, event.ProviderRequests, event.ToolAttempts, event.ChildAdmissions,
				(time.Duration(event.ElapsedMS)*time.Millisecond).Round(time.Millisecond)))
		}
		return
	}
	switch event.Stage {
	case "started":
		m.add("Child agent", fmt.Sprintf("%s · assignment %d · running", event.AgentID, event.Assignment))
	case "assignment_rejected":
		m.add("Child agent", fmt.Sprintf("%s · assignment %d · rejected", event.AgentID, event.Assignment))
	case "completed", "failed", "cancelled", "deadline_exceeded":
		m.add("Child agent", fmt.Sprintf("%s · assignment %d · %s · requests %d · tool attempts %d",
			event.AgentID, event.Assignment, stage, event.ProviderRequests, event.ToolAttempts))
	}
}
