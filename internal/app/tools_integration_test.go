package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"boba/internal/config"
	"boba/internal/llm"
)

func TestWorkspaceToolIntegration(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{".git/objects", ".git/refs/heads"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, contents := range map[string]string{"README.md": "project notes", ".git/HEAD": "ref: refs/heads/main\n", ".git/config": "[core]\nrepositoryformatversion=0\nbare=false\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []string{"calculator only", "workspace tools", "ordinary answer"} {
		t.Run(mode, func(t *testing.T) {
			cfg := config.Default()
			cfg.Integrations.GitHub.Enabled = false
			wantNames := []string{"calculator"}
			calls := []llm.ToolCall{{ID: "one", Name: "calculator", Arguments: json.RawMessage(`{"expression":"25+75"}`)}}
			wantResults := []string{"100"}
			if mode == "workspace tools" {
				if _, err := exec.LookPath("git"); err != nil {
					t.Skip("Git executable unavailable")
				}
				cfg.Workspace = config.Workspace{Root: root, Filesystem: config.Category{Enabled: true}, Git: config.Category{Enabled: true}}
				wantNames = append(wantNames, "file_info", "git_branches", "git_diff", "git_log", "git_status", "list_directory", "read_file", "search_files")
				calls = append(calls,
					llm.ToolCall{ID: "two", Name: "read_file", Arguments: json.RawMessage(`{"path":"README.md"}`)},
					llm.ToolCall{ID: "three", Name: "git_status", Arguments: json.RawMessage("{}")},
					llm.ToolCall{ID: "four", Name: "read_file", Arguments: json.RawMessage(`{"path":"../outside"}`)})
				wantResults = append(wantResults, "project notes", "?? README.md", "Tool error: tool execution failed")
			}
			application, err := New(cfg, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			requests := 0
			service, err := application.newWorkspaceRunService(fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
				requests++
				var names []string
				for _, definition := range req.Tools {
					names = append(names, definition.Name)
					if !json.Valid(definition.InputSchema) || definition.Description == "" {
						t.Errorf("invalid definition %+v", definition)
					}
				}
				if !slices.Equal(names, wantNames) {
					t.Fatalf("tools=%v; want %v", names, wantNames)
				}
				final := llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "Done"}}
				if mode == "ordinary answer" {
					return final, nil
				}
				if requests == 1 {
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}}, nil
				}
				if requests != 2 || len(req.Messages) != len(calls)+2 || !reflect.DeepEqual(req.Messages[1].ToolCalls, calls) {
					t.Fatalf("unexpected transcript %+v", req.Messages)
				}
				for i, result := range req.Messages[2:] {
					if result.Role != llm.RoleTool || result.ToolCallID != calls[i].ID || !strings.Contains(result.Content, wantResults[i]) {
						t.Errorf("result %d = %+v", i, result)
					}
				}
				return final, nil
			}), "fake-model", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := service.Run(context.Background(), "Inspect project")
			wantRequests := 2
			if mode == "ordinary answer" {
				wantRequests = 1
			}
			if err != nil || response.Message.Content != "Done" || requests != wantRequests {
				t.Fatalf("response=%+v requests=%d error=%v", response, requests, err)
			}
		})
	}
}

func TestApplicationRejectsInvalidWorkspace(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	volumeRoot := filepath.VolumeName(root) + string(filepath.Separator)
	for _, path := range []string{"", filepath.Join(root, "missing"), file, volumeRoot} {
		cfg := config.Default()
		cfg.Workspace = config.Workspace{Root: path, Filesystem: config.Category{Enabled: true}}
		if _, err := New(cfg, io.Discard); err == nil {
			t.Errorf("application accepted workspace %q", path)
		}
	}
}
