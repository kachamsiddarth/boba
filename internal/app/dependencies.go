// Package app constructs and owns application dependencies independently of the CLI.
package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"boba/internal/config"
	"boba/internal/llm"
	"boba/internal/llm/adapters/openai_compatible"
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

// BuildRunService is the only composition point for concrete provider adapters.
// Version/help never call this method and therefore never read API credentials.
func (a *Application) BuildRunService(cfg *config.LLM, getenv func(string) string, httpClient *http.Client) (*RunService, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	var apiKey string
	if getenv != nil {
		apiKey = getenv(cfg.APIKeyEnv)
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("%w: set environment variable %s", llm.ErrAuthentication, cfg.APIKeyEnv)
	}
	timeout, err := time.ParseDuration(cfg.Timeout)
	if err != nil {
		return nil, fmt.Errorf("invalid llm.timeout")
	}
	provider, err := openai_compatible.NewClient(openai_compatible.Config{
		BaseURL: cfg.BaseURL, Model: cfg.Model, APIKey: apiKey, Timeout: timeout,
	}, httpClient)
	if err != nil {
		return nil, err
	}
	return NewRunService(provider, cfg.Model, a.logger)
}
