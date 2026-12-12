// Package app constructs and owns application dependencies independently of the CLI.
package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"boba/internal/config"
)

// Version identifies an unreleased development build.
const Version = "dev"

type Application struct {
	logger *slog.Logger
}

// New is the composition point for application dependencies. It does not change
// the process-wide default logger or create files.
func New(cfg config.Config, logOutput io.Writer) (*Application, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if logOutput == nil {
		return nil, fmt.Errorf("log output is required")
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.Logging.Level)); err != nil {
		return nil, fmt.Errorf("invalid logging level")
	}
	logger := slog.New(slog.NewJSONHandler(logOutput, &slog.HandlerOptions{Level: level}))
	return &Application{logger: logger}, nil
}

func (a *Application) Version(ctx context.Context) string {
	a.logger.DebugContext(ctx, "version requested", "version", Version)
	return Version
}
