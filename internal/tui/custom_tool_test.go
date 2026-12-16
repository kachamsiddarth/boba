package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/app"
	"boba/internal/config"
	tea "charm.land/bubbletea/v2"
)

type waitingToolManager struct{ started chan struct{} }

func (w waitingToolManager) ManageTools(ctx context.Context, _ string, _ []string, _ io.Writer, _ func(string) (string, error)) error {
	close(w.started)
	<-ctx.Done()
	return ctx.Err()
}

type failingToolManager struct{}

func (failingToolManager) ManageTools(context.Context, string, []string, io.Writer, func(string) (string, error)) error {
	return errors.New("test failure")
}

func TestCustomToolScreenCancellationAndErrors(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	submit(m, "/custom-tool")
	pressCustom(m, tea.KeyDown)
	if m.customScreen.index != 1 {
		t.Fatal("navigation failed")
	}
	pressCustom(m, tea.KeyEscape)
	if m.customScreen != nil {
		t.Fatal("escape did not close screen")
	}
	m.openCustomTools()
	waiter := waitingToolManager{started: make(chan struct{})}
	m.toolManager = waiter
	cmd := m.runCustomAction("test", []string{"example"}, nil, "")
	if cmd == nil || m.customScreen.stage != "running" {
		t.Fatal("operation did not start asynchronously")
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case <-waiter.started:
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not start")
	}
	pressCustom(m, tea.KeyEscape)
	select {
	case event := <-done:
		m.Update(event)
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not cancel")
	}
	if m.customScreen.stage != "menu" {
		t.Fatal("stale canceled result changed screen")
	}
	m.toolManager = failingToolManager{}
	cmd = m.runCustomAction("test", []string{"example"}, nil, "")
	m.Update(cmd())
	if !m.customScreen.failed || !strings.Contains(m.customScreen.output, "test failure") {
		t.Fatal("failure was not displayed")
	}
	pressCustom(m, tea.KeyEscape)
	submit(m, "/help")
	if m.customScreen != nil || !strings.Contains(m.entries[len(m.entries)-1].text, "/custom-tool") {
		t.Fatal("existing help command failed")
	}
}

func pressCustom(m *model, key rune) tea.Cmd {
	return m.key(tea.KeyPressMsg{Code: key})
}

func chooseCustom(t *testing.T, m *model, index int) tea.Cmd {
	t.Helper()
	for range index {
		pressCustom(m, tea.KeyDown)
	}
	return pressCustom(m, tea.KeyEnter)
}

func customAnswer(m *model, value string) tea.Cmd {
	m.key(tea.KeyPressMsg{Text: value})
	return pressCustom(m, tea.KeyEnter)
}

func completeCustom(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatalf("expected asynchronous command, screen=%+v", m.customScreen)
	}
	m.Update(cmd())
	if m.customScreen == nil || m.customScreen.failed {
		t.Fatalf("operation failed: %+v", m.customScreen)
	}
}

// Exercise the screen with a generated project, a real SDK executable and the
// actual agent/executor. Only the model endpoint is simulated.
func TestCustomToolScreenRealExecutable(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a standalone SDK executable")
	}
	root := t.TempDir()
	for _, key := range []string{"APPDATA", "XDG_CONFIG_HOME", "HOME"} {
		t.Setenv(key, root)
	}
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct{ Role, Content string }
			Tools    []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		found := false
		for _, tool := range request.Tools {
			if tool.Function.Name == "custom_inspector__file_inspector" {
				found = true
			}
		}
		if !found {
			t.Error("custom tool not advertised")
			w.WriteHeader(400)
			return
		}
		switch requests.Add(1) {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call1","type":"function","function":{"name":"custom_inspector__file_inspector","arguments":"{\"query\":\"hello\"}"}}]}}]}`)
		case 2:
			if len(request.Messages) != 3 || !strings.Contains(request.Messages[2].Content, "inspected hello") {
				t.Errorf("bad tool result: %+v", request.Messages)
			}
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"Inspection complete"}}]}`)
		default:
			t.Error("unexpected provider request")
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	application, err := app.New(config.Default(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	approval := NewApproval(30 * time.Second)
	service, err := application.BuildRunService(&config.LLM{Provider: "openai-compatible", BaseURL: server.URL, Model: "fake", APIKeyEnv: "TEST_KEY", Timeout: "10s"}, func(string) string { return "test" }, server.Client(), approval)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	m := newModel(t.Context(), service, Settings{}, approval, nil)
	m.toolManager = application
	submit(m, "/custom-tool")
	if m.customScreen == nil || !strings.Contains(m.View().Content, "CUSTOM TOOL MANAGER") {
		t.Fatal("screen did not open")
	}
	chooseCustom(t, m, 0)
	customAnswer(m, "file-inspector")
	project := filepath.Join(root, "file-inspector")
	customAnswer(m, project)
	completeCustom(t, m, pressCustom(m, tea.KeyEnter))
	if !strings.Contains(m.customScreen.output, project) {
		t.Fatal("missing project location")
	}

	// Simulate the developer editing the generated handler and using a local
	// SDK checkout before the public module has been released.
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mod := "module example.com/file-inspector\n\ngo 1.27.3\n\nrequire (\n github.com/boba-ai/boba/toolsdk v0.1.0\n golang.org/x/sys v0.51.0\n golang.org/x/sync v0.24.0\n)\n\nreplace github.com/boba-ai/boba/toolsdk => " + strconv.Quote(filepath.ToSlash(filepath.Join(repo, "toolsdk"))) + "\n"
	handler := `package tools
import "context"
type Input struct { Query string ` + "`json:\"query\"`" + ` }
type Output struct { Result string ` + "`json:\"result\"`" + ` }
func Example(ctx context.Context, in Input) (Output, error) {
	return Output{Result:"inspected "+in.Query}, ctx.Err()
}
`
	sum, err := os.ReadFile(filepath.Join(repo, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"go.mod": []byte(mod), "go.sum": sum, "tools/example.go": []byte(handler)} {
		if err := os.WriteFile(filepath.Join(project, filepath.FromSlash(name)), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	pressCustom(m, tea.KeyEnter)
	completeCustom(t, m, chooseCustom(t, m, 1))
	if m.customScreen.stage != "select" {
		t.Fatal("missing project selection")
	}
	completeCustom(t, m, pressCustom(m, tea.KeyEnter))
	exe := filepath.Join(project, "file-inspector")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if _, err := os.Stat(exe); err != nil || !strings.Contains(m.customScreen.output, exe) {
		t.Fatalf("build output: %v %+v", err, m.customScreen)
	}
	pressCustom(m, tea.KeyEnter)
	completeCustom(t, m, chooseCustom(t, m, 2))
	pressCustom(m, tea.KeyEnter)
	completeCustom(t, m, customAnswer(m, "inspector"))
	for _, index := range []int{3, 4, 5} {
		pressCustom(m, tea.KeyEnter)
		completeCustom(t, m, chooseCustom(t, m, index))
		if index != 5 {
			completeCustom(t, m, pressCustom(m, tea.KeyEnter))
		}
	}
	pressCustom(m, tea.KeyEscape)
	submit(m, "Inspect hello")
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for m.cancelTurn != nil {
		select {
		case event := <-approval.events:
			m.Update(event)
			if _, ok := event.(approvalPrompt); ok {
				m.key(tea.KeyPressMsg{Text: "y"})
			}
		case <-deadline.C:
			t.Fatal("agent turn timed out")
		}
	}
	if requests.Load() != 2 || len(m.history) != 4 || m.history[3].Content != "Inspection complete" {
		t.Fatalf("requests=%d history=%+v", requests.Load(), m.history)
	}
	submit(m, "/custom-tool")
	completeCustom(t, m, chooseCustom(t, m, 6))
	pressCustom(m, tea.KeyEnter)
	if m.customScreen.stage != "confirm" {
		t.Fatal("removal did not ask for confirmation")
	}
	m.key(tea.KeyPressMsg{Text: "n"})
	servers, err := application.CustomToolServers()
	if err != nil || len(servers) != 1 {
		t.Fatal("cancel removed server")
	}
	completeCustom(t, m, chooseCustom(t, m, 6))
	pressCustom(m, tea.KeyEnter)
	completeCustom(t, m, m.key(tea.KeyPressMsg{Text: "y"}))
	servers, err = application.CustomToolServers()
	if err != nil || len(servers) != 0 {
		t.Fatal("confirmed removal failed")
	}
	for _, tool := range service.ToolDefinitions() {
		if strings.HasPrefix(tool.Name, "custom_inspector__") {
			t.Fatal("removed tool remains available")
		}
	}
}
