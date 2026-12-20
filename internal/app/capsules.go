package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"boba/internal/radar/events"
)

const capsulePageLimit = 50

var ErrCapsuleTransition = errors.New("invalid capsule lifecycle transition")

type CapsuleService struct {
	database string
	display  events.CapsuleDisplay
}

func NewCapsuleService(providerEnv, providerKey string) CapsuleService {
	return CapsuleService{display: events.NewCapsuleDisplay(providerEnv, providerKey)}
}

type CapsuleRequest struct {
	Action, ID, Repository, Status, Note, Stream string
	Limit, Offset, OutputBytes                   int
	Cursor                                       int64
	Confirmation                                 *CapsuleConfirmation
}

// CapsuleConfirmation binds consent to the requested action and the lifecycle
// revision shown by the interface. It is local to the current interaction.
type CapsuleConfirmation struct {
	ID, Action, note string
	From, To         events.CapsuleStatus
	revision         int64
}

type CapsuleDetails struct {
	events.CapsuleSummary
	Original CapsuleExecutionView
}

type CapsuleExecutionView struct {
	events.CapsuleExecution
	Role, GitObservation, GoVersion, OS, Architecture string
	Agent                                             *events.AgentExecution `json:"Agent,omitempty"`
}

type CapsuleOutputView struct {
	Stream, Text                 string
	Missing, Truncated, Redacted bool
	NextOffset                   int
}

type CapsuleResponse struct {
	Summaries          []events.CapsuleSummary
	Details            *CapsuleDetails
	Executions         []CapsuleExecutionView
	Relationships      []events.CapsuleRelationship
	History            []events.CapsuleHistoryEntry
	Output             []CapsuleOutputView
	Next               int64
	Confirmation       *CapsuleConfirmation
	ChangedTo          events.CapsuleStatus
	RefreshUnavailable bool
}

func (s CapsuleService) Execute(ctx context.Context, req CapsuleRequest) (CapsuleResponse, error) {
	var result CapsuleResponse
	if req.Limit == 0 {
		req.Limit = 20
	}
	if req.Limit < 1 || req.Limit > capsulePageLimit || req.Offset < 0 || req.Offset > 1<<20 ||
		req.Cursor < 0 || req.OutputBytes < -1 || req.OutputBytes > events.MaxCapsuleStreamBytes {
		return result, events.ErrInvalidCapsule
	}
	switch req.Action {
	case "list", "detail", "executions", "history", "relationships", "output", "investigate", "resolve", "dismiss", "reopen":
	default:
		return result, events.ErrInvalidCapsule
	}
	path := s.database
	if path == "" {
		var err error
		path, err = events.DefaultPath()
		if err != nil {
			return result, err
		}
	}
	store, err := events.Open(ctx, path)
	if err != nil {
		return result, err
	}
	defer store.Close()
	switch req.Action {
	case "list":
		rows, err := store.CapsuleSummaries(ctx, req.Repository, events.CapsuleStatus(strings.ToUpper(req.Status)), req.Offset, req.Limit+1)
		if len(rows) > req.Limit {
			result.Next = int64(req.Offset + req.Limit)
			rows = rows[:req.Limit]
		}
		for i := range rows {
			s.cleanSummary(&rows[i])
		}
		result.Summaries = rows
		return result, err
	case "detail":
		result.Details, err = s.details(ctx, store, req.ID)
	case "investigate", "resolve", "dismiss", "reopen":
		return s.transition(ctx, store, req)
	default:
		c, err := store.Capsule(ctx, req.ID)
		if err != nil {
			return result, err
		}
		return s.evidence(ctx, store, c, req)
	}
	return result, err
}

func (s CapsuleService) details(ctx context.Context, store *events.Store, id string) (*CapsuleDetails, error) {
	summary, err := store.CapsuleSummary(ctx, id)
	if err != nil {
		return nil, err
	}
	execution, err := store.OriginalCapsuleExecution(ctx, id)
	if err != nil {
		return nil, err
	}
	s.cleanSummary(&summary)
	return &CapsuleDetails{summary, s.execution(execution, summary.OriginOperationID)}, nil
}

func (s CapsuleService) cleanSummary(summary *events.CapsuleSummary) {
	summary.Title = s.display.Text(summary.Title)
	summary.ResolutionReason = s.display.Text(summary.ResolutionReason)
}

func (s CapsuleService) execution(e events.CapsuleExecution, origin string) CapsuleExecutionView {
	role := "execution evidence"
	switch {
	case e.OperationID == origin:
		role = "original failure"
	case e.RecoveryCandidate && e.Outcome == events.CapsuleExecutionPassed:
		role = "recovery candidate"
	case e.Outcome == events.CapsuleExecutionFailed:
		role = "subsequent failure"
	}
	var provenance struct {
		OS, Architecture, Git, ExecutableGoVersion string
		Agent                                      *events.AgentExecution
	}
	_ = json.Unmarshal(e.Provenance, &provenance)
	e.Provenance = nil
	e.Executable, e.WorkingDirectory = s.display.Text(e.Executable), s.display.Text(e.WorkingDirectory)
	e.Commit, e.Branch = s.display.Text(e.Commit), s.display.Text(e.Branch)
	e.Arguments = s.display.Arguments(e.Arguments)
	git := provenance.Git
	switch git {
	case "observed", "changed", "partial":
	default:
		git = "unknown"
	}
	if metadata := provenance.Agent; metadata != nil {
		metadata.RunID = s.display.Text(metadata.RunID)
		metadata.Tool = s.display.Text(metadata.Tool)
		metadata.CallFingerprint = s.display.Text(metadata.CallFingerprint)
	}
	return CapsuleExecutionView{CapsuleExecution: e, Role: role, GitObservation: git,
		GoVersion: s.display.Text(provenance.ExecutableGoVersion), OS: s.display.Text(provenance.OS),
		Architecture: s.display.Text(provenance.Architecture), Agent: provenance.Agent}
}

func (s CapsuleService) evidence(ctx context.Context, store *events.Store, c events.Capsule, req CapsuleRequest) (CapsuleResponse, error) {
	var result CapsuleResponse
	switch req.Action {
	case "executions":
		rows, err := store.CapsuleExecutions(ctx, c.ID, req.Cursor, req.Limit+1)
		if err != nil {
			return result, err
		}
		rows, result.Next = capsulePage(rows, req.Limit, func(row events.CapsuleExecution) int64 { return row.ID })
		result.Executions = make([]CapsuleExecutionView, 0, len(rows))
		for _, row := range rows {
			result.Executions = append(result.Executions, s.execution(row, c.OriginOperationID))
		}
	case "history":
		rows, err := store.CapsuleTimeline(ctx, c.ID, req.Cursor, req.Limit+1)
		if err != nil {
			return result, err
		}
		result.History, result.Next = capsulePage(rows, req.Limit, func(row events.CapsuleHistoryEntry) int64 { return row.ID })
		for i := range result.History {
			entry := &result.History[i]
			entry.Note, entry.Evidence = s.display.Text(entry.Note), s.display.Text(entry.Evidence)
		}
	case "relationships":
		rows, err := store.CapsuleRelationshipsFor(ctx, c.RepositoryID, c.ID, req.Cursor, req.Limit+1)
		if err != nil {
			return result, err
		}
		result.Relationships, result.Next = capsulePage(rows, req.Limit, func(row events.CapsuleRelationship) int64 { return row.ID })
		for i := range result.Relationships {
			row := &result.Relationships[i]
			row.Reason = s.display.Text(row.Reason)
			for _, fields := range [][]string{row.Evidence.Matching, row.Evidence.Different, row.Evidence.Unknown, row.Evidence.Signatures} {
				for j := range fields {
					fields[j] = s.display.Text(fields[j])
				}
			}
		}
	case "output":
		var err error
		result.Output, err = s.output(ctx, store, c, req)
		return result, err
	}
	return result, nil
}

func capsulePage[T any](rows []T, limit int, id func(T) int64) ([]T, int64) {
	if len(rows) > limit {
		return rows[:limit], id(rows[limit-1])
	}
	return rows, 0
}

func (s CapsuleService) output(ctx context.Context, store *events.Store, c events.Capsule, req CapsuleRequest) ([]CapsuleOutputView, error) {
	streams := []string{"stdout", "stderr"}
	if req.Stream != "" {
		if req.Stream != "stdout" && req.Stream != "stderr" {
			return nil, events.ErrInvalidCapsule
		}
		streams = []string{req.Stream}
	}
	budget := req.OutputBytes
	if budget == 0 {
		budget = 4096
	}
	result := make([]CapsuleOutputView, 0, len(streams))
	for _, name := range streams {
		out, err := store.CapsuleOutput(ctx, c.ID, c.OriginOperationID, name)
		view := CapsuleOutputView{Stream: name}
		if errors.Is(err, events.ErrCapsuleNotFound) {
			view.Missing = true
		} else if err != nil {
			return nil, err
		} else {
			text := s.display.Text(string(out.Content))
			view.Truncated, view.Redacted = out.Truncated, out.Redacted || text != string(out.Content)
			start := min(req.Offset, len(text))
			for start < len(text) && !utf8.RuneStart(text[start]) {
				start++
			}
			end := len(text)
			if budget >= 0 && start+budget < end {
				end = start + budget
				for end > start && !utf8.RuneStart(text[end]) {
					end--
				}
				if end == start {
					_, size := utf8.DecodeRuneInString(text[start:])
					end += size
				}
				if end < len(text) {
					view.NextOffset = end
				}
			}
			view.Text = text[start:end]
		}
		result = append(result, view)
	}
	return result, nil
}

func (s CapsuleService) transition(ctx context.Context, store *events.Store, req CapsuleRequest) (CapsuleResponse, error) {
	var result CapsuleResponse
	if len(req.Note) > 2048 || !utf8.ValidString(req.Note) || strings.ContainsRune(req.Note, 0) {
		return result, events.ErrInvalidCapsule
	}
	status, revision, err := store.CapsuleLifecycleState(ctx, req.ID)
	if err != nil {
		return result, err
	}
	if given := req.Confirmation; given != nil &&
		(given.ID != req.ID || given.Action != req.Action || given.note != req.Note ||
			given.From != status || given.revision != revision) {
		return result, fmt.Errorf("capsule changed or confirmation does not match; review the current state: %w", events.ErrCapsuleConflict)
	}
	next := nextCapsuleStatus(status, req.Action)
	if next == "" {
		return result, fmt.Errorf("%w: cannot %s a capsule in %s", ErrCapsuleTransition, req.Action, status)
	}
	if req.Action == "resolve" || req.Action == "dismiss" {
		if req.Confirmation == nil {
			result.Confirmation = &CapsuleConfirmation{ID: req.ID, Action: req.Action, note: req.Note,
				From: status, To: next, revision: revision}
			return result, nil
		}
		if req.Confirmation.To != next {
			return result, events.ErrCapsuleConflict
		}
	}
	entry := events.CapsuleHistoryEntry{PreviousStatus: status, NewStatus: next,
		Action: req.Action, Origin: "user", Note: s.display.Text(req.Note)}
	if err := store.TransitionCapsule(ctx, req.ID, entry, revision); err != nil {
		if errors.Is(err, events.ErrCapsuleConflict) {
			return result, fmt.Errorf("capsule changed; review the current state: %w", err)
		}
		return result, err
	}
	result.ChangedTo = next
	result.Details, err = s.details(ctx, store, req.ID)
	result.RefreshUnavailable = err != nil
	return result, nil
}

func nextCapsuleStatus(current events.CapsuleStatus, action string) events.CapsuleStatus {
	switch current {
	case events.CapsuleOpen:
		if action == "investigate" {
			return events.CapsuleInvestigating
		}
	case events.CapsuleInvestigating, events.CapsuleResolved, events.CapsuleDismissed:
		if action == "reopen" {
			return events.CapsuleOpen
		}
	}
	if current == events.CapsuleOpen || current == events.CapsuleInvestigating {
		switch action {
		case "resolve":
			return events.CapsuleResolved
		case "dismiss":
			return events.CapsuleDismissed
		}
	}
	return ""
}
