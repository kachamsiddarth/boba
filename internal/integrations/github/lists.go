package github

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
)

type listResult[T any] struct {
	Items      []T  `json:"items"`
	Incomplete bool `json:"incomplete"`
}

type repositoryItem struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type issueItem struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	URL    string `json:"url"`
}

// scanPages shares a request cap across all endpoints used by a tool call.
func scanPages[T any](remaining *int, fetch func(int) ([]T, bool, error), visit func(T) (bool, error)) (bool, error) {
	for page := 1; *remaining > 0; page++ {
		*remaining -= 1
		items, more, err := fetch(page)
		if err != nil {
			return false, err
		}
		if items == nil || len(items) > pageSize {
			return false, errResponse
		}
		for _, item := range items {
			stop, err := visit(item)
			if stop || err != nil {
				return stop, err
			}
		}
		if !more {
			return false, nil
		}
	}
	return true, nil
}

func (g *Integration) listRepositories(ctx context.Context, limit int) (listResult[repositoryItem], error) {
	result := listResult[repositoryItem]{Items: make([]repositoryItem, 0, limit)}
	remaining := maxPages
	seen := make(map[string]bool)
	type installation struct {
		ID int64 `json:"id"`
	}
	type repository struct {
		Name string `json:"full_name"`
	}
	incomplete, err := scanPages(&remaining, func(page int) ([]installation, bool, error) {
		var wire struct {
			Items []installation `json:"installations"`
		}
		more, err := g.client.get(ctx, "/user/installations", "", page, &wire)
		return wire.Items, more, err
	}, func(installation installation) (bool, error) {
		if installation.ID <= 0 {
			return false, errResponse
		}
		path := "/user/installations/" + strconv.FormatInt(installation.ID, 10) + "/repositories"
		return scanPages(&remaining, func(page int) ([]repository, bool, error) {
			var wire struct {
				Items []repository `json:"repositories"`
			}
			more, err := g.client.get(ctx, path, "", page, &wire)
			return wire.Items, more, err
		}, func(item repository) (bool, error) {
			name, err := NormalizeRepository(item.Name)
			if err != nil {
				return false, errResponse
			}
			if seen[name] {
				return false, nil
			}
			if len(result.Items) == limit {
				return true, nil
			}
			seen[name] = true
			result.Items = append(result.Items, repositoryItem{Name: name, URL: "https://github.com/" + name})
			return false, nil
		})
	})
	result.Incomplete = incomplete
	return result, err
}

func (g *Integration) listIssues(ctx context.Context, args listArgs, pulls bool) (listResult[issueItem], error) {
	result := listResult[issueItem]{Items: make([]issueItem, 0, args.Limit)}
	remaining := maxPages
	endpoint, link := "/issues", "/issues/"
	if pulls {
		endpoint, link = "/pulls", "/pull/"
	}
	type item struct {
		Number      int             `json:"number"`
		Title       string          `json:"title"`
		State       string          `json:"state"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	incomplete, err := scanPages(&remaining, func(page int) ([]item, bool, error) {
		var items []item
		// GitHub authorizes this endpoint with the user's token. The bounded
		// discovery results are not an authorization record.
		more, err := g.client.get(ctx, "/repos/"+args.Repository+endpoint, args.State, page, &items)
		return items, more, err
	}, func(item item) (bool, error) {
		if !pulls && len(item.PullRequest) != 0 {
			return false, nil
		}
		if item.Number <= 0 || (item.State != "open" && item.State != "closed") {
			return false, errResponse
		}
		if args.State != "all" && item.State != args.State {
			return false, nil
		}
		if len(result.Items) == args.Limit {
			return true, nil
		}
		result.Items = append(result.Items, issueItem{
			Number: item.Number, Title: compactTitle(item.Title), State: item.State,
			URL: "https://github.com/" + args.Repository + link + strconv.Itoa(item.Number),
		})
		return false, nil
	})
	result.Incomplete = incomplete
	return result, err
}

func compactTitle(title string) string {
	var result strings.Builder
	count := 0
	for _, ch := range title {
		if count == 200 {
			break
		}
		if unicode.IsControl(ch) || unicode.Is(unicode.Cf, ch) {
			ch = ' '
		}
		result.WriteRune(ch)
		count++
	}
	return result.String()
}
