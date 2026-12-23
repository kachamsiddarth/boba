package main

import (
	"errors"
	"fmt"
	"strings"

	"boba/internal/app"
	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/sessions"

	"github.com/spf13/cobra"
)

func newRunCommand(configPath, logLevel *string, lookup func(string) (string, bool)) *cobra.Command {
	var sessionName string
	command := &cobra.Command{
		Use:   "run MESSAGE",
		Short: "Send one message to the configured model",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return err
			}
			if strings.TrimSpace(args[0]) == "" {
				return fmt.Errorf("message must not be empty")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			persistent := cmd.Flags().Changed("session")
			if persistent {
				if err := sessions.ValidateName(sessionName); err != nil {
					return err
				}
			}
			getenv, err := config.LoadDotEnv(".env", lookup)
			if err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, getenv, *logLevel)
			if err != nil {
				return err
			}
			var store sessions.Store
			if persistent {
				var closeStore func() error
				store, closeStore, err = app.OpenSessions(cmd.Context(), cfg, false)
				if errors.Is(err, sessions.ErrMissingDatabase) {
					return sessions.ErrNotFound
				}
				if err != nil {
					return err
				}
				defer closeStore()
			}
			application, err := app.New(cfg, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			approval := approvalForTerminal(cmd.InOrStdin(), cmd.ErrOrStderr())
			defer approval.Close()
			service, err := application.BuildRunServiceContext(cmd.Context(), cfg.LLM, getenv, nil, approval)
			if err != nil {
				return err
			}
			defer service.Close()
			var response llm.Response
			if persistent {
				response, err = service.RunSession(cmd.Context(), store, sessionName, args[0])
			} else {
				response, err = service.Run(cmd.Context(), args[0])
			}
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), response.Message.Content)
			return err
		},
	}
	command.Flags().StringVar(&sessionName, "session", "", "Continue an existing named session")
	return command
}
