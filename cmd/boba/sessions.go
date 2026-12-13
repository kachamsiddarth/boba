package main

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"boba/internal/app"
	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/sessions"

	"github.com/spf13/cobra"
)

func newSessionsCommand(configPath, logLevel *string, lookup func(string) (string, bool)) *cobra.Command {
	root := &cobra.Command{Use: "sessions", Short: "Manage local conversation sessions"}
	var confirm bool
	for _, action := range []struct {
		use, description string
		argc             int
		create           bool
	}{
		{"new NAME", "Create a named session", 1, true},
		{"list", "List local sessions", 0, false},
		{"show NAME", "Show a session transcript", 1, false},
		{"delete NAME", "Delete a session and its messages", 1, false},
	} {
		command := &cobra.Command{Use: action.use, Short: action.description, Args: cobra.ExactArgs(action.argc)}
		command.RunE = func(cmd *cobra.Command, args []string) error {
			if command.Name() == "delete" && !confirm {
				return errors.New("session deletion requires --yes")
			}
			if len(args) > 0 {
				if err := sessions.ValidateName(args[0]); err != nil {
					return err
				}
			}
			getenv := func(name string) string {
				if lookup == nil {
					return ""
				}
				v, present := lookup(name)
				if !present {
					return ""
				}
				return v
			}
			cfg, err := config.Load(*configPath, getenv, *logLevel)
			if err != nil {
				return err
			}
			store, closeStore, err := app.OpenSessions(cmd.Context(), cfg, action.create)
			if errors.Is(err, sessions.ErrMissingDatabase) {
				if command.Name() == "list" {
					_, err := fmt.Fprintln(cmd.OutOrStdout(), "No sessions.")
					return err
				}
				return sessions.ErrNotFound
			}
			if err != nil {
				return err
			}
			defer closeStore()
			return executeSessionCommand(cmd, store, args)
		}
		if command.Name() == "delete" {
			command.Flags().BoolVar(&confirm, "yes", false, "Confirm deletion of this session")
		}
		root.AddCommand(command)
	}
	return root
}

func executeSessionCommand(cmd *cobra.Command, store sessions.Store, args []string) error {
	ctx, out := cmd.Context(), cmd.OutOrStdout()
	switch cmd.Name() {
	case "new":
		session, err := store.Create(ctx, args[0])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "Created session %s\n", session.Name)
		return err
	case "list":
		items, err := store.List(ctx)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			_, err = fmt.Fprintln(out, "No sessions.")
			return err
		}
		for _, item := range items {
			if _, err := fmt.Fprintf(out, "%s\tcreated %s\tupdated %s\n", item.Name, item.CreatedAt.Format(time.RFC3339), item.UpdatedAt.Format(time.RFC3339)); err != nil {
				return err
			}
		}
		return nil
	case "show":
		session, messages, err := store.Load(ctx, args[0])
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "Session %s (%d messages)\n", session.Name, len(messages)); err != nil {
			return err
		}
		return showMessages(out, messages)
	case "delete":
		if err := store.Delete(ctx, args[0]); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "Deleted session %s\n", args[0])
		return err
	default:
		return errors.New("unexpected session command")
	}
}

func showMessages(out io.Writer, messages []llm.Message) error {
	for _, m := range messages {
		if m.Role == llm.RoleTool {
			if _, err := fmt.Fprintf(out, "tool %s (%s): %s\n", strconv.QuoteToASCII(m.ToolName), strconv.QuoteToASCII(m.ToolCallID), strconv.QuoteToASCII(m.Content)); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(out, "%s: %s\n", m.Role, strconv.QuoteToASCII(m.Content)); err != nil {
			return err
		}
		for _, call := range m.ToolCalls {
			if _, err := fmt.Fprintf(out, "  calls %s (%s): %s\n", strconv.QuoteToASCII(call.Name), strconv.QuoteToASCII(call.ID), strconv.QuoteToASCII(string(call.Arguments))); err != nil {
				return err
			}
		}
	}
	return nil
}
