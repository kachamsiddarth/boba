package app

import (
	"context"
	"fmt"
	"io"
	"time"

	"boba/internal/agent"
	"boba/internal/config"
	"boba/internal/radar/events"
	"boba/internal/tools/projectexec"
)

func recordRadarBuild(ctx context.Context, cfg config.Radar, capture events.CaptureOptions, action string, args []string, out io.Writer, run func(context.Context) error) error {
	if !cfg.EventsEnabled || action != "build" || len(args) != 1 {
		return run(ctx)
	}
	capture.Warn = func(message string) { fmt.Fprintln(out, message) }
	return recordRadarExecution(ctx, cfg, args[0], "BUILD", "boba tools build", capture, run)
}

func (a *Application) recordAgentGo(providerKey string) projectexec.Recorder {
	return func(ctx context.Context, action, target string, run func(context.Context) error) (string, error) {
		var kind, command string
		switch action {
		case "test":
			kind, command = "TEST", "go test "+target
		case "build":
			kind, command = "BUILD", "go build "+target
		default:
			return "", run(ctx)
		}
		capture := a.radarCapture
		capture.ExecutionProfile = "agent_go"
		capture.ProviderKey = providerKey
		if key, ok := ctx.Value(childCredentialKey{}).(string); ok {
			capture.AdditionalProviderKey = key
		}
		capture.Warn = func(message string) { a.logger.WarnContext(ctx, message) }
		if invocation, ok := agent.ToolInvocationFromContext(ctx); ok {
			capture.Agent = &events.AgentExecution{
				RunID: invocation.RunID, Tool: invocation.Tool, CallFingerprint: invocation.CallFingerprint,
			}
		}
		var capsuleID string
		capture.OnCapsuleSaved = func(id string) { capsuleID = id }
		err := recordRadarExecution(ctx, a.radarEvents, a.root.Path(), kind, command, capture, run)
		return capsuleID, err
	}
}

func recordRadarExecution(ctx context.Context, cfg config.Radar, path, kind, command string, capture events.CaptureOptions, run func(context.Context) error) error {
	if !cfg.EventsEnabled {
		return run(ctx)
	}
	repo, ok := events.MatchRepository(cfg, path)
	if !ok {
		return run(ctx)
	}
	database, err := events.DefaultPath()
	if err != nil {
		capture.Warn("Radar could not open the execution store.")
		return run(ctx)
	}
	check := ctx
	if capture.ExecutionProfile == "agent_go" {
		var cancel context.CancelFunc
		check, cancel = context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
	}
	store, err := events.Open(check, database)
	if err != nil {
		capture.Warn("Radar could not open the execution store.")
		return run(ctx)
	}
	defer store.Close()
	on, err := store.ExecutionEnabled(check, cfg.ExecutionCollector)
	if err != nil {
		capture.Warn("Radar could not check execution collection.")
		return run(ctx)
	}
	if !on {
		return run(ctx)
	}
	return store.RecordCapturedExecution(ctx, repo, kind, command, capture, run)
}
