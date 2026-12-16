package app

import (
	"context"
	"errors"

	"boba/internal/integrations/github"
	"boba/internal/tools"
)

func (a *Application) ConnectGitHub(ctx context.Context, temporary bool, show func(string, string)) (string, error) {
	if !a.githubConfig.Enabled {
		return "", errors.New("GitHub integration is disabled in configuration")
	}
	return a.githubDevice.Connect(ctx, a.githubConfig.ProfileName(), temporary, show)
}

func (a *Application) GitHubStatus(ctx context.Context) (github.DeviceStatus, int, bool, error) {
	status, err := a.githubDevice.Status(ctx, a.githubConfig.ProfileName())
	if err != nil {
		return status, 0, false, err
	}
	// Status remains useful even when the access token needs reconnection.
	service, err := a.githubReads()
	if err != nil {
		return status, 0, false, err
	}
	defer service.Close()
	count, incomplete, err := service.InstallationCount(ctx)
	if err == nil {
		// Installation discovery may have refreshed the credentials.
		status, err = a.githubDevice.Status(ctx, a.githubConfig.ProfileName())
	}
	return status, count, incomplete, err
}

func (a *Application) DisconnectGitHub(ctx context.Context) error {
	return a.githubDevice.Disconnect(ctx, a.githubConfig.ProfileName())
}

func (a *Application) githubReads() (*github.ReadService, error) {
	if !a.githubConfig.Enabled {
		return nil, errors.New("GitHub integration is disabled in configuration")
	}
	source, err := a.githubDevice.Source(a.githubConfig.ProfileName())
	if err != nil {
		return nil, err
	}
	return github.NewReadService(source, a.githubTransport), nil
}

func (a *Application) ListGitHubRepositories(ctx context.Context, cursor *github.RepositoryCursor) ([]string, *github.RepositoryCursor, error) {
	service, err := a.githubReads()
	if err != nil {
		return nil, nil, err
	}
	defer service.Close()
	return service.RepositoryPage(ctx, cursor)
}

func (a *Application) SelectGitHubRepository(ctx context.Context, name string) (string, error) {
	service, err := a.githubReads()
	if err != nil {
		return "", err
	}
	defer service.Close()
	return service.Select(ctx, name)
}

func (a *Application) ListGitHubIssues(ctx context.Context, name string, pulls bool) ([]github.IssueSummary, bool, error) {
	service, err := a.githubReads()
	if err != nil {
		return nil, false, err
	}
	defer service.Close()
	return service.Issues(ctx, name, pulls)
}

func integrationToolNames(registry *tools.Registry) []string {
	var names []string
	for _, def := range registry.Definitions() {
		switch def.Name {
		case "github_list_repositories", "github_list_issues", "github_list_pull_requests":
			names = append(names, def.Name)
		}
	}
	return names
}

// RefreshGitHub updates the current run service between turns.
func (s *RunService) RefreshGitHub() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.application == nil {
		return errors.New("GitHub runtime unavailable")
	}
	fresh := tools.NewRegistry()
	manager, err := s.application.startIntegrations(fresh)
	if err != nil {
		return err
	}
	names := integrationToolNames(fresh)
	replacement := make([]tools.Tool, 0, len(names))
	for _, name := range names {
		tool, ok := fresh.Get(name)
		if !ok {
			_ = manager.Close()
			return errors.New("GitHub tool registration incomplete")
		}
		replacement = append(replacement, tool)
	}
	if err := s.registry.Replace(s.githubTools, replacement); err != nil {
		_ = manager.Close()
		return err
	}
	previous := s.integrations
	s.integrations, s.githubTools = manager, names
	return previous.Close()
}
