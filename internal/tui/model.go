// Package tui presents the application run service in an interactive terminal.
package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"

	"boba/internal/agent"
	"boba/internal/app"
	"boba/internal/contextusage"
	"boba/internal/customtools"
	"boba/internal/llm"
	"boba/internal/mcpclient"
	"boba/internal/permissions"
	"boba/internal/radar/events"
	"boba/internal/skills"
	"boba/internal/tools"

	tea "charm.land/bubbletea/v2"
)

const (
	maxInput          = 4096
	maxTurns          = 100
	maxDisplayEntries = 4096
	maxDisplayRunes   = 64 << 10
)

type Settings struct {
	Model, Provider, Workspace, Timeout, LogLevel      string
	ContextEnabled                                     bool
	ASCII                                              bool
	AgentTrace                                         bool
	SkillActivity                                      bool
	MCPActivity                                        bool
	ContextWindowTokens, ContextBudget, ContextReserve int
	OpenBrowser                                        func(context.Context, string) error
	OpenRadar                                          func(context.Context) (Radar, error)
	RadarEvents                                        func(context.Context, []string) (string, error)
	Capsules                                           func(context.Context, app.CapsuleRequest) (app.CapsuleResponse, error)
	RadarSetupError                                    error
	RadarContextBytes                                  int
	// ExportProviderCredential is only used to redact the configured provider key.
	ExportProviderCredential string
}

type Runtime interface {
	Continue(context.Context, []llm.Message, string) (llm.Response, []llm.Message, error)
	ToolAvailability() ([]tools.ToolAvailability, error)
}

type resumableRuntime interface {
	Resume(context.Context, *agent.PausedTurn) (llm.Response, []llm.Message, error)
}

// ToolManager is shared with the CLI and remains available without an LLM.
type ToolManager interface {
	ManageTools(context.Context, string, []string, io.Writer, func(string) (string, error)) error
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
type toolResultReceived llm.Message
type providerRetry llm.RetryNotice
type turnDone struct {
	response llm.Response
	turn     []llm.Message
	err      error
}

type toolManagementDone struct {
	output string
	err    error
}

type entry struct {
	label, text string
	inHistory   bool
}

type model struct {
	ctx              context.Context
	runtime          Runtime
	toolManager      ToolManager
	settings         Settings
	approval         *Approval
	worker           sync.WaitGroup
	cancelTurn       context.CancelFunc
	pausedTurn       *agent.PausedTurn
	pending          *approvalPrompt
	approvalChoice   int
	startupErr       error
	history          []llm.Message
	entries          []entry
	input            []rune
	cursor, turns    int
	width, height    int
	activity         string
	conversation     viewport
	hideSuggestions  bool
	commandSelected  bool
	commandIndex     int
	submitted        string
	turnEntryStart   int
	shownToolResults int
	toolWizard       *customtools.Wizard
	customScreen     *customToolScreen
	customSequence   uint64
	customProjects   []string
	githubCancel     context.CancelFunc
	githubRepo       string
	githubPages      githubPages
	exporting        bool
	contextPanel     contextPanel
	contextFeed      contextFeed
	radar            radarState
	capsuleBusy      bool
	capsulePending   *app.CapsuleRequest
	recall           promptRecall
	promptSearch     *promptSearch
	animation        loadingAnimation
	toolRequestedAt  time.Time
	toolCommand      string
}

func newModel(ctx context.Context, runtime Runtime, settings Settings, approval *Approval, startupErr error) *model {
	m := &model{ctx: ctx, runtime: runtime, settings: settings, approval: approval, startupErr: startupErr, width: 80, height: 24}
	m.contextFeed.changed = make(chan struct{}, 1)
	m.toolManager, _ = runtime.(ToolManager)
	m.reflow()
	if startupErr != nil {
		m.add("Warning", startupErr.Error())
	}
	if reporter, ok := runtime.(interface{ MCPStatuses() []mcpclient.Status }); ok {
		for _, status := range reporter.MCPStatuses() {
			if status.Enabled {
				m.add("MCP · "+status.Name, fmt.Sprintf("%s · %d tools · %d resources · %d prompts",
					strings.ReplaceAll(status.State, "_", " "), len(status.Tools), len(status.Resources), len(status.Prompts)))
			}
		}
	}
	return m
}

func Run(ctx context.Context, in io.Reader, out io.Writer, runtime Runtime, settings Settings, approval *Approval, startupErr error, managers ...ToolManager) error {
	ctx, cancel := context.WithCancel(ctx)
	m := newModel(ctx, runtime, settings, approval, startupErr)
	if len(managers) > 0 {
		m.toolManager = managers[0]
	}
	program := tea.NewProgram(m, tea.WithContext(ctx), tea.WithInput(in), tea.WithOutput(out))
	_, err := program.Run()
	interrupted := ctx.Err() != nil
	cancel()
	m.worker.Wait()
	if errors.Is(err, tea.ErrProgramKilled) && interrupted {
		return nil
	}
	if err != nil {
		return fmt.Errorf("run TUI terminal: %w", err)
	}
	return nil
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

func (m *model) Init() tea.Cmd { return tea.Batch(m.waitEvent(), m.waitContext()) }

func (m *model) add(label, value string) {
	value = cleanText(value)
	if runes := []rune(value); len(runes) > maxDisplayRunes {
		value = string(runes[:maxDisplayRunes]) + "\n… [display shortened]"
	}
	item := entry{label: label, text: value}
	m.entries = append(m.entries, item)
	atBottom := m.conversation.atBottom()
	if len(m.entries) > maxDisplayEntries {
		m.entries = m.entries[len(m.entries)-maxDisplayEntries:]
		m.turnEntryStart--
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
	if m.pausedTurn != nil {
		m.add("Task paused", "Use /retry to continue from the tool results or /abandon to start a new task.")
		return
	}
	if m.radar.shareNext && m.radar.cancel != nil {
		m.add("Radar", "Wait for the current Radar operation before sending a prompt with pins.")
		return
	}
	var share Radar
	if m.radar.shareNext {
		share = m.radar.service
		m.radar.shareNext, m.radar.sharing = false, share != nil
	}
	m.submitted = string(m.input)
	m.rememberPrompt(message)
	m.input, m.cursor = nil, 0
	m.conversation.bottom()
	m.turnEntryStart = len(m.entries)
	m.add("You", message)
	m.shownToolResults = 0
	history := m.history
	m.runTurn(func(ctx context.Context) (llm.Response, []llm.Message, error) {
		return m.continueWithRadar(ctx, history, message, share)
	})
}

func (m *model) runTurn(run func(context.Context) (llm.Response, []llm.Message, error)) {
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancelTurn, m.activity = cancel, "Boba is thinking…"
	m.worker.Go(func() {
		defer cancel()
		ctx := contextusage.WithObserver(ctx, m.contextFeed.record)
		if m.settings.AgentTrace || m.settings.SkillActivity || m.settings.MCPActivity {
			ctx = app.WithAgentTraceObserver(ctx, func(event events.TimedTrace) {
				if !m.settings.AgentTrace && !strings.HasPrefix(event.Trace.Stage, "skill_") && !strings.HasPrefix(event.Trace.Stage, "mcp_") {
					return
				}
				select {
				case m.approval.events <- agentTraceNotice(event.Trace):
				default:
				}
			})
		}
		ctx = app.WithToolObserver(ctx, func(name string) {
			select {
			case m.approval.events <- toolStarted(name):
			case <-ctx.Done():
			}
		})
		ctx = agent.WithToolResultObserver(ctx, func(result llm.Message) {
			select {
			case m.approval.events <- toolResultReceived(result):
			case <-m.ctx.Done():
			}
		})
		ctx = llm.WithRetryObserver(ctx, func(notice llm.RetryNotice) {
			select {
			case m.approval.events <- providerRetry(notice):
			case <-ctx.Done():
			}
		})
		response, turn, err := run(ctx)
		select {
		case m.approval.events <- turnDone{response, turn, err}:
		case <-m.ctx.Done():
		}
	})
}

func (m *model) retryTurn() {
	if m.cancelTurn != nil || m.githubCancel != nil {
		m.add("Task", "Wait for the current operation to finish.")
		return
	}
	paused := m.pausedTurn
	runtime, ok := m.runtime.(resumableRuntime)
	if !ok || paused == nil {
		m.add("Task", "There is no paused task to retry.")
		return
	}
	if !paused.CanResume() {
		m.add("Task paused", "The turn budget is exhausted. Use /abandon to start a new task.")
		return
	}
	if remaining := time.Until(paused.RetryAt()); remaining > 0 {
		m.add("Provider rate limited", fmt.Sprintf("Wait %s before using /retry.", remaining.Round(time.Second)))
		return
	}
	m.pausedTurn = nil
	m.runTurn(func(ctx context.Context) (llm.Response, []llm.Message, error) {
		return runtime.Resume(ctx, paused)
	})
	m.activity = "Continuing agent task"
}

func (m *model) update(event tea.Msg) (tea.Model, tea.Cmd) {
	switch event := event.(type) {
	case radarProgress:
		m.radar.progress = event.progress
		return m, m.waitEvent()
	case radarDone:
		m.finishRadar(event)
		return m, m.waitEvent()
	case radarShareNotice:
		m.add("Radar", string(event))
		return m, m.waitEvent()
	case radarEventNotice:
		m.add("Radar events", string(event))
		return m, m.waitEvent()
	case capsuleDone:
		m.finishCapsule(event)
		return m, m.waitEvent()
	case contextChanged:
		m.refreshContext()
		return m, m.waitContext()
	case exportDone:
		m.finishExport(event)
		return m, m.waitEvent()
	case githubProgress:
		m.add("GitHub", event.text)
		return m, m.waitEvent()
	case githubDone:
		m.finishGitHub(event)
		return m, m.waitEvent()
	case customToolResult:
		return m, m.receiveCustomToolResult(event)
	case customToolProgress:
		if m.customScreen != nil && m.customScreen.operation == event.operation {
			m.customScreen.output = cleanText(m.customScreen.output + event.text)
		}
		return m, m.waitEvent()
	case customEditorDone:
		if m.customScreen != nil {
			if event.err != nil {
				m.customScreen.output += "\nEditor failed to start."
			} else {
				m.customScreen.output += "\nEditor closed."
			}
		}
	case tea.WindowSizeMsg:
		follow := m.conversation.atBottom()
		widthChanged := event.Width != m.width
		m.width, m.height = event.Width, event.Height
		if widthChanged {
			m.reflow()
		} else {
			m.conversation.adjust(m.conversationHeight(), follow)
		}
		if m.contextPanel.open {
			m.scrollContext(0)
		}
	case tea.MouseWheelMsg:
		m.scrollWheel(event.Button)
	case tea.KeyPressMsg:
		return m, m.key(event)
	case tea.PasteMsg:
		if m.pending == nil && !m.contextPanel.open {
			follow := m.conversation.atBottom()
			m.insert(event.Content)
			m.conversation.adjust(m.conversationHeight(), follow)
		}
	case approvalPrompt:
		if event.ctx.Err() == nil {
			m.pending = &event
			m.approvalChoice = 1 // Deny is selected until the user explicitly chooses otherwise.
			m.activity = "Approval required"
		}
		return m, m.waitEvent()
	case toolStarted:
		m.pending = nil
		m.toolRequestedAt, m.toolCommand = time.Now(), ""
		name := singleLine(events.NewCapsuleDisplay("", m.settings.ExportProviderCredential).Text(string(event)))
		m.activity = "Tool requested: " + name
		m.add("Tool", toolTitle(name)+"\n"+m.activity)
		return m, m.waitEvent()
	case toolResultReceived:
		m.shownToolResults++
		m.activity = "Continuing agent task"
		m.addToolResult(llm.Message(event))
		m.toolRequestedAt, m.toolCommand = time.Time{}, ""
		return m, m.waitEvent()
	case agentTraceNotice:
		m.showAgentTrace(events.AgentTrace(event))
		return m, m.waitEvent()
	case providerRetry:
		m.activity = "Waiting before retry"
		m.add("Provider rate limited", fmt.Sprintf("Retrying in %s. Ctrl+C cancels the wait.", event.Delay.Round(time.Millisecond)))
		return m, m.waitEvent()
	case turnDone:
		m.cancelTurn, m.pending, m.activity = nil, nil, ""
		m.toolRequestedAt, m.toolCommand = time.Time{}, ""
		m.radar.sharing = false
		if event.err != nil {
			var paused *agent.PausedTurn
			if _, ok := m.runtime.(resumableRuntime); ok && errors.As(event.err, &paused) {
				m.pausedTurn, m.activity, m.submitted = paused, "Task paused", ""
				detail := event.err.Error() + "\nCompleted tool results are retained."
				switch {
				case !paused.CanResume():
					detail += " The turn budget is exhausted. Use /abandon to start a new task."
				case time.Now().Before(paused.RetryAt()):
					detail += fmt.Sprintf(" Wait %s, then use /retry.", time.Until(paused.RetryAt()).Round(time.Second))
				default:
					detail += " Use /retry to continue or /abandon to start a new task."
				}
				m.add("Task paused", detail)
				return m, m.waitEvent()
			}
			if len(m.input) == 0 && m.shownToolResults == 0 {
				m.input = []rune(m.submitted)
				m.cursor = len(m.input)
			}
			label := "Error"
			if errors.Is(event.err, context.Canceled) || errors.Is(event.err, llm.ErrCanceled) {
				label = "Canceled"
			}
			m.add(label, event.err.Error())
		} else {
			m.history = append(m.history, event.turn...)
			m.turns++
			for _, message := range event.turn {
				if message.Role == llm.RoleTool {
					if m.shownToolResults > 0 {
						m.shownToolResults--
						continue
					}
					m.addToolResult(message)
				}
			}
			m.add("Boba", event.response.Message.Content)
			if len(event.turn) != 0 {
				m.markExportedTurn(event.turn)
			}
		}
		m.shownToolResults = 0
		m.submitted = ""
		return m, m.waitEvent()
	case toolManagementDone:
		if event.err != nil {
			m.add("Tools error", event.err.Error())
		} else {
			m.add("Tools", event.output)
		}
	}
	return m, nil
}

func (m *model) addToolResult(message llm.Message) {
	if message.ToolName == skills.LoadTool || message.ToolName == skills.ResourceTool {
		// Detailed content belongs to the agent continuation, never the transcript.
		if strings.HasPrefix(message.Content, "Tool error: ") {
			m.add("Tool error", message.ToolName+" · "+events.NewCapsuleDisplay("", m.settings.ExportProviderCredential).Text(message.Content))
		} else if strings.HasPrefix(message.Content, "Skill unavailable: ") {
			m.add("Skill", events.NewCapsuleDisplay("", m.settings.ExportProviderCredential).Text(message.Content))
		}
		return
	}
	display := events.NewCapsuleDisplay("", m.settings.ExportProviderCredential)
	message.ToolName = singleLine(display.Text(message.ToolName))
	output := cleanText(display.Text(message.Content))
	if text, ok := strings.CutPrefix(message.Content, "Tool error: "); ok {
		m.add("Tool error", message.ToolName+" · "+display.Text(text))
		return
	}
	label, body := "Tool result", message.ToolName+"\n"+formatToolOutput(message.ToolName, output)
	switch message.ToolName {
	case "write_file", "edit_file", "create_directory", "run_tests", "run_build", "run_command":
		var result struct {
			Status, Path, Message, Stdout, Stderr string
			ExitCode                              *int   `json:"exit_code"`
			RadarCapsuleID                        string `json:"radar_capsule_id"`
		}
		if json.Unmarshal([]byte(message.Content), &result) == nil && result.Status != "" {
			if result.Status != "ok" && result.Status != "passed" {
				label = "Tool error"
			}
			if result.Status == "canceled" {
				label = "Tool interrupted"
			}
			body = message.ToolName + " · " + toolOutcome(message.ToolName, result.Status, m.toolCommand)
			if result.ExitCode != nil {
				body += fmt.Sprintf(" · exit %d", *result.ExitCode)
			}
			if result.Path != "" {
				body += "\nPath     " + display.Text(result.Path)
			}
			if target, ok := strings.CutPrefix(m.toolCommand, "go test "); ok {
				body += "\nTarget   " + display.Text(target)
			} else if m.toolCommand != "" {
				body += "\nCommand  " + display.Text(m.toolCommand)
			}
			if !m.toolRequestedAt.IsZero() {
				body += "\nElapsed  " + time.Since(m.toolRequestedAt).Round(time.Millisecond).String()
			}
			if result.RadarCapsuleID != "" {
				body += "\nRadar recorded Bug Capsule " + display.Text(result.RadarCapsuleID) + "."
			}
			if result.Message != "" {
				body += "\n" + display.Text(result.Message)
			}
			for _, output := range []struct{ label, text string }{{"stdout", result.Stdout}, {"stderr", result.Stderr}} {
				if output.text != "" {
					body += "\n\n─ " + output.label + " ─\n" + display.Text(output.text)
				}
			}
		}
	}
	m.add(label, body)
}

func toolOutcome(tool, status, command string) string {
	switch status {
	case "passed", "failed":
		subject := "Command"
		switch {
		case tool == "run_tests" || strings.HasPrefix(command, "go test "):
			subject = "Tests"
		case tool == "run_build" || strings.HasPrefix(command, "go build "):
			subject = "Build"
		}
		return subject + " " + status
	case "ok":
		switch tool {
		case "write_file":
			return "File created"
		case "edit_file":
			return "File updated"
		case "create_directory":
			return "Directory created"
		}
		return "Completed"
	case "launch_failed":
		return "Launch failed"
	case "timed_out":
		return "Timed out"
	case "canceled":
		return "Canceled"
	default:
		return "Status unavailable"
	}
}

func (m *model) key(key tea.KeyPressMsg) (cmd tea.Cmd) {
	stroke := key.Keystroke()
	wasAtBottom := m.conversation.atBottom()
	priorHeight := m.conversation.height
	defer func() {
		height := m.conversationHeight()
		scrolling := strings.Contains(stroke, "pgup") || strings.Contains(stroke, "pgdown") || stroke == "ctrl+home" || stroke == "alt+home"
		m.conversation.adjust(height, wasAtBottom && height != priorHeight && !scrolling)
	}()
	if m.customScreen != nil && m.pending == nil {
		return m.customToolKey(key)
	}
	if stroke == "ctrl+c" {
		if m.githubCancel != nil {
			m.githubCancel()
			return nil
		}
		if m.toolWizard != nil {
			m.toolWizard = nil
			m.add("Tools", "Project creation canceled.")
			return nil
		}
		if m.cancelTurn == nil {
			return tea.Quit
		}
		m.cancelTurn()
		m.pending, m.activity = nil, "Canceling"
		return nil
	}
	if m.toolWizard != nil && stroke == "esc" {
		m.toolWizard = nil
		m.input, m.cursor = nil, 0
		m.add("Tools", "Project creation canceled.")
		return nil
	}
	if m.pending != nil {
		prompt := m.pending
		if prompt.ctx.Err() != nil {
			m.pending = nil
			return nil
		}
		answer := strings.ToLower(key.Text)
		if answer == "" && (stroke == "y" || stroke == "n" || stroke == "1" || stroke == "2") {
			answer = stroke
		}
		if key.Mod&^tea.ModShift == 0 && (answer == "1" || answer == "2") {
			m.approvalChoice = 0
			if answer == "2" {
				m.approvalChoice = 1
			}
			return nil
		}
		if stroke == "up" || stroke == "down" || stroke == "tab" {
			m.approvalChoice = 1 - m.approvalChoice
			return nil
		}
		if stroke == "enter" {
			answer = "n"
			if m.approvalChoice == 0 {
				answer = "y"
			}
		}
		if stroke == "esc" || (key.Mod&^tea.ModShift == 0 && (answer == "n" || answer == "y")) {
			decision := permissions.Rejected
			if answer == "y" && m.approvalFits() {
				decision = permissions.Approved
			}
			prompt.reply <- decision
			m.pending = nil
			if decision == permissions.Approved {
				name := singleLine(prompt.request.Tool)
				m.activity = "Running " + name
				m.toolRequestedAt = time.Now()
				for _, detail := range prompt.request.Preview.Details {
					if detail.Label == "Command" {
						m.toolCommand = detail.Value
						break
					}
				}
				body := toolTitle(name) + "\nRunning after approval"
				if m.toolCommand != "" {
					body += "\nCommand  " + m.toolCommand
				}
				m.add("Tool", body)
			} else {
				m.activity = "Approval rejected"
			}
		}
		return nil
	}
	if m.contextPanel.open {
		m.contextKey(key)
		return nil
	}
	if m.promptSearch != nil {
		m.searchPromptKey(key)
		return nil
	}
	switch stroke {
	case "pgup", "pgdown", "alt+pgup", "alt+pgdown", "shift+pgup", "shift+pgdown":
		delta := -1
		if strings.HasSuffix(stroke, "pgdown") {
			delta = 1
		}
		m.conversation.move(delta * m.conversation.height)
	case "ctrl+p", "ctrl+n":
		if m.toolWizard == nil {
			if stroke == "ctrl+p" {
				m.recallPrompt(-1)
			} else {
				m.recallPrompt(1)
			}
		}
	case "ctrl+r":
		if m.toolWizard == nil {
			m.promptSearch = &promptSearch{input: string(m.input), cursor: m.cursor}
			m.input, m.cursor = nil, 0
		}
	case "ctrl+home":
		m.conversation.top = 0
	case "ctrl+end":
		m.conversation.bottom()
	case "ctrl+l":
		return tea.ClearScreen
	case "tab":
		command := m.suggestedCommand()
		if command == "" {
			if matches := m.suggestions(); len(matches) > 0 {
				command = matches[0]
			}
		}
		if command != "" {
			m.input = []rune(command)
			m.cursor = len(m.input)
			m.resetSelection()
			m.hideSuggestions = true
		}
	case "esc":
		if m.githubCancel != nil {
			m.githubCancel()
			return nil
		}
		m.hideSuggestions = true
		m.resetSelection()
	case "up", "down":
		delta := -1
		if stroke == "down" {
			delta = 1
		}
		if suggestions := m.suggestions(); len(suggestions) > 0 {
			if !m.commandSelected {
				m.commandSelected = true
				m.commandIndex = 1 % len(suggestions)
				if delta < 0 {
					m.commandIndex = len(suggestions) - 1
				}
			} else {
				m.commandIndex = (m.commandIndex + delta + len(suggestions)) % len(suggestions)
			}
		} else if m.toolWizard == nil {
			m.recallPrompt(delta)
		}
	case "alt+up", "alt+down":
		delta := -1
		if stroke == "alt+down" {
			delta = 1
		}
		m.moveInputLine(delta)
	case "shift+enter", "ctrl+j", "alt+enter":
		m.insert("\n")
		m.conversation.adjust(m.conversationHeight(), wasAtBottom)
	case "enter":
		if m.toolWizard != nil {
			answer := strings.TrimSpace(string(m.input))
			if answer == "" {
				return nil
			}
			m.input, m.cursor = nil, 0
			m.toolWizard.Answer(answer)
			if question := m.toolWizard.Question(); question != "" {
				m.add("Tools", question)
				return nil
			}
			answers := append([]string(nil), m.toolWizard.Answers...)
			m.toolWizard = nil
			return m.manageTools("create", nil, answers)
		}
		raw := string(m.input)
		message := strings.TrimSpace(raw)
		if len(m.suggestionRows()) != 0 {
			if command := m.suggestedCommand(); command != "" {
				message = command
			} else if !isSlashCommand(message) {
				message = m.suggestions()[0]
			}
		}
		if message == "" {
			return nil
		}
		if isRadarCommand(message) {
			m.input, m.cursor = nil, 0
			m.resetSelection()
			if strings.TrimSpace(raw) != message {
				raw = message
			}
			m.conversation.bottom()
			m.add("You", raw)
			return m.slash(message)
		}
		if strings.HasPrefix(message, "/") && !strings.Contains(message, "\n") {
			if isSlashCommand(message) || strings.HasPrefix(strings.ToLower(message), "/tools ") || strings.HasPrefix(strings.ToLower(message), "/github ") {
				m.input, m.cursor = nil, 0
				m.resetSelection()
			} else {
				m.hideSuggestions = true
			}
			return m.slash(message)
		}
		switch {
		case m.githubCancel != nil:
			m.add("GitHub", "Wait for GitHub or press Esc to cancel.")
		case m.cancelTurn != nil:
			m.add("Warning", "Wait for the current turn or press Ctrl+C to cancel it.")
		case m.runtime == nil:
			m.add("Error", "Runtime unavailable. See /status.")
		case m.turns >= maxTurns:
			m.add("Warning", "Conversation limit reached. Use /clear to start again.")
		default:
			m.start(raw)
		}
	case "backspace":
		if m.cursor > 0 {
			m.input = append(m.input[:m.cursor-1], m.input[m.cursor:]...)
			m.cursor--
			m.hideSuggestions = false
			m.resetSelection()
		}
	case "delete":
		if m.cursor < len(m.input) {
			m.input = append(m.input[:m.cursor], m.input[m.cursor+1:]...)
			m.hideSuggestions = false
			m.resetSelection()
		}
	case "left":
		m.cursor = max(0, m.cursor-1)
	case "right":
		m.cursor = min(len(m.input), m.cursor+1)
	case "home", "end", "alt+home", "alt+end":
		if key.Mod&tea.ModAlt != 0 {
			if key.Code == tea.KeyHome {
				m.conversation.top = 0
			} else {
				m.conversation.bottom()
			}
		} else {
			start, end := m.inputLineBounds()
			m.cursor = start
			if key.Code == tea.KeyEnd {
				m.cursor = end
			}
		}
	case "ctrl+a":
		m.cursor, _ = m.inputLineBounds()
	case "ctrl+e":
		_, m.cursor = m.inputLineBounds()
	case "ctrl+u":
		m.input, m.cursor = nil, 0
		m.resetSelection()
	default:
		if key.Text == "" {
			return nil
		}
		m.insert(key.Text)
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
	case m.activity != "":
		return m.activity
	case m.githubCancel != nil:
		return "Working with GitHub"
	case m.radar.job == "index":
		if m.radar.stopping != "" {
			return "Radar stopping"
		}
		if p := m.radar.progress; p.FileChunksTotal > 0 {
			return fmt.Sprintf("Radar · %d indexed · %d/%d chunks", p.FilesIndexed, p.FileChunksDone, p.FileChunksTotal)
		}
		return fmt.Sprintf("Radar · %d indexed", m.radar.progress.FilesIndexed)
	case m.radar.cancel != nil:
		return "Working with Radar"
	case m.runtime == nil:
		return "Unavailable"
	default:
		return "Ready"
	}
}

func (m *model) slash(command string) tea.Cmd {
	if isRadarCommand(command) {
		return m.runRadar(command)
	}
	if fields := strings.Fields(command); len(fields) > 0 {
		switch strings.ToLower(fields[0]) {
		case "/github":
			return m.runGitHub(fields[1:])
		}
	}
	if strings.HasPrefix(strings.ToLower(command), "/tools ") {
		args, err := customtools.SplitArguments(command[len("/tools "):])
		if err != nil || len(args) == 0 {
			m.add("Tools error", "Invalid command arguments.")
			return nil
		}
		action := strings.ToLower(args[0])
		if action == "create" && len(args) == 1 {
			m.toolWizard = &customtools.Wizard{}
			m.add("Tools", m.toolWizard.Question()+" (Esc cancels)")
			return nil
		}
		return m.manageTools(action, args[1:], nil)
	}
	switch strings.ToLower(command) {
	case "/custom-tool":
		m.openCustomTools()
	case "/help":
		m.showReference("Help", referenceText("Enter sends · Shift+Enter adds a line · ↑/↓ recall at editor boundaries\nCtrl+P/N recall · Ctrl+R searches · PgUp/PgDn scroll · Tab switches focus\nType / for suggestions · Esc dismisses · Ctrl+C cancels or exits",
			"/permissions", shellReference))
	case "/model":
		m.add("Model", available(m.settings.Model))
	case "/tools":
		if m.runtime == nil {
			if m.toolManager != nil {
				return m.manageTools("list", nil, nil)
			}
			m.add("Tools", "Runtime unavailable. See /status.")
		} else {
			statuses, err := m.runtime.ToolAvailability()
			if err != nil {
				m.add("Tools", "Could not evaluate tool permissions. Check the active permission policy.")
				break
			}
			var lines []string
			for _, status := range statuses {
				availability := "unavailable"
				if status.Available {
					availability = "available"
				}
				lines = append(lines, status.Definition.Name+" — "+availability+" ("+status.Reason+")")
			}
			if len(lines) == 0 {
				lines = append(lines, "No registered tools.")
			}
			m.add("Tools", strings.Join(lines, "\n"))
		}
	case "/permissions":
		m.showPermissions()
	case "/status":
		status := m.status() + "\nProvider: " + available(m.settings.Provider)
		if m.startupErr != nil {
			status += "\n" + m.startupErr.Error()
		}
		m.add("Status", status)
	case "/config":
		m.add("Config", fmt.Sprintf("Provider: %s\nModel: %s\nRequest timeout: %s\nLogging level: %s\nContext window enabled: %t",
			available(m.settings.Provider), available(m.settings.Model), available(m.settings.Timeout), available(m.settings.LogLevel), m.settings.ContextEnabled))
	case "/context":
		m.contextPanel.open, m.contextPanel.help, m.contextPanel.offset = true, false, 0
		m.refreshContext()
	case "/workspace":
		m.add("Workspace", available(m.settings.Workspace))
	case "/export":
		m.exportConversation()
	case "/retry":
		m.retryTurn()
	case "/abandon":
		if m.cancelTurn != nil {
			m.add("Task", "Cancel or finish the active turn first.")
		} else if m.pausedTurn != nil {
			m.pausedTurn, m.activity, m.shownToolResults = nil, "", 0
			m.add("Task", "Paused turn abandoned. Completed tool effects remain.")
		} else {
			m.add("Task", "There is no paused task to abandon.")
		}
	case "/clear":
		if m.cancelTurn != nil {
			m.add("Warning", "Cancel or finish the active turn before clearing.")
		} else {
			m.pausedTurn, m.activity, m.shownToolResults = nil, "", 0
			m.history, m.entries, m.turns = nil, nil, 0
			m.recall = promptRecall{}
			m.radar.shareNext = false
			m.contextPanel = contextPanel{}
			m.contextFeed.clear()
			m.reflow()
		}
	case "/exit":
		return tea.Quit
	default:
		m.add("Warning", "Unknown slash command. Use /help for the available commands.")
	}
	return nil
}

func (m *model) manageTools(action string, args, answers []string) tea.Cmd {
	manager := m.toolManager
	if manager == nil {
		m.add("Tools error", "Tool management is unavailable.")
		return nil
	}
	ctx := m.ctx
	return func() tea.Msg {
		index := 0
		prompt := func(string) (string, error) {
			if index >= len(answers) {
				return "", errors.New("project wizard incomplete")
			}
			value := answers[index]
			index++
			return value, nil
		}
		var output strings.Builder
		err := manager.ManageTools(ctx, action, args, &output, prompt)
		return toolManagementDone{output.String(), err}
	}
}
