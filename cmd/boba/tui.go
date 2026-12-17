package main

import (
	"fmt"
	"io"
	"os"

	"boba/internal/app"
	"boba/internal/config"
	"boba/internal/tui"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func newTUICommand(configPath, logLevel *string, lookup func(string) (string, bool)) *cobra.Command {
	return &cobra.Command{
		Use: "tui", Short: "Open an interactive Boba conversation", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in, inOK := cmd.InOrStdin().(*os.File)
			out, outOK := cmd.OutOrStdout().(*os.File)
			if !inOK || !outOK || !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) {
				return fmt.Errorf("boba tui requires an interactive terminal")
			}
			getenv, err := config.LoadDotEnv(".env", lookup)
			if err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, getenv, *logLevel)
			if err != nil {
				return err
			}
			// Keep application logs from writing over the active terminal screen.
			application, err := app.New(cfg, io.Discard)
			if err != nil {
				return err
			}
			approval := tui.NewApproval(approvalTimeout)
			service, startupErr := application.BuildRunService(cfg.LLM, getenv, nil, approval)
			workspace, err := cfg.Workspace.ResolveRoot()
			if err != nil {
				return err
			}
			settings := tui.Settings{Workspace: workspace, LogLevel: cfg.Logging.Level, ContextEnabled: cfg.Context != nil, OpenBrowser: openBrowser}
			if cfg.LLM != nil {
				settings.Model, settings.Provider, settings.Timeout = cfg.LLM.Model, cfg.LLM.Provider, cfg.LLM.Timeout
				settings.ContextWindowTokens = cfg.LLM.ContextWindowTokens
				settings.ExportProviderCredential = getenv(cfg.LLM.APIKeyEnv)
			}
			if cfg.Context != nil {
				settings.ContextBudget = cfg.Context.TokenBudget
				settings.ContextReserve = cfg.Context.ResponseTokenReserve
			}
			if service == nil {
				return tui.Run(cmd.Context(), in, out, nil, settings, approval, startupErr, application)
			}
			defer service.Close()
			return tui.Run(cmd.Context(), in, out, service, settings, approval, startupErr, application)
		},
	}
}
