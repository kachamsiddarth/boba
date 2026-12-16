package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"boba/internal/llm"
)

func TestExportConversation(t *testing.T) {
	workspace := t.TempDir()
	large := strings.Repeat("a long line with Unicode 雪 and emoji 🧋\n", 3000)
	history := []llm.Message{
		{Role: llm.RoleUser, Content: "old prompt\n\tindented line"},
		{Role: llm.RoleAssistant, Content: "Checking the result.", ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "calculator", Arguments: json.RawMessage(`{"expression":"24 + 18"}`)}}},
		{Role: llm.RoleTool, ToolCallID: "call_1", ToolName: "calculator", Content: `{"answer":42}`},
		{Role: llm.RoleUser, Content: "next prompt"},
		{Role: llm.RoleAssistant, Content: large + "last line"},
	}
	meta := Metadata{Workspace: workspace, Model: "fixture-model"}
	path, err := Export(t.Context(), meta, history)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(path) || filepath.Dir(path) != filepath.Join(workspace, ".boba", "exports") || filepath.Ext(path) != ".txt" {
		t.Fatalf("unexpected export path: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var previous int
	for _, part := range []string{"Exported At:", "Model: fixture-model", "Total Messages: 5", "[USER]\nold prompt\n\tindented line", "[ASSISTANT]\nChecking the result.", "[ASSISTANT TOOL CALL]\nTool: calculator\nCall ID: call_1", `"expression": "24 + 18"`, "[TOOL RESULT]\nTool: calculator\nCall ID: call_1", `"answer": 42`, "[USER]\nnext prompt", large + "last line", "END OF CONVERSATION"} {
		at := strings.Index(string(data[previous:]), part)
		if at < 0 {
			t.Fatalf("missing expected section of length %d at offset %d", len(part), previous)
		}
		previous += at + len(part)
	}
	other, err := Export(t.Context(), meta, history)
	if err != nil || other == path {
		t.Fatalf("export should choose a new name: %v", err)
	}
}

func TestExportRedaction(t *testing.T) {
	history := []llm.Message{
		{Role: llm.RoleUser, Content: "unprefixed-provider-value\nAuthorization: Bearer bearer-value\nGROQ_API_KEY=unprefixed-env-value\nhttps://me:url-password@example.org\n-----BEGIN PRIVATE KEY-----\nprivate-material\n-----END PRIVATE KEY-----\n\x1b"},
		{Role: llm.RoleAssistant, Content: "ghp_githubsecret and a useful response", ToolCalls: []llm.ToolCall{
			{ID: "one", Name: "tool", Arguments: json.RawMessage(`{"outer":{"access\u005ftoken":{"arbitrary":"nested-secret"},"name":"Alex"},"password":"quoted \\"}`)},
			{ID: "two", Name: "tool", Arguments: json.RawMessage(`{"password":"malformed-secret`)},
		}},
		{Role: llm.RoleTool, ToolName: "tool", ToolCallID: "one", Content: `{"refresh_token":"rotation-secret","output":"output text"}`},
		{Role: llm.RoleTool, ToolName: "tool", ToolCallID: "two", Content: "Tool error: Authorization: Basic basic-secret"},
	}
	path, err := Export(t.Context(), Metadata{Workspace: t.TempDir()}, history, "unprefixed-provider-value")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"unprefixed-provider-value", "bearer-value", "unprefixed-env-value", "url-password", "private-material", "ghp_githubsecret", "nested-secret", "quoted", "malformed-secret", "rotation-secret", "basic-secret", "\x1b"} {
		if strings.Contains(string(data), secret) {
			t.Error("export retained a sensitive value or control character")
		}
	}
	for _, safe := range []string{"useful response", "Alex", "output text", "[REDACTED]", "Status: error", "malformed JSON omitted"} {
		if !strings.Contains(string(data), safe) {
			t.Errorf("export lost safe content %q", safe)
		}
	}
}

func TestExportFailures(t *testing.T) {
	workspace := t.TempDir()
	meta := Metadata{Workspace: workspace}
	history := []llm.Message{{Role: llm.RoleUser, Content: "hello"}}
	if _, err := Export(t.Context(), meta, nil); !errors.Is(err, ErrEmpty) {
		t.Fatalf("empty export: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Export(ctx, meta, history); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled export: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".boba")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("empty or cancelled export created a directory")
	}
	if _, err := Export(t.Context(), Metadata{}, history); err == nil {
		t.Fatal("export accepted a missing workspace")
	}
	if err := os.WriteFile(filepath.Join(workspace, ".boba"), []byte("existing file"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Export(t.Context(), meta, history); err == nil {
		t.Fatal("export succeeded with an unusable export location")
	}
}

func TestExportRejectsOutsideWorkspaceLink(t *testing.T) {
	workspace, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(workspace, ".boba")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := Export(t.Context(), Metadata{Workspace: workspace}, []llm.Message{{Role: llm.RoleUser, Content: "hello"}}); err == nil {
		t.Fatal("export followed a link outside the workspace")
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) > 0 {
		t.Fatal("outside workspace was changed")
	}
}
