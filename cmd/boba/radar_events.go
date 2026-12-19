package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"boba/internal/config"
	"boba/internal/radar/events"
	"github.com/spf13/cobra"
)

func newRadarEventCommand(configPath *string) *cobra.Command {
	root := &cobra.Command{Use: "radar", Short: "Monitor local engineering events", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	load := func() (config.Radar, error) {
		cfg, err := config.Load(*configPath, nil, "")
		return cfg.Radar, err
	}
	var detach bool
	start := &cobra.Command{Use: "start", Short: "Run the local monitor until stopped", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			if !cfg.EventsEnabled {
				return errors.New("enable radar.events_enabled in the explicit configuration")
			}
			if detach {
				message, err := radarEventAction(cmd.Context(), cfg, *configPath, []string{"start"})
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), message)
				return err
			}
			path, err := events.DefaultPath()
			if err != nil {
				return err
			}
			store, err := events.Open(cmd.Context(), path)
			if err != nil {
				return err
			}
			defer store.Close()
			return store.Serve(cmd.Context(), cfg)
		}}
	start.Flags().BoolVar(&detach, "detach", false, "Launch the monitor as a separate process")
	root.AddCommand(start)
	root.AddCommand(&cobra.Command{Use: "test <configured-checkout>", Short: "Run Go tests in a trusted configured checkout and record the outcome", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			repo, ok := events.MatchRepository(cfg, args[0])
			if !cfg.EventsEnabled || !ok {
				return errors.New("select a configured Radar event checkout")
			}
			path, err := events.DefaultPath()
			if err != nil {
				return err
			}
			store, err := events.Open(cmd.Context(), path)
			if err != nil {
				return err
			}
			defer store.Close()
			ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Minute)
			defer cancel()
			enabled, err := store.ExecutionEnabled(ctx, cfg.ExecutionCollector)
			if err != nil {
				return err
			}
			run := func() error { return events.RunGoTests(ctx, repo, cmd.OutOrStdout()) }
			if !enabled {
				return run()
			}
			return store.RecordExecution(ctx, repo, "TEST", "go test ./...", run)
		}})
	for _, action := range []string{"repos", "status", "health", "stop", "pause", "resume", "events", "findings", "finding", "resolve", "dismiss", "git-on", "git-off", "execution-on", "execution-off"} {
		root.AddCommand(&cobra.Command{Use: action, Short: "Radar event " + action,
			RunE: func(cmd *cobra.Command, args []string) error {
				cfg, err := load()
				if err != nil {
					return err
				}
				text, err := events.Action(cmd.Context(), cfg, append([]string{action}, args...))
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), text)
				if err == nil && text == "[]" {
					switch action {
					case "repos":
						fmt.Fprintln(cmd.ErrOrStderr(), "No Radar repositories matched the query.")
					case "events", "findings":
						fmt.Fprintf(cmd.ErrOrStderr(), "No Radar %s matched the query. Use radar health to check collection.\n", action)
					}
				}
				return err
			}})
	}
	return root
}

func startRadarMonitor(configPath string) error {
	executable, err := os.Executable()
	if err != nil {
		return errors.New("Radar monitor needs the Boba executable")
	}
	file, err := filepath.Abs(configPath)
	if err != nil || configPath == "" {
		return errors.New("Radar monitor needs an explicit configuration file")
	}
	cmd := exec.Command(executable, "--config", file, "radar", "start")
	cmd.Dir = filepath.Dir(file)
	for _, key := range []string{"PATH", "APPDATA", "LOCALAPPDATA", "SystemRoot", "TEMP", "TMP", "TMPDIR", "HOME", "XDG_CONFIG_HOME", "USERPROFILE"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	detachRadar(cmd)
	if cmd.Start() != nil {
		return errors.New("could not launch the Radar monitor")
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func radarEventAction(ctx context.Context, cfg config.Radar, path string, args []string) (string, error) {
	if len(args) == 1 && args[0] == "start" {
		database, err := events.DefaultPath()
		if err != nil {
			return "", err
		}
		store, err := events.Open(ctx, database)
		if err != nil {
			return "", err
		}
		health, err := store.Health(ctx)
		store.Close()
		if err != nil {
			return "", err
		}
		if health.Running {
			return "Radar monitor is already running.", nil
		}
		if err := startRadarMonitor(path); err != nil {
			return "", err
		}
		return "Monitor launch requested. Check /radar monitor status for its heartbeat.", nil
	}
	return events.Action(ctx, cfg, args)
}
