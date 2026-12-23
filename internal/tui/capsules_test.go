package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"boba/internal/app"
	"boba/internal/radar/events"
	tea "charm.land/bubbletea/v2"
)

func TestParseCapsuleSlashCommands(t *testing.T) {
	for _, tc := range []struct {
		command, action, id string
	}{
		{"/radar capsules --repo checkout --status open --offset 5", "list", ""},
		{"/radar capsule ABC", "detail", "ABC"},
		{"/radar capsule output ABC --stream stderr --offset 1024", "output", "ABC"},
		{"/radar capsule executions ABC --before 99", "executions", "ABC"},
		{"/radar capsule relationships ABC --before 99", "relationships", "ABC"},
		{"/radar capsule history ABC --after 3", "history", "ABC"},
		{"/radar capsule investigate ABC --note more context", "investigate", "ABC"},
		{"/radar capsule resolve ABC", "resolve", "ABC"},
		{"/radar capsule dismiss ABC", "dismiss", "ABC"},
		{"/radar capsule reopen ABC", "reopen", "ABC"},
		{"/radar capsule confirm", "confirm", ""},
	} {
		req, err := parseCapsuleCommand(strings.Fields(tc.command)[1:])
		if err != nil || req.Action != tc.action || req.ID != tc.id || req.OutputBytes != 1024 {
			t.Fatalf("%s: %+v, %v", tc.command, req, err)
		}
	}
	for _, command := range []string{
		"/radar capsule", "/radar capsule output", "/radar capsule dismiss ABC --yes",
		"/radar capsule history ABC --after x", "/radar capsules --repo a --repo b",
	} {
		if _, err := parseCapsuleCommand(strings.Fields(command)[1:]); err == nil {
			t.Fatalf("accepted invalid command %q", command)
		}
	}
}

func TestCapsuleTUIWorkerAndConfirmationRefresh(t *testing.T) {
	release, requests := make(chan struct{}), make(chan app.CapsuleRequest, 4)
	m := newModel(t.Context(), nil, Settings{
		Capsules: func(ctx context.Context, req app.CapsuleRequest) (app.CapsuleResponse, error) {
			requests <- req
			switch req.Action {
			case "list":
				select {
				case <-release:
					return app.CapsuleResponse{Summaries: []events.CapsuleSummary{}}, nil
				case <-ctx.Done():
					return app.CapsuleResponse{}, ctx.Err()
				}
			case "resolve":
				if req.Confirmation == nil {
					return app.CapsuleResponse{Confirmation: &app.CapsuleConfirmation{ID: req.ID, Action: req.Action, From: events.CapsuleOpen, To: events.CapsuleResolved}}, nil
				}
				return app.CapsuleResponse{ChangedTo: events.CapsuleResolved, Details: &app.CapsuleDetails{
					CapsuleSummary: events.CapsuleSummary{Capsule: events.Capsule{ID: req.ID, Title: "refreshed capsule", Status: events.CapsuleResolved}},
				}}, nil
			default:
				return app.CapsuleResponse{}, errors.New("fixture capsule error")
			}
		},
		RadarEvents: func(context.Context, []string) (string, error) { return "monitor heartbeat", nil },
	}, NewApproval(time.Second), nil)
	latest := func() string { return m.entries[len(m.entries)-1].text }
	assertIdle := func() {
		t.Helper()
		if m.capsuleBusy || strings.Contains(m.View().Content, "Loading capsule data") {
			t.Fatal("loading indicator survived capsule completion")
		}
	}
	submit(m, "/radar capsules --status OPEN")
	if !m.capsuleBusy || len(m.entries) != 1 || !strings.Contains(m.View().Content, "Loading capsule data") {
		t.Fatal("loading must be visible outside the conversation")
	}
	submit(m, "/radar capsule ABC")
	if len(m.entries) != 2 || !strings.Contains(m.View().Content, "Loading capsule data") {
		t.Fatal("a command while busy changed the loading view")
	}
	close(release)
	radarEvent(t, m)
	assertIdle()
	if len(m.entries) != 3 || !strings.Contains(latest(), "No capsule records") {
		t.Fatal(latest())
	}
	if request := <-requests; request.Action != "list" || request.Status != "OPEN" {
		t.Fatalf("wrong request %+v", request)
	}
	submit(m, "/radar capsule resolve ABC --note verified locally")
	radarEvent(t, m)
	assertIdle()
	if m.capsulePending == nil || !strings.Contains(latest(), "/radar capsule confirm") {
		t.Fatalf("confirmation unavailable: %q", latest())
	}
	first := <-requests
	if first.Note != "verified locally" || first.Confirmation != nil {
		t.Fatalf("wrong preview request %+v", first)
	}
	submit(m, "/radar capsule confirm")
	radarEvent(t, m)
	assertIdle()
	confirmed := <-requests
	if m.capsulePending != nil || confirmed.Confirmation == nil || confirmed.ID != "ABC" ||
		confirmed.Note != first.Note || !strings.Contains(latest(), "refreshed capsule") || !strings.Contains(latest(), "RESOLVED") {
		t.Fatalf("confirmation or refresh lost: %+v, %q", confirmed, latest())
	}
	submit(m, "/radar capsule confirm")
	if !strings.Contains(latest(), "No lifecycle change") {
		t.Fatal(latest())
	}
	submit(m, "/radar capsule BAD")
	radarEvent(t, m)
	assertIdle()
	if latest() != "fixture capsule error" {
		t.Fatal(latest())
	}
	submit(m, "/radar monitor status")
	radarEvent(t, m)
	if latest() != "monitor heartbeat" {
		t.Fatal(latest())
	}
	m.worker.Wait()
}

func TestCapsuleLoadingDoesNotDuplicateListInspectionOrPagination(t *testing.T) {
	summary := func(id, title string) events.CapsuleSummary {
		return events.CapsuleSummary{Capsule: events.Capsule{ID: id, Title: title, Status: events.CapsuleOpen}}
	}
	first := summary("ABC", "First capsule")
	next := summary("DEF", "Next capsule")
	refreshed := summary("ABC", "Updated capsule")
	forwarded := make(chan app.CapsuleRequest, 1)
	release := make(chan app.CapsuleResponse)
	m := newModel(t.Context(), nil, Settings{
		Capsules: func(ctx context.Context, req app.CapsuleRequest) (app.CapsuleResponse, error) {
			select {
			case forwarded <- req:
			case <-ctx.Done():
				return app.CapsuleResponse{}, ctx.Err()
			}
			select {
			case response := <-release:
				return response, nil
			case <-ctx.Done():
				return app.CapsuleResponse{}, ctx.Err()
			}
		},
	}, NewApproval(time.Second), nil)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 80})

	for index, step := range []struct {
		command, action, contents string
		offset                    int
		response                  app.CapsuleResponse
	}{
		{"/radar capsules --status OPEN", "list", "More: /radar capsules --offset 5 --status OPEN", 0,
			app.CapsuleResponse{Summaries: []events.CapsuleSummary{first}, Next: 5}},
		{"/radar capsule ABC", "detail", "Repository checkout", 0,
			app.CapsuleResponse{Details: &app.CapsuleDetails{CapsuleSummary: first}}},
		{"/radar capsules --offset 5 --status OPEN", "list", "Next capsule", 5,
			app.CapsuleResponse{Summaries: []events.CapsuleSummary{next}}},
		{"/radar capsules --status OPEN", "list", "Updated capsule", 0,
			app.CapsuleResponse{Summaries: []events.CapsuleSummary{refreshed}}},
	} {
		if step.action == "detail" {
			step.response.Details.RepositoryID = "checkout"
		}
		submit(m, step.command)
		loading := m.View().Content
		if !m.capsuleBusy || strings.Count(loading, "Loading capsule data") != 1 ||
			strings.Count(loading, "Bug Capsules") != index || len(m.entries) != 2*index+1 ||
			m.entries[2*index] != (entry{label: "You", text: step.command}) {
			t.Fatalf("%s created a duplicate section or failed to show loading", step.command)
		}
		select {
		case request := <-forwarded:
			if request.Action != step.action || request.Offset != step.offset ||
				(step.action == "detail" && request.ID != "ABC") {
				t.Fatalf("unexpected request: %+v", request)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("capsule request was not forwarded")
		}
		select {
		case release <- step.response:
		case <-time.After(3 * time.Second):
			t.Fatal("capsule worker stopped before receiving the response")
		}
		radarEvent(t, m)
		loaded := m.View().Content
		if m.capsuleBusy || strings.Contains(loaded, "Loading capsule data") ||
			strings.Count(loaded, "Bug Capsules") != index+1 ||
			len(m.entries) != 2*(index+1) || !strings.Contains(loaded, step.contents) {
			t.Fatalf("%s did not render exactly one new result section", step.command)
		}
	}
	m.worker.Wait()
}
