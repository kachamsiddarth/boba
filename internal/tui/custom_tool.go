package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"boba/internal/customtools"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

type customChoice struct{ label, value string }
type customToolScreen struct {
	stage, action, field, name, path, project string
	choices                                   []customChoice
	index, offset                             int
	output                                    string
	failed                                    bool
	draft                                     []rune
	cursor                                    int
	cancel                                    context.CancelFunc
	operation                                 uint64
	mutating                                  bool
}

type customCatalog interface {
	CustomToolServers() (map[string]customtools.ServerConfig, error)
}
type customRefresher interface{ RefreshCustomTools(context.Context) error }

type customToolResult struct {
	operation           uint64
	stage, output, path string
	choices             []customChoice
	err                 error
}
type customToolProgress struct {
	operation uint64
	text      string
}
type customEditorDone struct{ err error }

var customActions = []customChoice{
	{"Create a custom tool project", "create"},
	{"Build a project", "build"},
	{"Register an executable", "add"},
	{"Test a registered server", "test"},
	{"Inspect a registered server", "inspect"},
	{"List registered servers", "list"},
	{"Remove a registered server", "remove"},
}

func (m *model) openCustomTools() {
	if m.customScreen != nil {
		return
	}
	m.customScreen = &customToolScreen{stage: "menu", choices: slices.Clone(customActions), draft: slices.Clone(m.input), cursor: m.cursor}
	m.input, m.cursor = nil, 0
	m.browsing = false
}

func (m *model) closeCustomTools() {
	s := m.customScreen
	if s == nil {
		return
	}
	if s.cancel != nil {
		s.cancel()
	}
	m.input, m.cursor = s.draft, s.cursor
	m.customScreen = nil
}

func (m *model) customMenu() {
	s := m.customScreen
	s.stage, s.action, s.field, s.index, s.offset = "menu", "", "", 0, 0
	s.choices, s.output, s.failed, s.mutating = slices.Clone(customActions), "", false, false
	s.project = ""
	m.input, m.cursor = nil, 0
}

func (m *model) customToolHints() string {
	s := m.customScreen
	switch s.stage {
	case "input":
		return "Type a value · Enter next · Esc back"
	case "confirm":
		return "Y remove · N / Esc cancel"
	case "running":
		if s.mutating {
			return "Saving changes · please wait"
		}
		return "Esc cancel operation"
	case "result":
		return "Enter menu · Esc close · O open project in editor"
	default:
		return "↑/↓ select · Enter open · Esc back"
	}
}

func (m *model) customToolRows() []string {
	s := m.customScreen
	rows := []string{rose.Bold(true).Render("CUSTOM TOOL MANAGER")}
	switch s.stage {
	case "menu", "select", "template":
		title := "Choose an action"
		if s.stage == "select" {
			title = "Select for " + s.action
		}
		if s.stage == "template" {
			title = "Choose SDK template"
		}
		rows = append(rows, title)
		space := max(1, m.conversationHeight()-len(rows))
		start := min(max(0, s.index-space+1), max(0, len(s.choices)-space))
		for i := start; i < min(len(s.choices), start+space); i++ {
			prefix := "  "
			if i == s.index {
				prefix = "› "
			}
			line := prefix + singleLine(s.choices[i].label)
			if i == s.index {
				line = rose.Bold(true).Render(line)
			}
			rows = append(rows, line)
		}
	case "input":
		rows = append(rows, s.field)
	case "confirm":
		rows = append(rows, "Remove "+singleLine(s.name)+"? Press Y to confirm.")
	case "running":
		rows = append(rows, yellow.Render("Working on "+s.action+"…"))
	case "result":
		if s.failed {
			rows = append(rows, red.Render("Operation failed"))
		} else {
			rows = append(rows, green.Render("Operation completed"))
		}
	}
	if s.output != "" && (s.stage == "result" || s.stage == "running") {
		lines := strings.Split(ansi.Wrap(cleanText(s.output), max(1, m.contentWidth()), ""), "\n")
		space := max(0, m.conversationHeight()-len(rows))
		s.offset = min(s.offset, max(0, len(lines)-space))
		rows = append(rows, lines[s.offset:min(len(lines), s.offset+space)]...)
	}
	return rows[:min(len(rows), m.conversationHeight())]
}

func (m *model) customToolKey(key tea.KeyPressMsg) tea.Cmd {
	s := m.customScreen
	stroke := key.Keystroke()
	if stroke == "esc" || stroke == "ctrl+c" {
		if s.stage == "running" {
			if s.mutating {
				return nil
			}
			if s.cancel != nil {
				s.cancel()
			}
			m.customSequence++
			s.operation = m.customSequence
			m.customMenu()
			return nil
		}
		if s.stage == "menu" || s.stage == "result" || stroke == "ctrl+c" {
			m.closeCustomTools()
		} else {
			m.customMenu()
		}
		return nil
	}
	if s.stage == "confirm" {
		if strings.EqualFold(key.Text, "y") || stroke == "y" {
			return m.runCustomAction("remove", []string{s.name}, nil, "")
		}
		if strings.EqualFold(key.Text, "n") || stroke == "n" {
			m.customMenu()
		}
		return nil
	}
	if s.stage == "result" {
		switch stroke {
		case "up":
			s.offset = max(0, s.offset-1)
			return nil
		case "down":
			s.offset++
			return nil
		case "pgup":
			s.offset = max(0, s.offset-m.conversationHeight())
			return nil
		case "pgdown":
			s.offset += m.conversationHeight()
			return nil
		}
		if stroke == "enter" {
			m.customMenu()
			return nil
		}
		if strings.EqualFold(key.Text, "o") && s.project != "" {
			return m.openProjectEditor(s.project)
		}
	}
	if s.stage == "running" || s.stage == "result" {
		return nil
	}
	if s.stage == "input" {
		switch stroke {
		case "enter":
			value := strings.TrimSpace(string(m.input))
			m.input, m.cursor = nil, 0
			switch s.field {
			case "Project name":
				if value == "" {
					return nil
				}
				s.name = value
				m.customInput("New project directory (full path)")
			case "New project directory (full path)":
				if value == "" {
					return nil
				}
				s.path = value
				s.stage, s.index = "template", 0
				s.choices = []customChoice{{"Go SDK", "go"}}
			case "Project directory", "Executable path":
				if value == "" {
					return nil
				}
				return m.customPathSelected(value)
			case "Unique server identifier":
				if value == "" {
					return nil
				}
				return m.runCustomAction("add", []string{value, "--command", s.path}, nil, "")
			}
		case "backspace":
			if m.cursor > 0 {
				m.input = append(m.input[:m.cursor-1], m.input[m.cursor:]...)
				m.cursor--
			}
		case "delete":
			if m.cursor < len(m.input) {
				m.input = append(m.input[:m.cursor], m.input[m.cursor+1:]...)
			}
		case "left":
			m.cursor = max(0, m.cursor-1)
		case "right":
			m.cursor = min(len(m.input), m.cursor+1)
		case "ctrl+u":
			m.input, m.cursor = nil, 0
		default:
			if key.Text != "" {
				m.insert(strings.ReplaceAll(key.Text, "\n", ""))
			}
		}
		return nil
	}
	switch stroke {
	case "up":
		s.index = max(0, s.index-1)
	case "down":
		s.index = min(max(0, len(s.choices)-1), s.index+1)
	case "pgup":
		s.offset = max(0, s.offset-m.conversationHeight())
	case "pgdown":
		s.offset += m.conversationHeight()
	case "enter":
		if len(s.choices) == 0 {
			return nil
		}
		choice := s.choices[s.index]
		if s.stage == "menu" {
			s.action, s.index = choice.value, 0
			switch s.action {
			case "create":
				m.customInput("Project name")
			default:
				return m.loadCustomChoices()
			}
		} else if s.stage == "template" {
			name := s.name
			tool := strings.ReplaceAll(name, "-", "_")
			answers := []string{name, "Custom tool for " + name, choice.value, s.path, tool, "Implement " + name}
			return m.runCustomAction("create", nil, answers, s.path)
		} else if choice.value == "" {
			if s.action == "build" {
				m.customInput("Project directory")
			} else {
				m.customInput("Executable path")
			}
		} else if s.action == "build" || s.action == "add" {
			return m.customPathSelected(choice.value)
		} else if s.action == "remove" {
			s.name, s.stage = choice.value, "confirm"
		} else {
			return m.runCustomAction(s.action, []string{choice.value}, nil, "")
		}
	}
	return nil
}

func (m *model) customInput(field string) {
	m.customScreen.stage, m.customScreen.field = "input", field
	m.input, m.cursor = nil, 0
}

func (m *model) customPathSelected(path string) tea.Cmd {
	s := m.customScreen
	if s.action == "build" {
		return m.runCustomAction("build", []string{path}, nil, path)
	}
	s.path = path
	m.customInput("Unique server identifier")
	return nil
}

func (m *model) nextCustomOperation(action string, mutating bool) (context.Context, uint64) {
	s := m.customScreen
	if s.cancel != nil {
		s.cancel()
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.customSequence++
	s.cancel, s.operation, s.stage, s.action, s.mutating = cancel, m.customSequence, "running", action, mutating
	s.output, s.offset = "", 0
	return ctx, s.operation
}

func (m *model) loadCustomChoices() tea.Cmd {
	s := m.customScreen
	action := s.action
	ctx, operation := m.nextCustomOperation(action, false)
	roots := slices.Clone(m.customProjects)
	catalog, _ := m.toolManager.(customCatalog)
	return func() tea.Msg {
		var choices []customChoice
		if action == "build" || action == "add" {
			if cwd, err := os.Getwd(); err == nil {
				roots = append(roots, cwd)
			}
			for _, project := range customtools.DiscoverProjects(roots) {
				if action == "build" {
					choices = append(choices, customChoice{project, project})
					continue
				}
				exe, err := customtools.ProjectExecutable(project)
				if err == nil {
					if info, err := os.Stat(exe); err == nil && info.Mode().IsRegular() {
						choices = append(choices, customChoice{exe, exe})
					}
				}
			}
			choices = append(choices, customChoice{"Enter a path manually", ""})
			return customToolResult{operation: operation, stage: "select", choices: choices, err: ctx.Err()}
		}
		if catalog == nil {
			return customToolResult{operation: operation, err: errors.New("tool catalog unavailable")}
		}
		servers, err := catalog.CustomToolServers()
		if err != nil {
			return customToolResult{operation: operation, err: err}
		}
		var lines []string
		for _, name := range customtools.Names(servers) {
			choices = append(choices, customChoice{name, name})
			lines = append(lines, fmt.Sprintf("%s  %q", name, servers[name].Command))
		}
		if action == "list" || len(choices) == 0 {
			if len(lines) == 0 {
				lines = append(lines, "No registered custom servers.")
			}
			return customToolResult{operation: operation, stage: "result", output: strings.Join(lines, "\n"), err: ctx.Err()}
		}
		return customToolResult{operation: operation, stage: "select", choices: choices, err: ctx.Err()}
	}
}

// progressOutput bounds retained output and sends updates without blocking a build.
type progressOutput struct {
	bytes.Buffer
	events    chan tea.Msg
	operation uint64
}

func (w *progressOutput) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := max(0, maxDisplayRunes-w.Len()); remaining > 0 {
		chunk := p[:min(len(p), remaining)]
		_, _ = w.Buffer.Write(chunk)
		select {
		case w.events <- customToolProgress{w.operation, string(chunk)}:
		default:
		}
	}
	return n, nil
}

func (m *model) runCustomAction(action string, args, answers []string, path string) tea.Cmd {
	manager := m.toolManager
	if manager == nil {
		m.customScreen.stage, m.customScreen.failed, m.customScreen.output = "result", true, "Tool management unavailable."
		return nil
	}
	ctx, operation := m.nextCustomOperation(action, action == "add" || action == "remove" || action == "create")
	refresh, _ := m.runtime.(customRefresher)
	events := m.approval.events
	return func() tea.Msg {
		out := &progressOutput{events: events, operation: operation}
		i := 0
		prompt := func(string) (string, error) {
			if i >= len(answers) {
				return "", errors.New("project wizard incomplete")
			}
			v := answers[i]
			i++
			return v, nil
		}
		err := ctx.Err()
		if err == nil {
			err = manager.ManageTools(ctx, action, args, out, prompt)
		}
		if err == nil && (action == "add" || action == "remove") && refresh != nil {
			refreshCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			refreshErr := refresh.RefreshCustomTools(refreshCtx)
			cancel()
			if refreshErr != nil {
				err = fmt.Errorf("change saved, but runtime refresh failed: %w", refreshErr)
			}
		}
		if err == nil && action == "build" {
			exe, e := customtools.ProjectExecutable(path)
			if e != nil {
				err = e
			} else {
				_, _ = fmt.Fprintf(out, "\nExecutable: %s\n", exe)
			}
		}
		if err == nil && action == "create" {
			absolute, e := filepath.Abs(path)
			if e != nil {
				err = e
			} else {
				path = absolute
				_, _ = fmt.Fprintf(out, "\nProject: %s\nEdit the Go handler before building.\n", path)
			}
		}
		return customToolResult{operation: operation, stage: "result", output: out.String(), path: path, err: err}
	}
}

func (m *model) receiveCustomToolResult(event customToolResult) tea.Cmd {
	s := m.customScreen
	if s == nil || s.operation != event.operation {
		return nil
	}
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.stage, s.output, s.failed, s.choices, s.index, s.offset = event.stage, event.output, event.err != nil, event.choices, 0, 0
	if event.err != nil {
		s.stage = "result"
		s.output += "\n" + event.err.Error()
	}
	if event.path != "" && event.err == nil {
		s.project = event.path
		if s.action == "create" && !slices.Contains(m.customProjects, event.path) {
			m.customProjects = append(m.customProjects, event.path)
		}
	}
	return nil
}

func (m *model) openProjectEditor(path string) tea.Cmd {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		m.customScreen.output += "\nSet VISUAL or EDITOR to an editor executable."
		return nil
	}
	command, err := exec.LookPath(editor)
	if err != nil {
		m.customScreen.output += "\nConfigured editor executable was not found."
		return nil
	}
	file := filepath.Join(path, "tools", "example.go")
	if _, err := os.Stat(file); err != nil {
		file = filepath.Join(path, "main.go")
	}
	return tea.ExecProcess(exec.Command(command, file), func(err error) tea.Msg {
		return customEditorDone{err: err}
	})
}

var _ io.Writer = (*progressOutput)(nil)
