package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"boba/internal/app"
	"boba/internal/llm"
	"boba/internal/radar/events"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestPromptRecallPreservesMultilineDraftAndCursor(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.rememberPrompt("older\n  body")
	m.rememberPrompt("latest")
	m.insert("draft\nmore")
	m.cursor = 3
	for _, step := range []struct {
		code rune
		want string
	}{
		{tea.KeyUp, "latest"},
		{tea.KeyUp, "older\n  body"},
		{tea.KeyDown, "latest"},
		{tea.KeyDown, "draft\nmore"},
	} {
		if step.code == tea.KeyDown && string(m.input) == "older\n  body" {
			m.cursor = len(m.input)
		}
		m.Update(tea.KeyPressMsg{Code: step.code})
		if string(m.input) != step.want || len(m.entries) != 0 || m.cancelTurn != nil {
			t.Fatalf("history navigation changed the turn or draft: %q", m.input)
		}
	}
	if m.cursor != 3 {
		t.Fatal("draft cursor was not restored")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	if string(m.input) != "dra\nft\nmore" {
		t.Fatalf("Shift+Enter did not insert a newline: %q", m.input)
	}
}

func TestWrappedEditorUsesHistoryOnlyAtVisualBoundaries(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.Update(tea.WindowSizeMsg{Width: 18, Height: 14})
	m.rememberPrompt("previous")
	m.rememberPrompt("previous")
	if len(m.recall.prompts) != 1 {
		t.Fatal("consecutive inputs duplicated history")
	}
	draft := strings.Repeat("wide ", 8)
	m.insert(draft)
	_, row := m.inputLayout()
	for row > 0 {
		m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
		_, next := m.inputLayout()
		if string(m.input) != draft || next != row-1 {
			t.Fatal("Up recalled history before reaching the first visual line")
		}
		row = next
	}
	caret := m.cursor
	m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if string(m.input) != "previous" {
		t.Fatal("Up on the first visual line did not recall history")
	}
	m.Update(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
	if string(m.input) != draft || m.cursor != caret {
		t.Fatal("Ctrl+N failed to restore the draft and caret")
	}
	m.Update(tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	if string(m.input) != "previous" {
		t.Fatal("Ctrl+P did not bypass visual navigation")
	}
}

func TestPageKeysScrollTranscriptWithAnUnsentDraft(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 12})
	for i := 0; i < 20; i++ {
		m.add("You", "Keep this earlier message")
	}
	m.rememberPrompt("previous prompt")
	m.insert("unsent draft")
	m.cursor = 3
	before := m.conversation.top
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	if m.conversation.top >= before {
		t.Fatal("Page Up did not scroll the transcript")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if !m.conversation.atBottom() || string(m.input) != "unsent draft" || m.cursor != 3 || m.recall.back != 0 {
		t.Fatal("Page Down did not return to the latest output with the original draft")
	}
}

func TestReversePromptSearchSelectsWithoutSubmitting(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.rememberPrompt("test the old module")
	m.rememberPrompt("test the new module")
	m.insert("my draft")
	m.cursor = 2
	search := tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl}
	m.Update(search)
	m.Update(tea.PasteMsg{Content: "modu"})
	if !strings.Contains(m.View().Content, "test the new module") {
		t.Fatal("search did not display the newest match")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if string(m.input) != "my draft" || m.cursor != 2 {
		t.Fatal("search cancellation changed the draft")
	}
	m.Update(search)
	m.Update(tea.KeyPressMsg{Text: "module"})
	m.Update(search)
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.promptSearch != nil || string(m.input) != "test the old module" || len(m.entries) != 0 {
		t.Fatal("search failed to recall the match without running it")
	}
}

func TestBubbleLoadingFollowsCompletionFailureAndCancellation(t *testing.T) {
	for _, stage := range []string{"completed", "failed", "canceled"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m := newModel(ctx, nil, Settings{}, NewApproval(time.Second), nil)
			m.cancelTurn, m.activity = cancel, "Waiting for provider"
			_, cmd := m.Update(toolStarted("run_tests"))
			old := bubbleTick(m.animation.seq)
			if cmd == nil || m.animation.stop == nil || !strings.Contains(m.View().Content, "◌ Tool requested") {
				t.Fatal("active tool did not start the bubble animation")
			}
			m.Update(old)
			if m.animation.frame != 1 || m.animation.seq == uint64(old) {
				t.Fatal("valid tick did not animate or schedule the next tick")
			}
			switch stage {
			case "completed":
				m.Update(turnDone{response: llm.Response{Message: llm.Message{Content: "Done."}}})
			case "failed":
				m.Update(turnDone{err: errors.New("fixture failure")})
			case "canceled":
				m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
				if ctx.Err() == nil {
					t.Fatal("cancel control was not delivered")
				}
			}
			_, next := m.Update(old)
			if m.animation.stop != nil || m.animation.frame != 0 || next != nil {
				t.Fatal("animation outlived the operation")
			}
		})
	}
}

func TestPendingBubbleTickIsCanceledWhenLoadingStops(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.capsuleBusy = true
	_, tick := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if tick == nil {
		t.Fatal("busy view did not schedule a tick")
	}
	m.Update(capsuleDone{})
	if event := tick(); event != nil || m.animation.stop != nil {
		t.Fatalf("stopped animation produced a message: %v", event)
	}
}

func TestProviderThinkingAnimatesBeforeFirstToolAndOffersASCIIFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := &tuiWaitingRuntime{done: make(chan struct{})}
	m := newModel(ctx, r, Settings{ASCII: true}, NewApproval(time.Second), nil)
	defer m.worker.Wait()
	defer cancel()
	m.Update(tea.KeyPressMsg{Text: "Explain this project"})
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	view := ansi.Strip(m.View().Content)
	if cmd == nil || m.animation.stop == nil || !strings.Contains(view, "o Boba is thinking") ||
		!strings.Contains(view, "\\ooo/") || !strings.Contains(view, "YOUR LLM. YOUR TOOLS. YOUR RUNTIME.") {
		t.Fatal("thinking status or ASCII logo was absent before any tool call")
	}
	m.Update(bubbleTick(m.animation.seq))
	if !strings.Contains(ansi.Strip(m.View().Content), "O Boba is thinking") {
		t.Fatal("thinking glyph did not change")
	}
	close(r.done)
	radarEvent(t, m)
	if strings.Contains(m.View().Content, "is thinking") || m.animation.stop != nil {
		t.Fatal("thinking outlived the provider response")
	}
}

type tuiWaitingRuntime struct {
	tuiContinuationRuntime
	done chan struct{}
}

func (r *tuiWaitingRuntime) Continue(ctx context.Context, _ []llm.Message, _ string) (llm.Response, []llm.Message, error) {
	select {
	case <-ctx.Done():
		return llm.Response{}, nil, ctx.Err()
	case <-r.done:
		return llm.Response{Message: llm.Message{Content: "Done."}}, nil, nil
	}
}

func TestMidnightRosePaintsUniformRowsAfterNestedStyleResets(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.add("You", "Keep the transcript")
	m.add("Boba", "# Result\n\nInline `code`.\n\n```go\nfmt.Println(42)\n```")
	for _, size := range []tea.WindowSizeMsg{{Width: 100, Height: 25}, {Width: 40, Height: 12}, {Width: 10, Height: 4}} {
		m.Update(size)
		view := m.View()
		if !view.AltScreen || view.BackgroundColor != lipgloss.Color(backgroundColor) {
			t.Fatal("the alternate screen did not declare the Midnight Rose background")
		}
		lines := strings.Split(view.Content, "\n")
		if len(lines) != size.Height {
			t.Fatalf("frame height: got %d, want %d", len(lines), size.Height)
		}
		for _, row := range lines {
			if lipgloss.Width(row) != size.Width || !strings.HasPrefix(row, frameText+frameBG) {
				t.Fatalf("frame did not paint a full row at width %d", size.Width)
			}
		}
	}
	row := m.paint("a\x1b[0mb")
	if !strings.Contains(row, "\x1b[0m"+frameText+frameBG+"b") {
		t.Fatal("an embedded style reset exposed the terminal's default background")
	}
}

func TestMidnightRoseToolOutputIsBoundedAndRedacted(t *testing.T) {
	m := newModel(t.Context(), nil, Settings{ExportProviderCredential: "fixture-provider-secret"}, NewApproval(time.Second), nil)
	m.toolCommand = "go test ./calc"
	for _, message := range []llm.Message{
		{ToolName: "run_tests", Content: `{"status":"passed","exit_code":0,"stdout":"fixture-provider-secret"}`},
		{ToolName: "run_tests", Content: `{"status":"failed","exit_code":1,"path":"calc","stderr":"fixture-provider-secret ` + strings.Repeat("x", 4000) + `"}`},
		{ToolName: "run_tests", Content: `{"status":"canceled"}`},
		{ToolName: "write_file", Content: "Tool error: approval was not granted"},
	} {
		m.addToolResult(message)
	}
	body := ansi.Strip(strings.Join(m.conversation.rows, "\n"))
	for _, want := range []string{"Tests passed · exit 0", "Tests failed · exit 1", "Path     calc", "Canceled",
		"approval was not granted", "Target   ./calc", "─ stdout ─", "─ stderr ─", "[REDACTED]", "[display shortened]"} {
		if !strings.Contains(body, want) {
			t.Errorf("tool rendering omitted %q", want)
		}
	}
	if strings.Contains(body, "fixture-provider-secret") || strings.Contains(body, strings.Repeat("x", 801)) {
		t.Fatal("tool rendering exceeded its preview or emitted a credential")
	}
}

func TestCapsuleDetailKeepsFullEvidenceAcrossResize(t *testing.T) {
	id := strings.Repeat("ABC123", 10)
	path := "workspace/" + strings.Repeat("long-directory/", 10) + "go.exe"
	exitCode := 1
	detail := &app.CapsuleDetails{
		CapsuleSummary: events.CapsuleSummary{
			Capsule:                events.Capsule{ID: id, Title: "Go test failed", Status: events.CapsuleOpen},
			RecoveryCandidateCount: 2,
		},
		Original: app.CapsuleExecutionView{
			CapsuleExecution: events.CapsuleExecution{Executable: path, Arguments: []string{"test", "./calc/..."}, ExitCode: &exitCode},
			Role:             "original failure",
			Agent:            &events.AgentExecution{RunID: "run-fixture", Tool: "run_tests"},
		},
	}
	m := newModel(t.Context(), nil, Settings{}, NewApproval(time.Second), nil)
	m.finishCapsule(capsuleDone{request: app.CapsuleRequest{Action: "detail"}, response: app.CapsuleResponse{Details: detail}})
	m.Update(tea.WindowSizeMsg{Width: 24, Height: 11})
	for _, row := range m.conversation.rows {
		if lipgloss.Width(row) > 24 {
			t.Fatal("capsule detail overflowed the viewport")
		}
	}
	for _, want := range []string{id, path, "Original failure", "Arguments (ordered)", "./calc/...", "exit 1", "Candidates  2", "run-fixture"} {
		if !strings.Contains(m.entries[0].text, want) {
			t.Errorf("capsule evidence omitted %q", want)
		}
	}
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 60})
	if !strings.Contains(m.View().Content, id) {
		t.Fatal("full capsule ID was absent after widening the terminal")
	}
}
