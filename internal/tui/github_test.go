package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"boba/internal/integrations/github"
	tea "charm.land/bubbletea/v2"
)

type testGitHubManager struct{ failingToolManager }

func (testGitHubManager) ConnectGitHub(ctx context.Context, _ bool, show func(string, string)) (string, error) {
	show("https://github.com/login/device", "TEST-CODE")
	<-ctx.Done()
	return "", ctx.Err()
}
func (testGitHubManager) GitHubStatus(context.Context) (github.DeviceStatus, int, bool, error) {
	return github.DeviceStatus{Login: "fixture-user"}, 1, false, nil
}
func (testGitHubManager) DisconnectGitHub(context.Context) error { return nil }
func (testGitHubManager) ListGitHubRepositories(context.Context, *github.RepositoryCursor) ([]string, *github.RepositoryCursor, error) {
	return []string{"fixture/repository"}, nil, nil
}
func (testGitHubManager) SelectGitHubRepository(_ context.Context, name string) (string, error) {
	return name, nil
}
func (testGitHubManager) ListGitHubIssues(context.Context, string, bool) ([]github.IssueSummary, bool, error) {
	return []github.IssueSummary{{Number: 1, Title: "An open issue"}}, false, nil
}

func TestGitHubTUISlashLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := newModel(ctx, nil, Settings{}, NewApproval(time.Second), nil)
	m.toolManager = testGitHubManager{}
	receive := func(want string) {
		t.Helper()
		select {
		case evt := <-m.approval.events:
			m.Update(evt)
			if !strings.Contains(m.entries[len(m.entries)-1].text, want) {
				t.Fatalf("expected transcript to contain %q", want)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("GitHub command did not post an event")
		}
	}
	submit(m, "/github connect --session")
	receive("TEST-CODE")
	if len(m.history) != 0 {
		t.Fatal("device instructions entered model history")
	}
	pressCustom(m, tea.KeyEscape)
	receive("Canceled.")
	submit(m, "/github repos")
	receive("fixture/repository")
	submit(m, "/github select fixture/repository")
	receive("Selected fixture/repository")
	submit(m, "/github status")
	receive("Selected repository: fixture/repository")
	submit(m, "/github issues")
	receive("An open issue")
	submit(m, "/github disconnect")
	receive("Disconnected locally")
	if m.githubRepo != "" {
		t.Fatal("disconnect did not clear repository selection")
	}
	submit(m, "/help")
	if !strings.Contains(m.entries[len(m.entries)-1].text, "/custom-tool") {
		t.Fatal("existing slash routing changed")
	}
	m.worker.Wait()
}
