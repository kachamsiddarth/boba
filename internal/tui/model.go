// Package tui presents the application run service in an interactive terminal.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"

	"boba/internal/app"
	"boba/internal/llm"
	"boba/internal/permissions"

	tea "github.com/charmbracelet/bubbletea"
)

const (
	maxInput          = 4096
	maxTurns          = 100
	maxDisplayEntries = 4096
)

type Settings struct {
	Model, Provider, Workspace, Timeout, LogLevel string
	ContextEnabled                                bool
}

type Runtime interface {
	Continue(context.Context, []llm.Message, string) (llm.Response, []llm.Message, error)
	ToolDefinitions() []llm.ToolDefinition
}

// Approval prompts for the trusted preview produced by the tool executor.
type Approval struct {
	timeout time.Duration
	events  chan tea.Msg
}

func NewApproval(timeout time.Duration) *Approval {
	return &Approval{timeout: timeout, events: make(chan tea.Msg, 32)}
}

type approvalPrompt struct {
	ctx     context.Context
	request permissions.ApprovalRequest
	reply   chan permissions.Outcome
}

func (a *Approval) RequestApproval(ctx context.Context, req permissions.ApprovalRequest) (permissions.Outcome, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	prompt := approvalPrompt{ctx: ctx, request: req, reply: make(chan permissions.Outcome, 1)}
	select {
	case a.events <- prompt:
	case <-ctx.Done():
		return permissions.Unavailable, ctx.Err()
	}
	select {
	case decision := <-prompt.reply:
		if err := ctx.Err(); err != nil {
			return permissions.Unavailable, err
		}
		return decision, nil
	case <-ctx.Done():
		return permissions.Unavailable, ctx.Err()
	}
}

type toolStarted string
type turnDone struct {
	response llm.Response
	turn     []llm.Message
	err      error
}

type entry struct{ label, text string }

type model struct {
	ctx             context.Context
	runtime         Runtime
	settings        Settings
	approval        *Approval
	worker          sync.WaitGroup
	cancelTurn      context.CancelFunc
	pending         *approvalPrompt
	startupErr      error
	history         []llm.Message
	entries         []entry
	input           []rune
	cursor, turns   int
	width, height   int
	activity        string
	conversation    viewport
	browsing        bool
	hideSuggestions bool
	submitted       string
}

func newModel(ctx context.Context, runtime Runtime, settings Settings, approval *Approval, startupErr error) *model {
	m := &model{ctx: ctx, runtime: runtime, settings: settings, approval: approval, startupErr: startupErr, width: 80, height: 24}
	m.reflow()
	if startupErr != nil {
		m.add("Warning", startupErr.Error())
	}
	return m
}

func Run(ctx context.Context, in io.Reader, out io.Writer, runtime Runtime, settings Settings, approval *Approval, startupErr error) error {
	ctx, cancel := context.WithCancel(ctx)
	m := newModel(ctx, runtime, settings, approval, startupErr)
	program := tea.NewProgram(m, tea.WithContext(ctx), tea.WithInput(in), tea.WithOutput(out), tea.WithAltScreen())
	_, err := program.Run()
	interrupted := ctx.Err() != nil
	cancel()
	m.worker.Wait()
	if errors.Is(err, tea.ErrProgramKilled) && interrupted {
		return nil
	}
	return err
}

func (m *model) waitEvent() tea.Cmd {
	return func() tea.Msg {
		select {
		case event := <-m.approval.events:
			return event
		case <-m.ctx.Done():
			return nil
		}
	}
}

func (m *model) Init() tea.Cmd { return m.waitEvent() }

func (m *model) add(label, value string) {
	value = cleanText(value)
	if runes := []rune(value); len(runes) > 8192 {
		value = string(runes[:8192]) + "… [display shortened]"
	}
	item := entry{label, value}
	m.entries = append(m.entries, item)
	atBottom := m.conversation.atBottom()
	if len(m.entries) > maxDisplayEntries {
		m.entries = m.entries[len(m.entries)-maxDisplayEntries:]
		m.conversation.dropFirst()
	}
	m.conversation.append(item)
	m.conversation.adjust(m.conversationHeight(), atBottom)
}

func cleanText(value string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t':
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029':
			return '�'
		default:
			return r
		}
	}, value)
}

func (m *model) start(message string) {
	m.submitted = string(m.input)
	m.input, m.cursor = nil, 0
	m.add("You", message)
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancelTurn, m.activity = cancel, "Waiting for model"
	history := m.history
	m.worker.Go(func() {
		defer cancel()
		ctx := app.WithToolObserver(ctx, func(name string) {
			select {
			case m.approval.events <- toolStarted(name):
			case <-ctx.Done():
			}
		})
		response, turn, err := m.runtime.Continue(ctx, history, message)
		select {
		case m.approval.events <- turnDone{response, turn, err}:
		case <-m.ctx.Done():
		}
	})
}

func (m *model) Update(event tea.Msg) (tea.Model, tea.Cmd) {
	switch event := event.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = event.Width, event.Height
		m.reflow()
	case tea.KeyMsg:
		return m, m.key(event)
	case approvalPrompt:
		if event.ctx.Err() == nil {
			m.pending = &event
		}
		return m, m.waitEvent()
	case toolStarted:
		m.pending = nil
		m.activity = "Tool requested: " + cleanText(string(event))
		m.add("Tool", m.activity)
		return m, m.waitEvent()
	case turnDone:
		m.cancelTurn, m.pending, m.activity = nil, nil, ""
		if event.err != nil {
			if len(m.input) == 0 {
				m.input = []rune(m.submitted)
				m.cursor = len(m.input)
			}
			m.add("Error", event.err.Error())
		} else {
			m.history = append(m.history, event.turn...)
			m.turns++
			for _, message := range event.turn {
				if message.Role == llm.RoleTool {
					if strings.HasPrefix(message.Content, "Tool error: ") {
						m.add("Tool error", message.ToolName+": "+strings.TrimPrefix(message.Content, "Tool error: "))
					} else {
						m.add("Tool result", message.ToolName+": "+message.Content)
					}
				}
			}
			m.add("Boba", event.response.Message.Content)
		}
		m.submitted = ""
		return m, m.waitEvent()
	}
	return m, nil
}

func (m *model) key(key tea.KeyMsg) (cmd tea.Cmd) {
	wasAtBottom := m.conversation.atBottom()
	priorHeight := m.conversation.height
	defer func() {
		height := m.conversationHeight()
		m.conversation.adjust(height, wasAtBottom && height != priorHeight)
	}()
	if key.Type == tea.KeyCtrlC {
		if m.cancelTurn == nil {
			return tea.Quit
		}
		m.cancelTurn()
		m.pending, m.activity = nil, "Canceling"
		return nil
	}
	if m.pending != nil {
		prompt := m.pending
		if prompt.ctx.Err() != nil {
			m.pending = nil
			return nil
		}
		if !key.Paste && (key.Type == tea.KeyEsc || key.String() == "n" || key.String() == "y") {
			decision := permissions.Rejected
			if key.String() == "y" && m.approvalFits() {
				decision = permissions.Approved
			}
			prompt.reply <- decision
			m.pending = nil
		}
		return nil
	}
	switch key.Type {
	case tea.KeyPgUp:
		m.conversation.move(-m.conversation.height)
	case tea.KeyPgDown:
		m.conversation.move(m.conversation.height)
	case tea.KeyCtrlL:
		return tea.ClearScreen
	case tea.KeyTab:
		if suggestions := m.suggestions(); len(suggestions) == 1 && suggestions[0] != string(m.input) {
			m.input = []rune(suggestions[0])
			m.cursor = len(m.input)
		} else {
			m.browsing = !m.browsing
		}
	case tea.KeyEscape:
		m.hideSuggestions = true
		m.browsing = false
	case tea.KeyUp, tea.KeyDown:
		delta := -1
		if key.Type == tea.KeyDown {
			delta = 1
		}
		if m.browsing {
			m.conversation.move(delta)
		} else {
			m.moveInputLine(delta)
		}
	case tea.KeyCtrlJ:
		if !m.browsing {
			m.insert("\n")
			m.conversation.adjust(m.conversationHeight(), wasAtBottom)
		}
	case tea.KeyEnter:
		if m.browsing {
			m.browsing = false
			break
		}
		if key.Alt {
			m.insert("\n")
			m.conversation.adjust(m.conversationHeight(), wasAtBottom)
			break
		}
		message := strings.TrimSpace(string(m.input))
		if message == "" {
			return nil
		}
		if strings.HasPrefix(message, "/") && !strings.Contains(message, "\n") {
			if isSlashCommand(message) {
				m.input, m.cursor = nil, 0
			} else {
				m.hideSuggestions = true
			}
			return m.slash(message)
		}
		switch {
		case m.cancelTurn != nil:
			m.add("Warning", "Wait for the current turn or press Ctrl+C to cancel it.")
		case m.runtime == nil:
			m.add("Error", "Runtime unavailable. See /status.")
		case m.turns >= maxTurns:
			m.add("Warning", "Conversation limit reached. Use /clear to start again.")
		default:
			m.start(message)
		}
	case tea.KeyBackspace:
		if m.cursor > 0 {
			m.input = append(m.input[:m.cursor-1], m.input[m.cursor:]...)
			m.cursor--
		}
	case tea.KeyDelete:
		if m.cursor < len(m.input) {
			m.input = append(m.input[:m.cursor], m.input[m.cursor+1:]...)
		}
	case tea.KeyLeft:
		m.cursor = max(0, m.cursor-1)
	case tea.KeyRight:
		m.cursor = min(len(m.input), m.cursor+1)
	case tea.KeyHome, tea.KeyEnd:
		if m.browsing || key.Alt {
			if key.Type == tea.KeyHome {
				m.conversation.top = 0
			} else {
				m.conversation.bottom()
			}
		} else {
			start, end := m.inputLineBounds()
			m.cursor = start
			if key.Type == tea.KeyEnd {
				m.cursor = end
			}
		}
	case tea.KeyCtrlA:
		m.cursor, _ = m.inputLineBounds()
	case tea.KeyCtrlE:
		_, m.cursor = m.inputLineBounds()
	case tea.KeyCtrlU:
		m.input, m.cursor = nil, 0
	case tea.KeyRunes, tea.KeySpace:
		text := key.Runes
		if key.Type == tea.KeySpace && len(text) == 0 {
			text = []rune{' '}
		}
		if key.Alt {
			break
		}
		m.browsing = false
		m.insert(string(text))
		m.conversation.adjust(m.conversationHeight(), wasAtBottom)
	}
	return nil
}

func available(value string) string {
	if value == "" {
		return "Not configured"
	}
	return value
}

func (m *model) status() string {
	switch {
	case m.runtime == nil:
		return "Unavailable"
	case m.activity != "":
		return m.activity
	default:
		return "Ready"
	}
}

func (m *model) slash(command string) tea.Cmd {
	switch strings.ToLower(command) {
	case "/help":
		m.add("Help", strings.Join(slashCommands, "  ")+"\nEnter sends · Ctrl+J or Alt+Enter adds a line\nPgUp/PgDn scroll · Tab switches focus · in history, ↑/↓ and Home/End navigate\nEsc closes suggestions or returns to input · Ctrl+L redraws · Ctrl+C cancels or exits")
	case "/model":
		m.add("Model", available(m.settings.Model))
	case "/tools":
		if m.runtime == nil {
			m.add("Tools", "Runtime unavailable. See /status.")
		} else {
			var names []string
			for _, definition := range m.runtime.ToolDefinitions() {
				names = append(names, definition.Name)
			}
			if len(names) == 0 {
				names = append(names, "No registered tools.")
			}
			m.add("Tools", strings.Join(names, "\n"))
		}
	case "/status":
		status := m.status() + "\nProvider: " + available(m.settings.Provider)
		if m.startupErr != nil {
			status += "\n" + m.startupErr.Error()
		}
		m.add("Status", status)
	case "/config":
		m.add("Config", fmt.Sprintf("Provider: %s\nModel: %s\nRequest timeout: %s\nLogging level: %s\nContext window enabled: %t",
			available(m.settings.Provider), available(m.settings.Model), available(m.settings.Timeout), available(m.settings.LogLevel), m.settings.ContextEnabled))
	case "/workspace":
		m.add("Workspace", available(m.settings.Workspace))
	case "/clear":
		if m.cancelTurn != nil {
			m.add("Warning", "Cancel or finish the active turn before clearing.")
		} else {
			m.history, m.entries, m.turns = nil, nil, 0
			m.reflow()
		}
	case "/exit":
		return tea.Quit
	default:
		m.add("Warning", "Unknown slash command. Use /help for the available commands.")
	}
	return nil
}
