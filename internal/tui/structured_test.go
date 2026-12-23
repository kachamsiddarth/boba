package tui

import (
	"strings"
	"testing"
	"time"

	"boba/internal/llm"
	"boba/internal/permissions"
	"boba/internal/tools"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestStructuredToolOutput(t *testing.T) {
	for _, tc := range []struct {
		tool, raw string
		contains  []string
	}{
		{"list_directory", `{"paths":["cmd","README.md"],"truncated":false}`, []string{"DIRECTORY LISTING", "README.md", "2 entries · Complete"}},
		{"search_files", `{"paths":[],"truncated":true}`, []string{"SEARCH RESULTS", "0 entries · Truncated"}},
		{"file_info", `{"name":"a.go","type":"file","size":12,"modified":"today"}`, []string{"FILE INFORMATION", "a.go", "size: 12"}},
		{"other", `{"nested":[true,null,1234567890123456789,"a\nb"]}`, []string{"true", "null", "1234567890123456789", "a\n"}},
		{"git_status", "## main\n M file.go\n?? new.go\n", []string{"GIT STATUS", "main", "file.go", "??  new.go"}},
		{"other", "{broken", []string{"{broken"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			got := formatToolOutput(tc.tool, tc.raw)
			for _, want := range tc.contains {
				if !strings.Contains(got, want) {
					t.Errorf("%q missing %q", got, want)
				}
			}
		})
	}
}

func TestOutputInspectionIsRedactedAndDoesNotChangeHistory(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{ExportProviderCredential: "fixture-secret"}, NewApproval(time.Second), nil)
	m.addToolResult(llm.Message{ToolName: "other", Content: `{"value":"fixture-secret"}`})
	last := m.entries[len(m.entries)-1].text
	if strings.Contains(last, "fixture-secret") || !strings.Contains(last, "[REDACTED]") || !strings.Contains(last, "value:") || len(m.history) != 0 {
		t.Fatalf("unexpected output inspection: %q", last)
	}
}

type permissionViewRuntime struct{ Runtime }

func (permissionViewRuntime) ToolAvailability() ([]tools.ToolAvailability, error) {
	return []tools.ToolAvailability{
		{Definition: llm.ToolDefinition{Name: "read_file", Description: "Read a file"}, Decision: permissions.Allow, RuleSource: "explicit"},
		{Definition: llm.ToolDefinition{Name: "run_tests", Description: "Run tests"}, Decision: permissions.RequireApproval, RuleSource: "explicit"},
		{Definition: llm.ToolDefinition{Name: "other", Description: "Other tool"}, Decision: permissions.Deny, RuleSource: "default"},
	}, nil
}

func TestPermissionsViewAndApprovalChoices(t *testing.T) {
	m := newModel(t.Context(), permissionViewRuntime{}, Settings{}, NewApproval(time.Second), nil)
	m.slash("/permissions")
	// The taller branding may leave some policy groups below the viewport.
	view := ansi.Strip(strings.Join(m.conversation.rows, "\n"))
	for _, want := range []string{"WORKSPACE READ", "ALLOW · read_file", "ASK · run_tests", "DENY · other"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, tc := range []struct {
		key  string
		want permissions.Outcome
	}{{"1", permissions.Approved}, {"2", permissions.Rejected}} {
		p := approvalPrompt{ctx: t.Context(), reply: make(chan permissions.Outcome, 1), request: permissions.ApprovalRequest{
			Tool: "run_tests", Preview: permissions.Preview{Operation: "Run tests", Details: []permissions.Detail{{Label: "Command", Value: "go test ./..."}}},
		}}
		m.Update(p)
		m.Update(tea.KeyPressMsg{Text: tc.key})
		select {
		case <-p.reply:
			t.Fatal("selection submitted without confirmation")
		default:
		}
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if got := <-p.reply; got != tc.want {
			t.Fatalf("%s: got %v", tc.key, got)
		}
	}
}
