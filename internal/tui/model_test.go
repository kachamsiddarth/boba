package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/app"
	"boba/internal/config"
	"boba/internal/permissions"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestConversationUsesApplicationRuntime(t *testing.T) {
	for _, approve := range []bool{true, false} {
		t.Run(fmt.Sprintf("approve=%t", approve), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var req struct {
					Messages []struct{ Role, Content string }
					Tools    []struct{ Function struct{ Name string } }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if len(req.Tools) != 1 || req.Tools[0].Function.Name != "calculator" {
					t.Error("runtime did not advertise its calculator")
				}
				switch requests.Add(1) {
				case 1:
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call1","type":"function","function":{"name":"calculator","arguments":"{\"expression\":\"25+75\"}"}}]}}]}`)
				case 2:
					want := "100"
					if !approve {
						want = "tool approval was not granted"
					}
					if len(req.Messages) != 3 || req.Messages[2].Role != "tool" || !strings.Contains(req.Messages[2].Content, want) {
						t.Error("provider did not receive the expected executor result")
					}
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"First answer"}}]}`)
				case 3:
					if len(req.Messages) != 5 || req.Messages[0].Content != "Calculate 25 + 75" ||
						req.Messages[3].Content != "First answer" || req.Messages[4].Content != "Follow up" {
						t.Error("the second turn did not receive the completed conversation")
					}
					fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"Second answer"}}]}`)
				default:
					t.Error("unexpected provider request")
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			cfg := config.Default()
			cfg.LLM = &config.LLM{Provider: "openai-compatible", BaseURL: server.URL, Model: "test-model", APIKeyEnv: "BOBA_TEST_KEY", Timeout: "5s"}
			cfg.Integrations.GitHub.Enabled = false
			cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{"calculator": permissions.RequireApproval}}
			application, err := app.New(cfg, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			approval := NewApproval(time.Second * 5)
			service, err := application.BuildRunService(cfg.LLM, func(string) string { return "mock-key" }, server.Client(), approval)
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			m := newModel(ctx, service, Settings{Model: "test-model"}, approval, nil)
			defer func() { cancel(); m.worker.Wait() }()
			m.slash("/tools")
			if !strings.Contains(m.View(), "calculator") {
				t.Fatal("registered tool absent from /tools")
			}
			submit(m, "Calculate 25 + 75")
			m.Update(nextEvent(t, m))
			if !strings.Contains(m.View(), "Tool requested: calculator") {
				t.Fatal("missing progress")
			}
			m.Update(nextEvent(t, m))
			if !strings.Contains(m.View(), `Expression: "25+75"`) {
				t.Fatal("missing trusted preview")
			}
			m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y"), Paste: true})
			if m.pending == nil {
				t.Fatal("pasted text approved a tool")
			}
			answer := "n"
			if approve {
				answer = "y"
			}
			m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(answer)})
			m.Update(nextEvent(t, m))
			resultLabel := "Tool result"
			if !approve {
				resultLabel = "Tool error"
			}
			if !strings.Contains(ansi.Strip(m.View()), "First answer") || !strings.Contains(m.View(), resultLabel) {
				t.Fatalf("missing tool result or assistant response in %q", m.View())
			}
			submit(m, "Follow up")
			m.Update(nextEvent(t, m))
			if !strings.Contains(ansi.Strip(m.View()), "Second answer") || requests.Load() != 3 {
				t.Fatal("follow-up failed")
			}
			m.slash("/clear")
			if len(m.history) != 0 || len(m.entries) != 0 {
				t.Fatal("/clear kept the conversation")
			}
		})
	}
}

func nextEvent(t *testing.T, m *model) tea.Msg {
	t.Helper()
	if event := m.waitEvent()(); event != nil {
		return event
	}
	t.Fatal("timed out waiting for TUI event")
	return nil
}

func submit(m *model, value string) {
	m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(value)})
	m.key(tea.KeyMsg{Type: tea.KeyEnter})
}

func TestSlashCommandsAndResize(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{Model: "local-model", Provider: "test-provider", Workspace: "project"}, NewApproval(time.Second), nil)
	for command, want := range map[string]string{
		"/help": "/exit", "/model": "local-model", "/tools": "Runtime unavailable",
		"/status": "test-provider", "/config": "Context window enabled", "/workspace": "project",
		"/typo": "Unknown slash command",
	} {
		m.slash(command)
		if last := m.entries[len(m.entries)-1]; !strings.Contains(last.text, want) {
			t.Errorf("%s produced %q", command, last.text)
		}
	}
	m.Update(tea.WindowSizeMsg{Width: 25, Height: 6})
	m.add("Boba", strings.Repeat("界", 50)+"\x1b[2J")
	rendered := m.View()
	if lipgloss.Width(rendered) > 25 || lipgloss.Height(rendered) > 6 || strings.Contains(rendered, "\x1b[2J") {
		t.Fatal("invalid terminal rendering")
	}
	if command := m.slash("/exit"); command == nil {
		t.Fatal("/exit did not quit")
	}
}

func TestApprovalFailsClosedWhenPreviewDoesNotFit(t *testing.T) {
	approval := NewApproval(time.Second)
	m := newModel(t.Context(), nil, Settings{}, approval, nil)
	m.Update(tea.WindowSizeMsg{Width: 20, Height: 6})
	result := make(chan permissions.Outcome, 1)
	go func() {
		got, _ := approval.RequestApproval(t.Context(), permissions.ApprovalRequest{
			Tool: "calculator", Preview: permissions.Preview{Operation: "Evaluate arithmetic"},
		})
		result <- got
	}()
	m.Update(nextEvent(t, m))
	m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if got := <-result; got != permissions.Rejected {
		t.Fatal("undersized preview allowed approval")
	}
}

func TestCancelPendingApproval(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	approval := NewApproval(time.Second)
	m := newModel(ctx, nil, Settings{}, approval, nil)
	m.cancelTurn = cancel
	result := make(chan permissions.Outcome, 1)
	go func() {
		got, _ := approval.RequestApproval(ctx, permissions.ApprovalRequest{Tool: "calculator"})
		result <- got
	}()
	m.Update(nextEvent(t, m))
	m.key(tea.KeyMsg{Type: tea.KeyCtrlC})
	m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if got := <-result; got != permissions.Unavailable {
		t.Fatal("canceled approval remained usable")
	}
}
