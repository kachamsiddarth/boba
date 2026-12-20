package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"boba/internal/app"
	"boba/internal/config"
	"boba/internal/radar/sidecar"
	"boba/internal/tui"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func newTUICommand(configPath, logLevel *string, lookup func(string) (string, bool)) *cobra.Command {
	var roots []string
	var entry, provider, modelDir string
	var radarContextBytes int
	command := &cobra.Command{
		Use: "tui", Short: "Open an interactive Boba conversation", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if radarContextBytes < 1 || radarContextBytes > app.MaxRadarContextBytes {
				return fmt.Errorf("--radar-context-bytes must be between 1 and %d", app.MaxRadarContextBytes)
			}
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
			var options []app.Option
			var radarErr error
			if len(roots) != 0 {
				radar, err := tuiRadarSidecar(entry, provider, modelDir)
				radarErr = err
				if radar != nil {
					options = append(options, app.WithRadarSidecar(radar))
					defer radar.Shutdown(context.Background())
				}
			}
			application, err := app.New(cfg, io.Discard, options...)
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
			settings.RadarContextBytes = radarContextBytes
			if cfg.Radar.EventsEnabled {
				file := *configPath
				settings.RadarEvents = func(ctx context.Context, args []string) (string, error) {
					return radarEventAction(ctx, cfg.Radar, file, args)
				}
			}
			if len(roots) != 0 {
				settings.RadarSetupError = radarErr
				settings.OpenRadar = func(ctx context.Context) (tui.Radar, error) {
					if radarErr != nil {
						return nil, radarErr
					}
					return application.NewRadarIndexer(ctx, roots)
				}
			}
			if cfg.LLM != nil {
				settings.Model, settings.Provider, settings.Timeout = cfg.LLM.Model, cfg.LLM.Provider, cfg.LLM.Timeout
				settings.ContextWindowTokens = cfg.LLM.ContextWindowTokens
				settings.ExportProviderCredential = getenv(cfg.LLM.APIKeyEnv)
			}
			providerEnv := ""
			if cfg.LLM != nil {
				providerEnv = cfg.LLM.APIKeyEnv
			}
			settings.Capsules = app.NewCapsuleService(providerEnv, settings.ExportProviderCredential).Execute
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
	command.Flags().StringArrayVar(&roots, "radar-root", nil, "Opt in to Radar with an absolute repository discovery root (repeatable)")
	command.Flags().StringVar(&entry, "radar-entry", "", "Use a compiled local Radar sidecar entrypoint for development")
	command.Flags().StringVar(&provider, "radar-provider", sidecar.ProviderOllama, "Local Radar embedding provider (ollama or transformers)")
	command.Flags().StringVar(&modelDir, "radar-model-dir", "", "Absolute local model directory for Transformers.js")
	command.Flags().IntVar(&radarContextBytes, "radar-context-bytes", app.DefaultRadarContextBytes, "Maximum bytes of pinned Radar context shared with the model per opted-in turn")
	return command
}

func tuiRadarSidecar(entry, provider, modelDir string) (*sidecar.Manager, error) {
	var command sidecar.Command
	var err error
	if entry != "" {
		entry, err = filepath.Abs(entry)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", sidecar.ErrEntrypoint, err)
		}
		command, err = sidecar.Development("", entry)
	} else {
		executable, execErr := os.Executable()
		if execErr != nil {
			return nil, fmt.Errorf("%w: %w", sidecar.ErrBundle, execErr)
		}
		command, err = sidecar.Bundled(executable)
	}
	if err != nil {
		return nil, err
	}
	command, err = command.WithKnowledge(sidecar.KnowledgeConfig{Provider: provider, ModelDir: modelDir})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", sidecar.ErrKnowledgeConfig, err)
	}
	return sidecar.New(sidecar.Config{Command: command, RequestTimeout: 55 * time.Second,
		Restart: sidecar.RestartPolicy{MaxRestarts: 2}})
}
