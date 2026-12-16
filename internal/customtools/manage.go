package customtools

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"boba/internal/llm"
)

// Wizard collects the same answers for terminal and interactive interfaces.
type Wizard struct{ Answers []string }

func (w *Wizard) Question() string {
	questions := []string{"Project name", "Description", "Language (go)", "New output directory", "Tool name", "Required capability"}
	if len(w.Answers) >= len(questions) {
		return ""
	}
	return questions[len(w.Answers)]
}

func (w *Wizard) Answer(value string) { w.Answers = append(w.Answers, strings.TrimSpace(value)) }

func (w *Wizard) Finish() error {
	if len(w.Answers) != 6 {
		return errors.New("project wizard is incomplete")
	}
	a := w.Answers
	return Create(Project{Name: a[0], Description: a[1], Language: strings.ToLower(a[2]), Directory: a[3], Tool: a[4], Capability: a[5]})
}

// Manage is shared by CLI and TUI. Prompt is required only for project creation.
func Manage(ctx context.Context, store Store, builtins []llm.ToolDefinition, action string, args []string, out io.Writer, prompt func(string) (string, error)) error {
	switch action {
	case "", "list":
		if len(args) != 0 {
			return errors.New("list accepts no arguments")
		}
		for _, tool := range builtins {
			if _, err := fmt.Fprintln(out, tool.Name, "(registered)"); err != nil {
				return err
			}
		}
		entries, err := store.Load()
		if err != nil {
			return err
		}
		for _, name := range Names(entries) {
			if _, err := fmt.Fprintln(out, name, "(custom server)"); err != nil {
				return err
			}
		}
		return nil
	case "create":
		if len(args) != 0 || prompt == nil {
			return errors.New("create requires an interactive project wizard")
		}
		var wizard Wizard
		for wizard.Question() != "" {
			answer, err := prompt(wizard.Question())
			if err != nil {
				return err
			}
			wizard.Answer(answer)
		}
		if err := wizard.Finish(); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "Starter project created. Implement the tool before use.")
		return err
	case "build":
		if len(args) != 1 {
			return errors.New("build requires a project directory")
		}
		return Build(ctx, args[0], out)
	case "add":
		if len(args) < 1 {
			return errors.New("add requires a server name and --command")
		}
		name := args[0]
		flags := flag.NewFlagSet("add", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		command := flags.String("command", "", "absolute executable path")
		timeout := flags.String("timeout", "10s", "tool timeout")
		var env, arguments repeated
		flags.Var(&env, "env", "destination=SOURCE_ENV")
		flags.Var(&arguments, "arg", "process argument")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 {
			return errors.New("invalid add flags")
		}
		absolute, err := filepath.Abs(*command)
		if err != nil || *command == "" {
			return errors.New("command is required")
		}
		absolute, err = filepath.EvalSymlinks(absolute)
		if err != nil {
			return errors.New("command must identify an existing executable")
		}
		entry := ServerConfig{Command: absolute, Timeout: *timeout, Args: arguments, Env: map[string]string{}}
		for _, pair := range env {
			key, ref, ok := strings.Cut(pair, "=")
			if !ok || entry.Env[key] != "" {
				return errors.New("invalid environment reference")
			}
			entry.Env[key] = ref
		}
		if err := store.Update(name, &entry); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, "Registered", name)
		return err
	case "remove":
		if len(args) != 1 {
			return errors.New("remove requires a server name")
		}
		if err := store.Update(args[0], nil); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "Removed", args[0])
		return err
	case "inspect", "test":
		if len(args) != 1 || !ValidName(args[0]) {
			return errors.New("inspect and test require a valid server name")
		}
		entries, err := store.Load()
		if err != nil {
			return err
		}
		cfg, ok := entries[args[0]]
		if !ok {
			return errors.New("custom server not registered")
		}
		server, err := Start(ctx, args[0], cfg)
		if err != nil {
			return err
		}
		defer server.Close()
		if _, err := fmt.Fprintf(out, "Server %s\nExecutable: %q\nStatus: initialized\n", args[0], cfg.Command); err != nil {
			return err
		}
		if action == "test" {
			for _, tool := range server.Tools {
				if _, err := fmt.Fprintln(out, tool.Name()); err != nil {
					return err
				}
			}
			_, err = fmt.Fprintf(out, "Server initialized with %d tools.\n", len(server.Tools))
			return err
		}
		for _, tool := range server.Tools {
			data, err := json.Marshal(struct {
				Name, Description string
				Schema            json.RawMessage
			}{tool.Name(), tool.Description(), tool.InputSchema()})
			if err != nil {
				return err
			}
			if _, err = fmt.Fprintln(out, string(data), "(requires approval by default)"); err != nil {
				return err
			}
		}
		return nil
	default:
		return errors.New("unknown tool management command")
	}
}

type repeated []string

func (r *repeated) String() string         { return "" }
func (r *repeated) Set(value string) error { *r = append(*r, value); return nil }
