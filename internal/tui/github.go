package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"boba/internal/credentials"
	"boba/internal/integrations/github"
	tea "charm.land/bubbletea/v2"
)

type githubManager interface {
	ConnectGitHub(context.Context, bool, func(string, string)) (string, error)
	GitHubStatus(context.Context) (github.DeviceStatus, int, bool, error)
	DisconnectGitHub(context.Context) error
	ListGitHubRepositories(context.Context, *github.RepositoryCursor) ([]string, *github.RepositoryCursor, error)
	SelectGitHubRepository(context.Context, string) (string, error)
	ListGitHubIssues(context.Context, string, bool) ([]github.IssueSummary, bool, error)
}

type githubProgress struct{ text string }
type githubDone struct {
	text, repo string
	setRepo    bool
	setPage    bool
	next       *github.RepositoryCursor
	err        error
}
type githubPages struct{ next *github.RepositoryCursor }

func (m *model) runGitHub(args []string) tea.Cmd {
	usage := "/github connect [--session] · /github status · /github repos [next] · /github select owner/repo · /github issues · /github pulls · /github disconnect"
	if len(args) == 0 {
		m.add("GitHub", usage)
		return nil
	}
	action := strings.ToLower(args[0])
	switch action {
	case "connect":
		if len(args) > 2 || len(args) == 2 && args[1] != "--session" {
			m.add("GitHub", usage)
			return nil
		}
	case "select":
		if len(args) != 2 {
			m.add("GitHub", usage)
			return nil
		}
	case "repos":
		if len(args) > 2 || len(args) == 2 && args[1] != "next" {
			m.add("GitHub", usage)
			return nil
		}
		if len(args) == 2 && m.githubPages.next == nil {
			m.add("GitHub", "No next page. Run /github repos to start a new list.")
			return nil
		}
	case "status", "issues", "pulls", "disconnect":
		if len(args) != 1 {
			m.add("GitHub", usage)
			return nil
		}
	default:
		m.add("GitHub", usage)
		return nil
	}
	manager, ok := m.toolManager.(githubManager)
	if !ok {
		m.add("GitHub", "GitHub management is unavailable.")
		return nil
	}
	if m.cancelTurn != nil || m.githubCancel != nil {
		m.add("GitHub", "Wait for the current operation or cancel it first.")
		return nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.githubCancel = cancel
	m.activity = "Working with GitHub"
	repo := m.githubRepo
	var page *github.RepositoryCursor
	if action == "repos" && len(args) == 2 {
		page = m.githubPages.next
	}
	browser := m.settings.OpenBrowser
	runtime, _ := m.runtime.(interface{ RefreshGitHub() error })
	if action == "connect" && len(args) == 2 {
		m.add("GitHub", "Session-only mode. This authorization will be lost when you close Boba.")
	}
	m.worker.Go(func() {
		result := githubAction(ctx, manager, func(url, code string) { m.githubCode(ctx, browser, url, code) }, args, repo, page)
		if result.err == nil && (action == "connect" || action == "disconnect") && runtime != nil {
			if err := runtime.RefreshGitHub(); err != nil {
				result.text += "\nRestart Boba to update the agent's GitHub tools."
			}
		}
		select {
		case m.approval.events <- result:
		case <-m.ctx.Done():
		}
	})
	return nil
}

func (m *model) githubCode(ctx context.Context, browser func(context.Context, string) error, url, code string) {
	text := "Open " + url + " and enter code " + code + ". Waiting for authorization. Press Esc to cancel."
	select {
	case m.approval.events <- githubProgress{text}:
	case <-ctx.Done():
		return
	}
	if browser != nil {
		_ = browser(ctx, url)
	}
}

func (m *model) finishGitHub(result githubDone) {
	if m.githubCancel == nil {
		return
	}
	m.githubCancel()
	m.githubCancel = nil
	m.activity = ""
	if result.setRepo {
		m.githubRepo = result.repo
	}
	if result.setPage {
		m.githubPages.next = result.next
	}
	if result.text != "" {
		m.add("GitHub", result.text)
	}
	if result.err != nil {
		switch {
		case errors.Is(result.err, context.Canceled):
			m.add("GitHub", "Canceled.")
		case errors.Is(result.err, credentials.ErrNotFound):
			m.add("GitHub", "Disconnected. Run /github connect to authorize GitHub.")
		default:
			m.add("GitHub", result.err.Error())
		}
	}
}

func githubAction(ctx context.Context, manager githubManager, show func(string, string), args []string, repo string, page *github.RepositoryCursor) githubDone {
	var out githubDone
	switch strings.ToLower(args[0]) {
	case "connect":
		login, err := manager.ConnectGitHub(ctx, len(args) == 2, show)
		if err != nil {
			return githubDone{err: err}
		}
		out = githubDone{text: "Connected as " + login + ". Install the Boba GitHub App on the accounts and repositories you want to access.", setRepo: true, setPage: true}
	case "status":
		status, count, incomplete, err := manager.GitHubStatus(ctx)
		if status.Login == "" {
			return githubDone{err: err}
		}
		access := "valid until " + status.AccessUntil.Format(time.RFC3339)
		if !time.Now().Before(status.AccessUntil) {
			access = "expired"
		}
		refresh := "reconnect required"
		if status.RefreshAvailable {
			refresh = "available until " + status.RefreshUntil.Format(time.RFC3339)
		}
		out.text = fmt.Sprintf("Connected as %s\nAccess token: %s\nRefresh token: %s\nSelected repository: %s", status.Login, access, refresh, available(repo))
		if status.SessionOnly {
			out.text += "\nStorage: session only"
		}
		if err != nil {
			out.text += "\nInstallation count unavailable."
			out.err = err
		} else if incomplete {
			out.text += fmt.Sprintf("\nAccessible installations: at least %d (scan limit reached)", count)
		} else {
			out.text += fmt.Sprintf("\nAccessible installations: %d", count)
		}
	case "repos":
		names, next, err := manager.ListGitHubRepositories(ctx, page)
		if err != nil {
			return githubDone{err: err}
		}
		out.text = strings.Join(names, "\n")
		out.setPage, out.next = true, next
		if len(names) == 0 {
			out.text = "No repositories on this page. Check the GitHub App installation and repository selection if the list is empty."
		}
		if next != nil {
			out.text += "\nRun /github repos next to continue."
		}
	case "select":
		name, err := manager.SelectGitHubRepository(ctx, args[1])
		if err != nil {
			return githubDone{err: err}
		}
		out = githubDone{text: "Selected " + name, repo: name, setRepo: true}
	case "issues", "pulls":
		if repo == "" {
			return githubDone{text: "Select a repository with /github select owner/repo first."}
		}
		pulls := strings.EqualFold(args[0], "pulls")
		items, incomplete, err := manager.ListGitHubIssues(ctx, repo, pulls)
		if err != nil {
			return githubDone{err: err}
		}
		label := "issues"
		if pulls {
			label = "pull requests"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Open %s in %s", label, repo)
		if len(items) == 0 {
			b.WriteString("\nNone found.")
		}
		for _, item := range items {
			fmt.Fprintf(&b, "\n#%d %s", item.Number, item.Title)
		}
		if incomplete {
			b.WriteString("\nPartial list. Scan limit reached.")
		}
		out.text = b.String()
	case "disconnect":
		if err := manager.DisconnectGitHub(ctx); err != nil {
			return githubDone{err: err}
		}
		out = githubDone{text: "Disconnected locally. To revoke authorization or uninstall the app, use your GitHub settings.", setRepo: true, setPage: true}
	}
	return out
}
