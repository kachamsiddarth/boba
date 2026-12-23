package tui

import (
	"fmt"
	"strings"

	"boba/internal/permissions"
)

func permissionGroup(name string) string {
	switch name {
	case "list_directory", "read_file", "file_info", "search_files":
		return "Workspace read"
	case "write_file", "edit_file", "create_directory":
		return "File modifications"
	case "run_tests", "run_build", "run_command":
		return "Command execution"
	case "git_status", "git_branches", "git_log", "git_diff":
		return "Git operations"
	case "github_list_repositories", "github_list_issues", "github_list_pull_requests":
		return "GitHub operations"
	case "calculator":
		return "Utilities"
	case "spawn_subagent":
		return "Subagent orchestration"
	default:
		return "Other registered tools"
	}
}

func (m *model) showPermissions() {
	if m.runtime == nil {
		m.add("Permissions", "Runtime unavailable. See /status.")
		return
	}
	statuses, err := m.runtime.ToolAvailability()
	if err != nil {
		m.add("Permissions", "Could not evaluate the active permission policy.")
		return
	}
	groups := []string{"Workspace read", "File modifications", "Command execution", "Git operations", "GitHub operations", "Utilities", "Subagent orchestration", "Other registered tools"}
	var lines []string
	for _, group := range groups {
		var items []string
		for _, status := range statuses {
			if permissionGroup(status.Definition.Name) != group {
				continue
			}
			decision := "DENY"
			switch status.Decision {
			case permissions.Allow:
				decision = "ALLOW"
			case permissions.RequireApproval:
				decision = "ASK"
			}
			source := status.RuleSource
			if source == "" {
				source = "policy"
			}
			items = append(items, fmt.Sprintf("  %s · %s · %s\n    %s", decision, singleLine(status.Definition.Name), source, singleLine(status.Definition.Description)))
		}
		if len(items) > 0 {
			lines = append(lines, strings.ToUpper(group), strings.Join(items, "\n"))
		}
	}
	if len(lines) == 0 {
		lines = append(lines, "No registered tools.")
	}
	m.showReference("Permissions", "Configured policy · Execution is checked again for every call.\n\n"+strings.Join(lines, "\n\n"))
}
