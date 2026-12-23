package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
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
		Example: "  boba --config configs/boba.yaml tui",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if radarContextBytes < 1 || radarContextBytes > app.MaxRadarContextBytes {
				return fmt.Errorf("--radar-context-bytes must be between 1 and %d", app.MaxRadarContextBytes)
			}
			in, inOK := cmd.InOrStdin().(*os.File)
			out, outOK := cmd.OutOrStdout().(*os.File)
			if !inOK || !outOK || !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) {
				return fmt.Errorf("TUI terminal setup failed. boba tui requires an interactive terminal. Run it directly without piping or redirecting input or output")
			}
			getenv, err := config.LoadDotEnv(".env", lookup)
			if err != nil {
				return fmt.Errorf("load TUI environment: %w", err)
			}
			cfg, err := config.Load(*configPath, getenv, *logLevel)
			if err != nil {
				return fmt.Errorf("load TUI configuration: %w", err)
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
			var logs io.Writer = io.Discard
			if strings.EqualFold(cfg.Logging.Level, "debug") {
				diagnostics := &tuiProviderLog{}
				logs = diagnostics
				defer diagnostics.flush(cmd.ErrOrStderr())
			}
			application, err := app.New(cfg, logs, options...)
			if err != nil {
				return fmt.Errorf("initialize TUI application: %w", err)
			}
			approval := tui.NewApproval(approvalTimeout)
			service, startupErr := application.BuildRunServiceContext(cmd.Context(), cfg.LLM, getenv, nil, approval)
			if service != nil {
				defer service.Close()
			}
			workspace, err := cfg.Workspace.ResolveRoot()
			if err != nil {
				return fmt.Errorf("resolve TUI workspace: %w", err)
			}
			settings := tui.Settings{Workspace: workspace, LogLevel: cfg.Logging.Level, ContextEnabled: cfg.Context != nil, OpenBrowser: openBrowser}
			settings.ASCII = getenv("BOBA_TUI_ASCII") == "1"
			settings.AgentTrace = cfg.Radar.AgentTracesEnabled || (cfg.Agents != nil && cfg.Agents.Dispatch != nil)
			settings.SkillActivity = cfg.Skills.Enabled
			settings.MCPActivity = cfg.MCP.Enabled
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
			providerEnv := ""
			if active := application.OrchestratorLLM(cfg.LLM); active != nil {
				settings.Model, settings.Provider, settings.Timeout = active.Model, active.Provider, active.Timeout
				settings.ContextWindowTokens = active.ContextWindowTokens
				providerEnv = active.APIKeyEnv
				settings.ExportProviderCredential = getenv(providerEnv)
			}
			settings.Capsules = app.NewCapsuleService(providerEnv, settings.ExportProviderCredential).Execute
			if cfg.Context != nil {
				settings.ContextBudget = cfg.Context.TokenBudget
				settings.ContextReserve = cfg.Context.ResponseTokenReserve
			}
			if service == nil {
				if startupErr != nil {
					startupErr = fmt.Errorf("initialize TUI chat: %w", startupErr)
				}
				return tui.Run(cmd.Context(), in, out, nil, settings, approval, startupErr, application)
			}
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
