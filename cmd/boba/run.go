package main

import (
	"fmt"
	"strings"

	"boba/internal/app"
	"boba/internal/config"

	"github.com/spf13/cobra"
)

func newRunCommand(configPath, logLevel *string, lookup func(string) (string, bool)) *cobra.Command {
	return &cobra.Command{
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
			getenv, err := config.LoadDotEnv(".env", lookup)
			if err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, getenv, *logLevel)
			if err != nil {
				return err
			}
			application, err := app.New(cfg, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			approval := approvalForTerminal(cmd.InOrStdin(), cmd.ErrOrStderr())
			defer approval.Close()
			service, err := application.BuildRunService(cfg.LLM, getenv, nil, approval)
			if err != nil {
				return err
			}
			response, err := service.Run(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), response.Message.Content)
			return err
		},
	}
}
