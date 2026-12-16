package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"boba/internal/config"
	"boba/internal/customtools"
	"boba/internal/llm"
	"boba/internal/permissions"
)

type customApproval struct{ calls int }

func (a *customApproval) RequestApproval(_ context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
	a.calls++
	if req.Tool != "custom_inspector__inspect_repository" || len(req.Preview.Details) != 1 {
		return permissions.Rejected, nil
	}
	return permissions.Approved, nil
}

// Build and run the real standalone example over MCP, using a local module
// replacement only in the test's temporary copy of the unpublished SDK.
func TestCustomInspectorThroughAgent(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an example executable")
	}
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(repo, "examples", "file-inspector"))); err != nil {
		t.Fatal(err)
	}
	sdkPath := filepath.ToSlash(filepath.Join(repo, "toolsdk"))
	mod := "module github.com/boba-ai/file-inspector\n\ngo 1.27.3\n\nrequire (\n github.com/boba-ai/boba/toolsdk v0.1.0\n golang.org/x/sys v0.51.0\n golang.org/x/sync v0.24.0\n)\n\nreplace github.com/boba-ai/boba/toolsdk => " + strconv.Quote(sdkPath) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0600); err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(repo, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0600); err != nil {
		t.Fatal(err)
	}
	tests := exec.Command("go", "test", "-mod=mod", "./...")
	tests.Dir = dir
	if output, err := tests.CombinedOutput(); err != nil {
		t.Fatalf("example tests: %v\n%s", err, output)
	}
	if err := customtools.Build(context.Background(), dir, io.Discard); err != nil {
		t.Fatalf("build example: %v", err)
	}
	vet := exec.Command("go", "vet", "./...")
	vet.Dir = dir
	if output, err := vet.CombinedOutput(); err != nil {
		t.Fatalf("example vet: %v\n%s", err, output)
	}
	exe := filepath.Join(dir, "file-inspector")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	store := customtools.Store{Path: filepath.Join(t.TempDir(), "servers.json")}
	entry := customtools.ServerConfig{Command: exe, Timeout: "10s"}
	if err := store.Update("inspector", &entry); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"test", "inspect"} {
		var output bytes.Buffer
		if err := customtools.Manage(context.Background(), store, nil, action, []string{"inspector"}, &output, nil); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if action == "test" && !strings.Contains(output.String(), "4 tools") ||
			action == "inspect" && !strings.Contains(output.String(), "custom_inspector__inspect_repository") {
			t.Fatalf("%s: %s", action, &output)
		}
	}
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "go.mod"), []byte("module example"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	application, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	application.customStore = store
	args, _ := json.Marshal(map[string]string{"workspace": workspace})
	requests := 0
	provider := fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		requests++
		if requests == 1 {
			count := 0
			for _, d := range req.Tools {
				if strings.HasPrefix(d.Name, "custom_inspector__") {
					count++
				}
			}
			if count != 4 {
				t.Fatalf("discovered %d tools", count)
			}
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
				ID: "call_1", Name: "custom_inspector__inspect_repository", Arguments: args,
			}}}}, nil
		}
		if len(req.Messages) != 3 || req.Messages[2].ToolCallID != "call_1" ||
			!strings.Contains(req.Messages[2].Content, "go.mod") {
			t.Fatalf("unexpected result: %+v", req.Messages)
		}
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "Found Go"}}, nil
	})
	approval := &customApproval{}
	service, err := application.newWorkspaceRunService(provider, "fake", approval)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	response, err := service.Run(ctx, "Inspect this repository")
	if err != nil || response.Message.Content != "Found Go" || requests != 2 || approval.calls != 1 {
		t.Fatalf("response=%+v requests=%d approvals=%d error=%v", response, requests, approval.calls, err)
	}
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{
		"custom_inspector__inspect_repository": permissions.Deny,
	}}
	denied, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	denied.customStore = store
	deniedRequests := 0
	deniedProvider := fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		deniedRequests++
		for _, d := range req.Tools {
			if d.Name == "custom_inspector__inspect_repository" {
				t.Fatal("denied tool advertised")
			}
		}
		if deniedRequests == 1 {
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
				ID: "denied", Name: "custom_inspector__inspect_repository", Arguments: args,
			}}}}, nil
		}
		if len(req.Messages) != 3 || !strings.Contains(req.Messages[2].Content, "permission policy denies") {
			t.Fatalf("expected executor denial: %+v", req.Messages)
		}
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "Denied"}}, nil
	})
	deniedService, err := denied.newWorkspaceRunService(deniedProvider, "fake", approval)
	if err != nil {
		t.Fatal(err)
	}
	defer deniedService.Close()
	if _, err := deniedService.Run(ctx, "Try denied tool"); err != nil || approval.calls != 1 || deniedRequests != 2 {
		t.Fatalf("denied requests=%d approvals=%d error=%v", deniedRequests, approval.calls, err)
	}
}
