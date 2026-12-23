// Package app constructs and owns application dependencies independently of the CLI.
package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"boba/internal/agent"
	"boba/internal/config"
	"boba/internal/contextwindow"
	"boba/internal/customtools"
	"boba/internal/integrations"
	"boba/internal/integrations/github"
	"boba/internal/llm"
	"boba/internal/llm/adapters/openai_compatible"
	"boba/internal/mcpclient"
	"boba/internal/permissions"
	"boba/internal/radar/events"
	"boba/internal/radar/sidecar"
	"boba/internal/skills"
	"boba/internal/tools"
	"boba/internal/tools/calculator"
	"boba/internal/tools/filesystem"
	gittools "boba/internal/tools/git"
	"boba/internal/tools/projectexec"
	"boba/internal/workspace"
)

// Version identifies an unreleased development build.
const Version = "dev"

type Application struct {
	logger            *slog.Logger
	workspace         config.Workspace
	root              *workspace.Root
	policy            permissions.PolicyEngine
	codingEnabled     bool
	selector          agent.ContextSelector
	githubConfig      config.GitHub
	githubDevice      *github.DeviceProfiles
	githubCredentials github.CredentialProvider
	githubTransport   http.RoundTripper
	customStore       customtools.Store
	radarSidecar      *sidecar.Manager
	radarEvents       config.Radar
	radarCapture      events.CaptureOptions
	orchestrator      *config.ResolvedAgent
	children          map[string]config.ResolvedAgent
	dispatch          config.DispatchLimits
	skillRoots        []string
	mcpConfig         config.MCP
}

type Option func(*Application)

// WithRadarSidecar attaches an opt-in diagnostic sidecar. It is started on
// demand and owned by the workspace run service once constructed.
func WithRadarSidecar(manager *sidecar.Manager) Option {
	return func(a *Application) { a.radarSidecar = manager }
}

// RadarSidecar returns the optional Phase 1 diagnostics dependency.
func (a *Application) RadarSidecar() *sidecar.Manager { return a.radarSidecar }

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
	if cfg.Skills.Enabled && cfg.Permissions == nil {
		rules.Tools[skills.LoadTool] = permissions.Allow
		rules.Tools[skills.ResourceTool] = permissions.Allow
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
	store, err := customtools.DefaultStore()
	if err != nil {
		return nil, err
	}
	var effectivePolicy permissions.PolicyEngine = policy
	if cfg.Permissions == nil {
		effectivePolicy = customApprovalPolicy{policy}
	}
	orchestrator, err := cfg.ResolveOrchestrator()
	if err != nil {
		return nil, err
	}
	children, err := cfg.ResolveChildren()
	if err != nil {
		return nil, err
	}
	dispatch, err := cfg.ResolveDispatch()
	if err != nil {
		return nil, err
	}
	skillRoots, err := cfg.SkillRoots()
	if err != nil {
		return nil, err
	}
	a := &Application{logger: logger, workspace: cfg.Workspace, root: root, policy: codingApprovalPolicy{effectivePolicy}, selector: selector, githubConfig: cfg.Integrations.GitHub, customStore: store, radarEvents: cfg.Radar, orchestrator: orchestrator, children: children, dispatch: dispatch}
	a.codingEnabled = cfg.Workspace.Filesystem.Enabled && codingToolsEnabled(rules)
	a.skillRoots = skillRoots
	a.mcpConfig = cfg.MCP
	if active := a.OrchestratorLLM(cfg.LLM); active != nil {
		a.radarCapture.ProviderKeyEnv = active.APIKeyEnv
	}
	for _, option := range options {
		option(a)
	}
	a.githubDevice = github.NewDeviceProfiles(a.githubConfig.EffectiveClientID(), a.githubTransport)
	return a, nil
}

func (a *Application) Version(ctx context.Context) string {
	a.logger.DebugContext(ctx, "version requested", "version", Version)
	return Version
}

// OrchestratorLLM returns the provider settings used by the main agent.
func (a *Application) OrchestratorLLM(legacy *config.LLM) *config.LLM {
	if a.orchestrator != nil {
		effective := a.orchestrator.LLM
		return &effective
	}
	if legacy == nil {
		return nil
	}
	effective := *legacy
	return &effective
}

// BuildRunService composes the existing main agent and its workspace resources.
// Version/help never call this method and therefore never read API credentials.
func (a *Application) BuildRunService(cfg *config.LLM, getenv func(string) string, httpClient *http.Client, approval permissions.ApprovalHandler) (*RunService, error) {
	return a.BuildRunServiceContext(context.Background(), cfg, getenv, httpClient, approval)
}

func (a *Application) BuildRunServiceContext(ctx context.Context, cfg *config.LLM, getenv func(string) string, httpClient *http.Client, approval permissions.ApprovalHandler) (*RunService, error) {
	cfg = a.OrchestratorLLM(cfg)
	provider, apiKey, err := a.buildProvider(cfg, getenv, httpClient)
	if err != nil {
		return nil, err
	}
	service, err := a.newWorkspaceRunService(provider, cfg.Model, approval, apiKey)
	if err == nil {
		if a.mcpConfig.Enabled {
			service.mcp = mcpclient.Open(ctx, a.mcpConfig, getenv, service.registry, apiKey)
			if ctx.Err() != nil {
				_ = service.Close()
				return nil, ctx.Err()
			}
		}
		if a.radarEvents.EventsEnabled {
			service.radarCapture.ProviderKey = apiKey
		}
		if len(a.children) > 0 {
			service.childDeps = &childDependencies{getenv: getenv, httpClient: httpClient, approval: approval}
		}
	}
	return service, err
}

func (a *Application) buildProvider(cfg *config.LLM, getenv func(string) string, httpClient *http.Client) (llm.Provider, string, error) {
	if err := cfg.Validate(); err != nil {
		return nil, "", err
	}
	var apiKey string
	if getenv != nil {
		apiKey = getenv(cfg.APIKeyEnv)
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, "", fmt.Errorf("%w: set environment variable %s", llm.ErrAuthentication, cfg.APIKeyEnv)
	}
	timeout, err := time.ParseDuration(cfg.Timeout)
	if err != nil {
		return nil, "", fmt.Errorf("invalid llm.timeout")
	}
	provider, err := openai_compatible.NewClient(openai_compatible.Config{
		BaseURL: cfg.BaseURL, Model: cfg.Model, APIKey: apiKey, Timeout: timeout, Logger: a.logger,
	}, httpClient)
	if err != nil {
		return nil, "", err
	}
	return provider, apiKey, nil
}

func (a *Application) newWorkspaceRunService(provider llm.Provider, model string, approval permissions.ApprovalHandler, providerKey ...string) (*RunService, error) {
	key := ""
	if len(providerKey) != 0 {
		key = providerKey[0]
	}
	registry, err := a.builtinRegistry(key)
	if err != nil {
		return nil, err
	}
	catalog, err := skills.Discover(context.Background(), a.skillRoots)
	if err != nil {
		return nil, err
	}
	if len(catalog.Diagnostics()) != 0 {
		a.logger.Warn("some skill packages could not be discovered; use boba skills validate", "problems", len(catalog.Diagnostics()))
	}
	if len(catalog.Entries()) != 0 {
		scope := skillScope{catalog: catalog, agentID: "orchestrator"}
		if a.orchestrator != nil {
			scope.catalog = catalog.Restrict(a.orchestrator.AllowedSkills)
		}
		if err := registry.RegisterBatch([]tools.Tool{skillTool{scope: scope, providerKey: key}, skillTool{scope: scope, resource: true, providerKey: key}}); err != nil {
			return nil, err
		}
	}
	manager, err := a.startIntegrations(registry)
	if err != nil {
		return nil, err
	}
	custom, err := customtools.Open(context.Background(), a.customStore, registry)
	if err != nil {
		_ = manager.Close()
		return nil, err
	}
	for _, id := range slices.Sorted(maps.Keys(a.children)) {
		for _, name := range a.children[id].AllowedTools {
			if _, found := registry.Get(name); !found {
				a.logger.Warn("child profile tool unavailable in the active registry", "child", id, "tool", name)
			}
		}
	}
	options := []agent.Option{agent.WithContextSelector(a.selector)}
	policy := a.policy
	instructions := ""
	requestLimit := 0
	if a.codingEnabled {
		requestLimit, instructions = agent.MaxCodingProviderRequests, codingInstructions
	}
	if profile := a.orchestrator; profile != nil {
		if profile.MaxProviderRequests != 0 {
			requestLimit = profile.MaxProviderRequests
		}
		if prompt := strings.TrimSpace(profile.SystemPrompt); prompt != "" {
			if instructions != "" {
				instructions += "\n\n"
			}
			instructions += prompt
		}
		if profile.AllowedTools != nil {
			policy = restrictAgentTools(policy, profile.AllowedTools)
		}
	}
	momCatalog := catalog
	if a.orchestrator != nil {
		momCatalog = catalog.Restrict(a.orchestrator.AllowedSkills)
	}
	instructions = withSkillCatalog(context.Background(), instructions, momCatalog, registry, policy, key)
	if requestLimit != 0 {
		options = append(options, agent.WithProviderRequestLimit(requestLimit))
	}
	if instructions != "" {
		options = append(options, agent.WithSystemInstruction(instructions))
	}
	var dispatcher *childDispatcher
	if a.dispatch.Concurrent != 0 {
		dispatcher = &childDispatcher{limits: a.dispatch, capabilities: childCapabilities(a.children, key), parentKey: key,
			slots: make(chan struct{}, a.dispatch.Concurrent), approval: make(chan struct{}, 1)}
		if err := registry.Register(dispatcher); err != nil {
			_ = custom.Close()
			_ = manager.Close()
			return nil, err
		}
		options = append(options, agent.WithToolRunState(func() any { return &dispatchRun{owner: dispatcher} }))
	}
	service, err := newRunService(provider, model, a.logger, registry, tools.Authorization{
		Policy: policy, Approval: approval, Preview: a.previewForRegistry(registry),
	}, options...)
	if err != nil {
		_ = custom.Close()
		if closeErr := manager.Close(); closeErr != nil {
			a.logger.Warn("integration cleanup failed")
		}
		return nil, err
	}
	service.integrations = manager
	service.application = a
	service.skills = catalog
	service.githubTools = integrationToolNames(registry)
	service.custom = custom
	service.customStore = a.customStore
	service.radarEvents = a.radarEvents
	service.radarCapture = a.radarCapture
	if dispatcher != nil {
		dispatcher.service = service
	}
	return service, nil
}

type agentToolPolicy struct {
	base    permissions.PolicyEngine
	allowed map[string]struct{}
}

func restrictAgentTools(base permissions.PolicyEngine, names []string) agentToolPolicy {
	policy := agentToolPolicy{base: base, allowed: make(map[string]struct{}, len(names))}
	for _, name := range names {
		policy.allowed[name] = struct{}{}
	}
	return policy
}

func (p agentToolPolicy) Evaluate(ctx context.Context, req permissions.Request) (permissions.Decision, error) {
	if err := ctx.Err(); err != nil {
		return permissions.Deny, err
	}
	if _, ok := p.allowed[req.Tool]; !ok {
		return permissions.Deny, nil
	}
	return p.base.Evaluate(ctx, req)
}

func (a *Application) builtinRegistry(providerKey string) (*tools.Registry, error) {
	registry := tools.NewRegistry()
	builtins := []tools.Tool{calculator.Tool{}}
	if a.workspace.Filesystem.Enabled {
		builtins = append(builtins, filesystem.NewTools(a.root)...)
		builtins = append(builtins, filesystem.NewWriteTools(a.root)...)
		display := events.NewCapsuleDisplay(a.radarCapture.ProviderKeyEnv, providerKey)
		builtins = append(builtins, projectexec.NewTools(a.root, display.Text, a.recordAgentGo(providerKey))...)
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
	return registry, nil
}

// ManageTools provides the same management operations to CLI and TUI.
func (a *Application) ManageTools(ctx context.Context, action string, args []string, out io.Writer, prompt func(string) (string, error)) error {
	registry, err := a.builtinRegistry("")
	if err != nil {
		return err
	}
	return recordRadarBuild(ctx, a.radarEvents, a.radarCapture, action, args, out, func(ctx context.Context) error {
		return customtools.Manage(ctx, a.customStore, registry.Definitions(), action, args, out, prompt)
	})
}

// CustomToolServers returns the registered server configuration for management views.
func (a *Application) CustomToolServers() (map[string]customtools.ServerConfig, error) {
	return a.customStore.Load()
}

func (s *RunService) CustomToolServers() (map[string]customtools.ServerConfig, error) {
	return s.customStore.Load()
}

// ManageTools runs a management command without changing the active tool registry.
func (s *RunService) ManageTools(ctx context.Context, action string, args []string, out io.Writer, prompt func(string) (string, error)) error {
	var builtins []llm.ToolDefinition
	for _, d := range s.registry.Definitions() {
		if !strings.HasPrefix(d.Name, "custom_") {
			builtins = append(builtins, d)
		}
	}
	return recordRadarBuild(ctx, s.radarEvents, s.radarCapture, action, args, out, func(ctx context.Context) error {
		return customtools.Manage(ctx, s.customStore, builtins, action, args, out, prompt)
	})
}

type customApprovalPolicy struct{ base permissions.PolicyEngine }

func (p customApprovalPolicy) Evaluate(ctx context.Context, req permissions.Request) (permissions.Decision, error) {
	if strings.HasPrefix(req.Tool, "custom_") && ctx.Err() == nil {
		return permissions.RequireApproval, nil
	}
	return p.base.Evaluate(ctx, req)
}

func (a *Application) startIntegrations(registry *tools.Registry) (*integrations.Manager, error) {
	cfg := a.githubConfig
	if !cfg.Enabled {
		return nil, nil
	}
	profile := cfg.ProfileName()
	provider := a.githubCredentials
	if provider == nil {
		provider = a.githubDevice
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
