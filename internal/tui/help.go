package tui

import "strings"

type helpCommand struct{ usage, description string }
type helpGroup struct {
	title    string
	commands []helpCommand
}

var shellReference = []helpGroup{
	{"Chat", []helpCommand{
		{"/help", "Show this command reference."},
		{"/model", "Show the active model."},
		{"/retry", "Resume the interrupted turn."},
		{"/abandon", "Discard the interrupted turn."},
		{"/clear", "Clear the conversation."},
		{"/export", "Save the conversation and retained TUI activity to a text file."},
		{"/context", "Inspect context usage."},
	}},
	{"Workspace and tools", []helpCommand{
		{"/tools", "List tools and their availability."},
		{"/permissions", "Inspect effective tool permissions."},
		{"/custom-tool", "Open custom tool management."},
		{"/github", "Show GitHub integration commands."},
		{"/radar", "Show the local repository intelligence reference."},
		{"/workspace", "Show the workspace path."},
		{"/status", "Show runtime status."},
		{"/config", "Show active configuration details."},
	}},
	{"Terminal", []helpCommand{
		{"/exit", "Close Boba."},
	}},
}

var radarReference = []helpGroup{
	{"Repositories and indexing", []helpCommand{
		{"/radar status", "Show indexing status."},
		{"/radar repos", "Discover repositories and show registration status."},
		{"/radar register <repository-id>", "Register a discovered repository."},
		{"/radar refresh", "Start incremental indexing."},
		{"/radar pause", "Pause indexing."},
		{"/radar resume", "Resume indexing."},
		{"/radar cancel", "Cancel active indexing."},
	}},
	{"Search and inspection", []helpCommand{
		{"/radar search <query>", "Search indexed repository context."},
		{"/radar inspect <id>", "Inspect a result or pin."},
		{"/radar pins [offset]", "List saved pins."},
		{"/radar pin <id>", "Save a result as a pin."},
		{"/radar unpin <id>", "Remove a saved pin."},
		{"/radar dismiss <id>", "Dismiss the result."},
		{"/radar share", "Toggle sharing saved pins on the next chat turn."},
	}},
	{"Monitoring and findings", []helpCommand{
		{"/radar monitor <repos|start|stop|status|health|pause|resume>", "Inspect or control the background monitor."},
		{"/radar monitor <git-on|git-off|execution-on|execution-off>", "Control what the monitor collects."},
		{"/radar events [repository-id|all] [before-id]", "List recorded engineering events."},
		{"/radar trace <execution-id|latest> [after-id]", "Read an agent execution trace."},
		{"/radar findings [state] [after-id]", "List correlated findings."},
		{"/radar finding <id>", "Inspect a finding."},
		{"/radar resolve <id>", "Resolve a finding."},
		{"/radar dismiss-finding <id>", "Dismiss a finding."},
	}},
}

var capsuleReference = []helpGroup{
	{"Bug Capsules", []helpCommand{
		{"/radar capsules [--repo ID] [--status STATUS] [--offset N]", "List captured failures."},
		{"/radar capsule <id>", "Inspect the original failure and evidence counts."},
		{"/radar capsule executions <id> [--before N]", "Show execution history and recovery candidates."},
		{"/radar capsule relationships <id> [--before N]", "Show recurrences and related capsules."},
		{"/radar capsule history <id> [--after N]", "Show lifecycle history."},
		{"/radar capsule output <id> [--stream STREAM] [--offset N]", "Read captured output."},
	}},
	{"Capsule lifecycle", []helpCommand{
		{"/radar capsule investigate <id> [--note text]", "Mark a failure under investigation."},
		{"/radar capsule resolve <id> [--note text]", "Prepare a resolution."},
		{"/radar capsule dismiss <id> [--note text]", "Prepare a dismissal."},
		{"/radar capsule reopen <id> [--note text]", "Prepare to reopen a capsule."},
		{"/radar capsule confirm", "Confirm the pending lifecycle change."},
		{"/radar capsule cancel", "Cancel the pending lifecycle change."},
	}},
}

var githubReference = []helpGroup{
	{"Connection", []helpCommand{
		{"/github connect [--session]", "Connect a GitHub account."},
		{"/github status", "Show connection status."},
		{"/github disconnect", "Disconnect the GitHub account."},
	}},
	{"Repositories", []helpCommand{
		{"/github repos [next]", "List accessible repositories or request the next page."},
		{"/github select owner/repo", "Select a repository."},
		{"/github issues", "List issues in the selected repository."},
		{"/github pulls", "List pull requests in the selected repository."},
	}},
}

func commandNames() []string {
	var names []string
	for _, group := range shellReference {
		for _, command := range group.commands {
			name, _, _ := strings.Cut(command.usage, " ")
			names = append(names, name)
		}
	}
	return names
}

func commandDescription(name string) string {
	for _, group := range shellReference {
		for _, command := range group.commands {
			usage, _, _ := strings.Cut(command.usage, " ")
			if usage == name {
				return command.description
			}
		}
	}
	return ""
}

func referenceText(intro, example string, groups ...[]helpGroup) string {
	var text strings.Builder
	text.WriteString(intro + "\n")
	for _, collection := range groups {
		for _, group := range collection {
			text.WriteString("\n" + strings.ToUpper(group.title) + "\n")
			for _, command := range group.commands {
				text.WriteString("  " + command.usage + "\n    " + command.description + "\n")
			}
		}
	}
	return text.String() + "\nExample\n  " + example
}

func (m *model) showRadarHelp() {
	m.showReference("Radar help", referenceText("Local repository intelligence. Start TUI with --radar-root to enable indexing.",
		"/radar search where are commands registered?", radarReference, capsuleReference))
}

func (m *model) showReference(label, body string) {
	m.add(label, body)
	v := &m.conversation
	index := len(v.starts) - 1
	if index > 0 && m.entries[index-1].label == "You" {
		index--
	}
	v.top = min(v.starts[index], max(0, len(v.rows)-v.height))
}
