package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"boba/internal/app"
	"boba/internal/config"
	"boba/internal/permissions"
	"github.com/spf13/cobra"
)

func addRadarCapsuleCommands(root *cobra.Command, load func() (config.Config, error)) {
	run := func(cmd *cobra.Command, req app.CapsuleRequest, yes bool) (app.CapsuleResponse, error) {
		cfg, err := load()
		if err != nil {
			return app.CapsuleResponse{}, err
		}
		env := ""
		if cfg.LLM != nil {
			env = cfg.LLM.APIKeyEnv
		}
		service := app.NewCapsuleService(env, os.Getenv(env))
		result, err := service.Execute(cmd.Context(), req)
		if err != nil || result.Confirmation == nil {
			return result, err
		}
		if !yes {
			consent := approvalForTerminal(cmd.InOrStdin(), cmd.ErrOrStderr())
			prompt, cancel := context.WithTimeout(cmd.Context(), approvalTimeout)
			defer cancel()
			intent := result.Confirmation
			outcome, err := consent.confirm(prompt, fmt.Sprintf("%s capsule %s (%s → %s)? [y/N]: ",
				intent.Action, intent.ID, intent.From, intent.To))
			if err != nil {
				return app.CapsuleResponse{}, err
			}
			if outcome != permissions.Approved {
				return app.CapsuleResponse{}, errors.New("capsule change requires interactive confirmation or --yes")
			}
		}
		req.Confirmation = result.Confirmation
		return service.Execute(cmd.Context(), req)
	}

	req := app.CapsuleRequest{Action: "list"}
	list := &cobra.Command{Use: "capsules", Short: "List local Bug Capsules", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := run(cmd, req, false)
			if err != nil {
				return err
			}
			return printCapsulePage(cmd, result.Summaries, "capsules", result.Next, "offset")
		}}
	list.Flags().StringVar(&req.Repository, "repo", "", "Filter by exact Radar repository ID")
	list.Flags().StringVar(&req.Status, "status", "", "Filter by capsule status")
	list.Flags().IntVar(&req.Limit, "limit", 20, "Maximum items per page (1–50)")
	list.Flags().IntVar(&req.Offset, "offset", 0, "Number of matching capsules to skip")

	capsule := &cobra.Command{Use: "capsule <id>", Short: "Inspect or manage a local Bug Capsule", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := run(cmd, app.CapsuleRequest{Action: "detail", ID: args[0]}, false)
			if err != nil {
				return err
			}
			return printCapsuleJSON(cmd, result.Details)
		}}
	for _, action := range []string{"executions", "relationships", "history"} {
		query := app.CapsuleRequest{Action: action}
		cursor := "before"
		if action == "history" {
			cursor = "after"
		}
		child := &cobra.Command{Use: action + " <id>", Short: "Show capsule " + action, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				request := query
				request.ID = args[0]
				result, err := run(cmd, request, false)
				if err != nil {
					return err
				}
				switch action {
				case "executions":
					return printCapsulePage(cmd, result.Executions, action, result.Next, cursor)
				case "relationships":
					return printCapsulePage(cmd, result.Relationships, action, result.Next, cursor)
				default:
					return printCapsulePage(cmd, result.History, action, result.Next, cursor)
				}
			}}
		child.Flags().IntVar(&query.Limit, "limit", 20, "Maximum items per page (1–50)")
		child.Flags().Int64Var(&query.Cursor, cursor, 0, "Cursor from the previous page")
		capsule.AddCommand(child)
	}

	output := app.CapsuleRequest{Action: "output"}
	var full bool
	outputCommand := &cobra.Command{Use: "output <id>", Short: "Read the original captured stdout and stderr", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := output
			request.ID = args[0]
			if full {
				request.OutputBytes = -1
			}
			result, err := run(cmd, request, false)
			if err != nil {
				return err
			}
			for _, stream := range result.Output {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s (capture truncated: %t, redacted: %t)\n", stream.Stream, stream.Truncated, stream.Redacted); err != nil {
					return err
				}
				text := stream.Text
				if stream.Missing {
					text = "(capture unavailable)"
				} else if text == "" {
					text = "(no output at this offset)"
				}
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), text); err != nil {
					return err
				}
				if stream.NextOffset > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "More %s with --stream %s --offset %d, or use --full.\n", stream.Stream, stream.Stream, stream.NextOffset)
				}
			}
			return nil
		}}
	outputCommand.Flags().StringVar(&output.Stream, "stream", "", "Choose stdout or stderr")
	outputCommand.Flags().IntVar(&output.Offset, "offset", 0, "Display byte offset within each selected stream")
	outputCommand.Flags().BoolVar(&full, "full", false, "Show all retained output from the selected offset")
	capsule.AddCommand(outputCommand)

	for _, action := range []string{"investigate", "resolve", "dismiss", "reopen"} {
		var note string
		var yes bool
		child := &cobra.Command{Use: action + " <id>", Short: "Explicitly " + action + " a Bug Capsule", Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				result, err := run(cmd, app.CapsuleRequest{Action: action, ID: args[0], Note: note}, yes)
				if err != nil {
					return err
				}
				if result.RefreshUnavailable {
					fmt.Fprintln(cmd.ErrOrStderr(), "Lifecycle change saved. Refresh the capsule to see its details.")
				}
				return printCapsuleJSON(cmd, struct {
					Status  string
					Details *app.CapsuleDetails
				}{string(result.ChangedTo), result.Details})
			}}
		child.Flags().StringVar(&note, "note", "", "Optional note to keep in capsule history")
		if action == "resolve" || action == "dismiss" {
			child.Flags().BoolVar(&yes, "yes", false, "Explicitly confirm this lifecycle change")
		}
		capsule.AddCommand(child)
	}
	root.AddCommand(list, capsule)
}

func printCapsuleJSON(cmd *cobra.Command, value any) error {
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func printCapsulePage[T any](cmd *cobra.Command, rows []T, name string, next int64, cursor string) error {
	if len(rows) == 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "No %s matched the query.\n", name)
	}
	if next != 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "Next page: --%s %d\n", cursor, next)
	}
	return printCapsuleJSON(cmd, rows)
}
