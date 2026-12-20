package app

import (
	"context"
	"fmt"
	"io"

	"boba/internal/config"
	"boba/internal/radar/events"
)

func recordRadarBuild(ctx context.Context, cfg config.Radar, capture events.CaptureOptions, action string, args []string, out io.Writer, run func(context.Context) error) error {
	if !cfg.EventsEnabled || action != "build" || len(args) != 1 {
		return run(ctx)
	}
	repo, ok := events.MatchRepository(cfg, args[0])
	if !ok {
		return run(ctx)
	}
	path, err := events.DefaultPath()
	if err != nil {
		fmt.Fprintln(out, "Radar could not record this build.")
		return run(ctx)
	}
	store, err := events.Open(ctx, path)
	if err != nil {
		fmt.Fprintln(out, "Radar could not record this build.")
		return run(ctx)
	}
	defer store.Close()
	on, err := store.ExecutionEnabled(ctx, cfg.ExecutionCollector)
	if err != nil {
		fmt.Fprintln(out, "Radar could not record this build.")
		return run(ctx)
	}
	if !on {
		return run(ctx)
	}
	capture.Warn = func(message string) { fmt.Fprintln(out, message) }
	return store.RecordCapturedExecution(ctx, repo, "BUILD", "boba tools build", capture, run)
}
