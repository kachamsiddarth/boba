package app

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"boba/internal/radar/events"
)

const capsuleTestRepo = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func capsuleServiceFixture(t *testing.T) (CapsuleService, *events.Store, events.Capsule, events.CapsuleExecution) {
	t.Helper()
	s := NewCapsuleService("", "opaque-provider-credential")
	s.database = filepath.Join(t.TempDir(), "private", "events.db")
	store, err := events.Open(t.Context(), s.database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	e := events.CapsuleExecution{
		RepositoryID: capsuleTestRepo, OperationID: "original", Executable: filepath.Join(t.TempDir(), "go"),
		Arguments: []string{"test", "./..."}, WorkingDirectory: ".", StartedAt: time.Now().Add(-time.Minute),
		FinishedAt: time.Now().Add(-30 * time.Second), Outcome: events.CapsuleExecutionFailed,
		ExitCode: new(1), DirtyState: events.CapsuleDirty,
	}
	c, err := store.CreateCapsule(t.Context(), "fixture", e)
	if err != nil {
		t.Fatal(err)
	}
	return s, store, c, e
}

func TestCapsuleLifecycleActions(t *testing.T) {
	for _, test := range []struct {
		from, to events.CapsuleStatus
		action   string
	}{
		{events.CapsuleOpen, events.CapsuleInvestigating, "investigate"},
		{events.CapsuleOpen, events.CapsuleResolved, "resolve"},
		{events.CapsuleOpen, events.CapsuleDismissed, "dismiss"},
		{events.CapsuleInvestigating, events.CapsuleResolved, "resolve"},
		{events.CapsuleInvestigating, events.CapsuleDismissed, "dismiss"},
		{events.CapsuleInvestigating, events.CapsuleOpen, "reopen"},
		{events.CapsuleResolved, events.CapsuleOpen, "reopen"},
		{events.CapsuleDismissed, events.CapsuleOpen, "reopen"},
	} {
		t.Run(string(test.from)+"/"+test.action, func(t *testing.T) {
			service, store, c, _ := capsuleServiceFixture(t)
			ctx := t.Context()
			if test.from != events.CapsuleOpen {
				err := store.AppendCapsuleHistory(ctx, c.ID, events.CapsuleHistoryEntry{
					PreviousStatus: events.CapsuleOpen, NewStatus: test.from, Action: "fixture", Origin: "test",
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			request := CapsuleRequest{ID: c.ID, Action: test.action, Note: "user observed opaque-provider-credential"}
			result, err := service.Execute(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if test.action == "resolve" || test.action == "dismiss" {
				status, _, err := store.CapsuleLifecycleState(ctx, c.ID)
				if err != nil || status != test.from || result.Confirmation == nil {
					t.Fatalf("unconfirmed action changed state: %s, %+v, %v", status, result, err)
				}
				request.Confirmation = result.Confirmation
				result, err = service.Execute(ctx, request)
			}
			if err != nil || result.ChangedTo != test.to || result.Details == nil || result.Details.Status != test.to {
				t.Fatalf("transition: %+v, %v", result, err)
			}
			reopened := service
			timeline, err := reopened.Execute(ctx, CapsuleRequest{ID: c.ID, Action: "history", Limit: 1})
			if err != nil || len(timeline.History) != 1 || timeline.History[0].Action != "created" || timeline.Next == 0 {
				t.Fatalf("chronological first page: %+v, %v", timeline, err)
			}
			later, err := reopened.Execute(ctx, CapsuleRequest{ID: c.ID, Action: "history", Cursor: timeline.Next})
			if err != nil || len(later.History) == 0 {
				t.Fatalf("history: %+v, %v", later, err)
			}
			last := later.History[len(later.History)-1]
			if last.NewStatus != test.to || last.PreviousStatus != test.from || last.Action != test.action ||
				last.Origin != "user" || last.Note != "user observed [REDACTED]" {
				t.Fatalf("history: %+v", last)
			}
			if _, err := service.Execute(ctx, CapsuleRequest{ID: c.ID, Action: test.action}); !errors.Is(err, ErrCapsuleTransition) {
				t.Fatalf("invalid repeated action: %v", err)
			}
			again, err := service.Execute(ctx, CapsuleRequest{ID: c.ID, Action: "history", Cursor: timeline.Next})
			if err != nil || !slices.Equal(later.History, again.History) {
				t.Fatalf("invalid action altered history: %+v, %v", again, err)
			}
		})
	}
}

func TestCapsuleConfirmationRejectsConcurrentChangesAndABA(t *testing.T) {
	s, store, c, _ := capsuleServiceFixture(t)
	ctx := t.Context()
	var requests []CapsuleRequest
	for _, action := range []string{"resolve", "dismiss"} {
		req := CapsuleRequest{ID: c.ID, Action: action, Note: "user note"}
		result, err := s.Execute(ctx, req)
		if err != nil || result.Confirmation == nil {
			t.Fatalf("confirmation: %+v, %v", result, err)
		}
		req.Confirmation = result.Confirmation
		requests = append(requests, req)
	}
	changedNote := requests[0]
	changedNote.Note = "swapped"
	if _, err := s.Execute(ctx, changedNote); !errors.Is(err, events.ErrCapsuleConflict) {
		t.Fatalf("changed note accepted: %v", err)
	}
	start, results := make(chan struct{}), make(chan error, 2)
	for _, req := range requests {
		go func() {
			<-start
			_, err := s.Execute(ctx, req)
			results <- err
		}()
	}
	close(start)
	first, second := <-results, <-results
	if !((first == nil && errors.Is(second, events.ErrCapsuleConflict)) ||
		(second == nil && errors.Is(first, events.ErrCapsuleConflict))) {
		t.Fatalf("concurrent actions: %v, %v", first, second)
	}
	if _, err := s.Execute(ctx, CapsuleRequest{ID: c.ID, Action: "reopen"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Execute(ctx, requests[0]); !errors.Is(err, events.ErrCapsuleConflict) {
		t.Fatalf("stale confirmation reused after reopen: %v", err)
	}
	history, err := store.CapsuleTimeline(ctx, c.ID, 0, 10)
	if err != nil || len(history) != 3 || history[2].NewStatus != events.CapsuleOpen {
		t.Fatalf("concurrent lifecycle history: %+v, %v", history, err)
	}
}

func TestCapsuleInspectionPreservesEvidenceAndScopesPages(t *testing.T) {
	service, store, c, failed := capsuleServiceFixture(t)
	ctx := t.Context()
	stdout := "# example.org/test\n./test.go:3:10: undefined: broken\n"
	stderr := "\x1b[31msecret=opaque-value\x1b[0m opaque-provider-credential \u202eé"
	for _, item := range []struct{ id, op string }{{c.ID, failed.OperationID}, {}} {
		if item.id == "" {
			peer := failed
			peer.OperationID = "peer"
			other, err := store.CreateCapsule(ctx, "peer", peer)
			if err != nil {
				t.Fatal(err)
			}
			item.id, item.op = other.ID, peer.OperationID
		}
		for _, out := range []events.CapsuleOutput{{Stream: "stdout", Content: []byte(stdout)}, {Stream: "stderr", Content: []byte(stderr)}} {
			if err := store.StoreCapsuleOutput(ctx, item.id, item.op, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := store.CorrelateCapsule(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	outside := failed
	outside.RepositoryID, outside.OperationID = strings.Repeat("b", 64), "outside"
	if _, err := store.CreateCapsule(ctx, "outside", outside); err != nil {
		t.Fatal(err)
	}
	passed := failed
	passed.OperationID, passed.Outcome, passed.ExitCode = "passing", events.CapsuleExecutionPassed, new(0)
	if err := store.LinkCapsuleExecution(ctx, c.ID, passed); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendCapsuleHistory(ctx, c.ID, events.CapsuleHistoryEntry{
		Action: "recovery_candidate", Origin: "boba", OperationID: passed.OperationID,
	}); err != nil {
		t.Fatal(err)
	}
	first, err := service.Execute(ctx, CapsuleRequest{Action: "list", Repository: capsuleTestRepo, Limit: 1})
	if err != nil || len(first.Summaries) != 1 || first.Next != 1 {
		t.Fatalf("first page: %+v, %v", first, err)
	}
	second, err := service.Execute(ctx, CapsuleRequest{Action: "list", Repository: capsuleTestRepo, Offset: int(first.Next)})
	if err != nil || len(second.Summaries) != 1 || first.Summaries[0].ID == second.Summaries[0].ID ||
		second.Summaries[0].RepositoryID != capsuleTestRepo {
		t.Fatalf("second page: %+v, %v", second, err)
	}
	output, err := service.Execute(ctx, CapsuleRequest{Action: "output", ID: c.ID, Stream: "stderr", OutputBytes: 5})
	if err != nil || len(output.Output) != 1 || output.Output[0].NextOffset != 5 || !output.Output[0].Redacted {
		t.Fatalf("output preview: %+v, %v", output, err)
	}
	details, err := service.Execute(ctx, CapsuleRequest{Action: "detail", ID: c.ID})
	if err != nil || details.Details.RecurrenceCount != 1 || details.Details.ExecutionCount != 2 ||
		details.Details.RecoveryCandidateCount != 1 || details.Details.Original.GitObservation != "unknown" {
		t.Fatalf("capsule details: %+v, %v", details, err)
	}
	executions, err := service.Execute(ctx, CapsuleRequest{Action: "executions", ID: c.ID, Limit: 1})
	if err != nil || executions.Next == 0 || executions.Executions[0].Role != "recovery candidate" {
		t.Fatalf("execution page: %+v, %v", executions, err)
	}
	resolve := CapsuleRequest{Action: "resolve", ID: c.ID}
	pending, err := service.Execute(ctx, resolve)
	if err != nil || pending.Confirmation == nil {
		t.Fatalf("confirmation: %+v, %v", pending, err)
	}
	resolve.Confirmation = pending.Confirmation
	if _, err := service.Execute(ctx, resolve); err != nil {
		t.Fatal(err)
	}
	relationships, err := service.Execute(ctx, CapsuleRequest{Action: "relationships", ID: c.ID})
	if err != nil || len(relationships.Relationships) != 1 {
		t.Fatalf("lost relationships: %+v, %v", relationships, err)
	}
	original, err := store.CapsuleOutput(ctx, c.ID, failed.OperationID, "stderr")
	if err != nil || string(original.Content) != stderr {
		t.Fatalf("mutated output: %+v, %v", original, err)
	}
	full, err := service.Execute(ctx, CapsuleRequest{Action: "output", ID: c.ID, Stream: "stderr", OutputBytes: -1})
	if err != nil || len(full.Output) != 1 || strings.ContainsAny(full.Output[0].Text, "\x1b\u202e") ||
		strings.Contains(full.Output[0].Text, "opaque") || !strings.Contains(full.Output[0].Text, "é") {
		t.Fatalf("unsafe or damaged display: %+v, %v", full, err)
	}
	for _, action := range []string{"detail", "executions", "relationships", "output", "history", "resolve"} {
		if _, err := service.Execute(context.Background(), CapsuleRequest{Action: action, ID: "missing"}); !errors.Is(err, events.ErrCapsuleNotFound) {
			t.Fatalf("%s lost missing-capsule error: %v", action, err)
		}
	}
}
