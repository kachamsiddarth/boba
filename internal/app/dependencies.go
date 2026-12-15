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

	"boba/internal/agent"
	"boba/internal/authflow"
	"boba/internal/config"
	"boba/internal/contextwindow"
	"boba/internal/credentials"
	"boba/internal/integrations"
	"boba/internal/integrations/github"
	"boba/internal/llm"
	"boba/internal/llm/adapters/openai_compatible"
	"boba/internal/permissions"
	"boba/internal/tools"
	"boba/internal/tools/calculator"
	"boba/internal/tools/filesystem"
	gittools "boba/internal/tools/git"
	"boba/internal/workspace"
)

// Version identifies an unreleased development build.
const Version = "dev"

type Application struct {
	logger            *slog.Logger
	workspace         config.Workspace
	root              *workspace.Root
	policy            *permissions.Policy
	selector          agent.ContextSelector
	githubConfig      config.GitHub
	githubCredentials github.CredentialProvider
	githubTransport   http.RoundTripper
}

type Option func(*Application)

// WithGitHubCredentials supplies a local profile resolver and an optional
// trusted HTTP transport dedicated to GitHub.
func WithGitHubCredentials(provider github.CredentialProvider, transport http.RoundTripper) Option {
	return func(a *Application) {
		a.githubCredentials = provider
		a.githubTransport = transport
	}
}

// New is the composition point for application dependencies. It does not change
// the process-wide default logger or create files.
func New(cfg config.Config, logOutput io.Writer, options ...Option) (*Application, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	rules := permissions.Config{Tools: map[string]permissions.Decision{
		"calculator":     permissions.Allow,
		"list_directory": permissions.Allow,
		"read_file":      permissions.Allow,
		"search_files":   permissions.Allow,
		"file_info":      permissions.Allow,
		"git_status":     permissions.Allow,
		"git_log":        permissions.Allow,
		"git_diff":       permissions.Allow,
		"git_branches":   permissions.Allow,
	}}
	if cfg.Permissions != nil {
		rules = *cfg.Permissions
	} else if cfg.Integrations.GitHub.UsesProjectApp() {
		rules.Tools["github_list_repositories"] = permissions.RequireApproval
		rules.Tools["github_list_issues"] = permissions.RequireApproval
		rules.Tools["github_list_pull_requests"] = permissions.RequireApproval
	}
	policy, err := permissions.NewPolicy(rules)
	if err != nil {
		return nil, err
	}
	path, err := cfg.Workspace.ResolveRoot()
	if err != nil {
		return nil, err
	}
	var root *workspace.Root
	if path != "" {
		root, err = workspace.New(path)
		if err != nil {
			return nil, err
		}
	}
	if logOutput == nil {
		return nil, fmt.Errorf("log output is required")
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.Logging.Level)); err != nil {
		return nil, fmt.Errorf("invalid logging level")
	}
	logger := slog.New(slog.NewJSONHandler(logOutput, &slog.HandlerOptions{Level: level}))
	var selector agent.ContextSelector
	if cfg.Context != nil {
		window, err := contextwindow.New(cfg.Context.TokenBudget, cfg.Context.ResponseTokenReserve, contextwindow.ByteEstimator{})
		if err != nil {
			return nil, err
		}
		selector = window
	}
	a := &Application{logger: logger, workspace: cfg.Workspace, root: root, policy: policy, selector: selector, githubConfig: cfg.Integrations.GitHub}
	for _, option := range options {
		option(a)
	}
	return a, nil
}

func (a *Application) Version(ctx context.Context) string {
	a.logger.DebugContext(ctx, "version requested", "version", Version)
	return Version
}

// BuildRunService is the only composition point for concrete provider adapters.
// Version/help never call this method and therefore never read API credentials.
func (a *Application) BuildRunService(cfg *config.LLM, getenv func(string) string, httpClient *http.Client, approval permissions.ApprovalHandler) (*RunService, error) {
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
	return a.newWorkspaceRunService(provider, cfg.Model, approval)
}

func (a *Application) newWorkspaceRunService(provider llm.Provider, model string, approval permissions.ApprovalHandler) (*RunService, error) {
	registry := tools.NewRegistry()
	builtins := []tools.Tool{calculator.Tool{}}
	if a.workspace.Filesystem.Enabled {
		builtins = append(builtins, filesystem.NewTools(a.root)...)
	}
	if a.workspace.Git.Enabled {
		queries, err := gittools.NewTools(a.root)
		if err != nil {
			return nil, err
		}
		builtins = append(builtins, queries...)
	}
	for _, tool := range builtins {
		if err := registry.Register(tool); err != nil {
			return nil, fmt.Errorf("register %s: %w", tool.Name(), err)
		}
	}
	manager, err := a.startIntegrations(registry)
	if err != nil {
		return nil, err
	}
	service, err := newRunService(provider, model, a.logger, registry, tools.Authorization{
		Policy: a.policy, Approval: approval, Preview: a.previewForRegistry(registry),
	}, agent.WithContextSelector(a.selector))
	if err != nil {
		if closeErr := manager.Close(); closeErr != nil {
			a.logger.Warn("integration cleanup failed")
		}
		return nil, err
	}
	service.integrations = manager
	return service, nil
}

func (a *Application) startIntegrations(registry *tools.Registry) (*integrations.Manager, error) {
	cfg := a.githubConfig
	if !cfg.Enabled {
		return nil, nil
	}
	profile := cfg.ProfileName()
	provider := a.githubCredentials
	if provider == nil {
		store, err := credentials.OpenLocal()
		if err != nil {
			a.logger.Warn("GitHub tools unavailable", "profile", profile, "reason", github.CredentialDiagnostic(err))
			return nil, nil
		}
		local, err := github.NewLocalCredentials(cfg.EffectiveClientID(), store)
		if err != nil {
			a.logger.Warn("GitHub tools unavailable", "profile", profile, "reason", github.CredentialDiagnostic(err))
			return nil, nil
		}
		if coordinator, err := authflow.NewProjectRefreshCoordinator(cfg.EffectiveClientID(), store); err == nil {
			local = local.WithRefresh(coordinator)
		}
		provider = local
	}
	source, err := provider.Source(profile)
	if err != nil || source == nil {
		a.logger.Warn("GitHub tools unavailable", "profile", profile, "reason", github.CredentialDiagnostic(err))
		return nil, nil
	}
	integration, err := github.New(profile, source, a.githubTransport, a.logger)
	if err != nil {
		return nil, err
	}
	return integrations.Start(registry, integration)
}
