package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"boba/internal/app"
	"boba/internal/radar/events"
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
	submit(m, "/radar capsules --status OPEN")
	if !m.capsuleBusy || !strings.Contains(latest(), "Loading") {
		t.Fatalf("loading not visible: %q", latest())
	}
	submit(m, "/radar capsule ABC")
	if !strings.Contains(latest(), "Wait for the current") {
		t.Fatal(latest())
	}
	close(release)
	radarEvent(t, m)
	if m.capsuleBusy || !strings.Contains(latest(), "No capsule records") {
		t.Fatal(latest())
	}
	if request := <-requests; request.Action != "list" || request.Status != "OPEN" {
		t.Fatalf("wrong request %+v", request)
	}
	submit(m, "/radar capsule resolve ABC --note verified locally")
	radarEvent(t, m)
	if m.capsulePending == nil || !strings.Contains(latest(), "/radar capsule confirm") {
		t.Fatalf("confirmation unavailable: %q", latest())
	}
	first := <-requests
	if first.Note != "verified locally" || first.Confirmation != nil {
		t.Fatalf("wrong preview request %+v", first)
	}
	submit(m, "/radar capsule confirm")
	radarEvent(t, m)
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
	if m.capsuleBusy || latest() != "fixture capsule error" {
		t.Fatal(latest())
	}
	submit(m, "/radar monitor status")
	radarEvent(t, m)
	if latest() != "monitor heartbeat" {
		t.Fatal(latest())
	}
	m.worker.Wait()
}
