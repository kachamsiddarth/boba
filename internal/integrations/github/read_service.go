package github

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	githubapi "github.com/google/go-github/v80/github"
)

// ReadService exposes the same bounded reads to user-facing commands and tools.
type ReadService struct{ integration *Integration }

func NewReadService(source TokenSource, transport http.RoundTripper) *ReadService {
	integration, _ := New("", source, transport, nil)
	return &ReadService{integration}
}

func (s *ReadService) Close() { _ = s.integration.Close() }

func (s *ReadService) InstallationCount(ctx context.Context) (int, bool, error) {
	var count int
	remaining := maxPages
	incomplete, err := scanPages(&remaining, func(page int) ([]struct{ ID int64 }, bool, error) {
		var response struct {
			Items []struct{ ID int64 } `json:"installations"`
		}
		next, err := s.integration.client.get(ctx, "/user/installations", "", page, &response)
		return response.Items, next, err
	}, func(item struct{ ID int64 }) (bool, error) {
		if item.ID <= 0 {
			return false, errResponse
		}
		count++
		return false, nil
	})
	return count, incomplete, err
}

func (s *ReadService) Repositories(ctx context.Context) ([]string, bool, error) {
	result, err := s.integration.listRepositories(ctx, maxResults)
	names := make([]string, 0, len(result.Items))
	for _, item := range result.Items {
		names = append(names, item.Name)
	}
	return names, result.Incomplete, err
}

func (s *ReadService) Select(ctx context.Context, value string) (string, error) {
	name, err := NormalizeRepository(value)
	if err != nil {
		return "", err
	}
	var answer githubapi.Repository
	if _, err = s.integration.client.get(ctx, "/repos/"+name, "", 0, &answer); err != nil {
		return "", err
	}
	actual, err := NormalizeRepository(answer.GetFullName())
	if err != nil || actual != name {
		return "", errResponse
	}
	return name, nil
}

// RepositoryCursor records only validated local pagination coordinates. It is
// held in the TUI and never derived from a remote URL or model arguments.
type RepositoryCursor struct {
	account, profile                        string
	installationPage, index, repositoryPage int
}

func (s *ReadService) RepositoryPage(ctx context.Context, cursor *RepositoryCursor) ([]string, *RepositoryCursor, error) {
	source, ok := s.integration.client.source.(deviceSource)
	if !ok {
		return nil, nil, ErrCredentials
	}
	position := RepositoryCursor{account: source.id, profile: source.key, installationPage: 1, repositoryPage: 1}
	if cursor != nil {
		position = *cursor
		if position.account != source.id || position.profile != source.key {
			return nil, nil, errors.New("GitHub account changed; start the repository list again")
		}
	}
	for i := 0; i < maxPages/2; i++ {
		if position.installationPage > 1000 || position.repositoryPage > 1000 {
			return nil, nil, errors.New("GitHub repository pagination limit reached")
		}
		var installations struct {
			Items []githubapi.Installation `json:"installations"`
		}
		more, err := s.integration.client.get(ctx, "/user/installations", "", position.installationPage, &installations)
		if err != nil {
			return nil, nil, err
		}
		if installations.Items == nil || len(installations.Items) > pageSize {
			return nil, nil, errResponse
		}
		if position.index >= len(installations.Items) {
			if !more {
				return nil, nil, nil
			}
			position.installationPage++
			position.index, position.repositoryPage = 0, 1
			continue
		}
		id := installations.Items[position.index].GetID()
		if id <= 0 {
			return nil, nil, errResponse
		}
		var repos struct {
			Items []githubapi.Repository `json:"repositories"`
		}
		next, err := s.integration.client.get(ctx, "/user/installations/"+strconv.FormatInt(id, 10)+"/repositories", "", position.repositoryPage, &repos)
		if err != nil {
			return nil, nil, err
		}
		if repos.Items == nil || len(repos.Items) > pageSize {
			return nil, nil, errResponse
		}
		names := make([]string, 0, len(repos.Items))
		for _, repo := range repos.Items {
			name, err := NormalizeRepository(repo.GetFullName())
			if err != nil {
				return nil, nil, errResponse
			}
			names = append(names, name)
		}
		switch {
		case next:
			position.repositoryPage++
		case position.index+1 < len(installations.Items):
			position.index++
			position.repositoryPage = 1
		case more:
			position.installationPage++
			position.index, position.repositoryPage = 0, 1
		default:
			return names, nil, nil
		}
		if len(names) > 0 {
			return names, &position, nil
		}
	}
	return nil, &position, nil
}

type IssueSummary struct {
	Number int
	Title  string
}

func (s *ReadService) Issues(ctx context.Context, repository string, pulls bool) ([]IssueSummary, bool, error) {
	name, err := NormalizeRepository(repository)
	if err != nil {
		return nil, false, err
	}
	result, err := s.integration.listIssues(ctx, listArgs{Repository: name, State: "open", Limit: maxResults}, pulls)
	items := make([]IssueSummary, 0, len(result.Items))
	for _, item := range result.Items {
		items = append(items, IssueSummary{item.Number, item.Title})
	}
	return items, result.Incomplete, err
}
