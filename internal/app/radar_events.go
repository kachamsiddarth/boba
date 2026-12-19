package app

import (
	"context"
	"fmt"
	"io"

	"boba/internal/config"
	"boba/internal/radar/events"
)

func recordRadarBuild(ctx context.Context, cfg config.Radar, action string, args []string, out io.Writer, run func() error) error {
	if !cfg.EventsEnabled || action != "build" || len(args) != 1 {
		return run()
	}
	repo, ok := events.MatchRepository(cfg, args[0])
	if !ok {
		return run()
	}
	path, err := events.DefaultPath()
	if err != nil {
		fmt.Fprintln(out, "Radar could not record this build.")
		return run()
	}
	store, err := events.Open(ctx, path)
	if err != nil {
		fmt.Fprintln(out, "Radar could not record this build.")
		return run()
	}
	defer store.Close()
	on, err := store.ExecutionEnabled(ctx, cfg.ExecutionCollector)
	if err != nil {
		fmt.Fprintln(out, "Radar could not record this build.")
		return run()
	}
	if !on {
		return run()
	}
	var ran bool
	var buildErr error
	err = store.RecordExecution(ctx, repo, "BUILD", "boba tools build", func() error {
		ran = true
		buildErr = run()
		return buildErr
	})
	if !ran {
		fmt.Fprintln(out, "Radar could not record this build.")
		return run()
	}
	if err != nil && buildErr == nil {
		fmt.Fprintln(out, "Radar could not record the build outcome.")
	}
	return buildErr
}
