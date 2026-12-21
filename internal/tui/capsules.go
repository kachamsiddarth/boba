package tui

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"boba/internal/app"
	"boba/internal/radar/events"
	tea "charm.land/bubbletea/v2"
)

func parseCapsuleCommand(args []string) (app.CapsuleRequest, error) {
	bad := errors.New("invalid Bug Capsule command")
	req := app.CapsuleRequest{Limit: 5, OutputBytes: 1024}
	if len(args) == 0 {
		return req, bad
	}
	switch {
	case strings.EqualFold(args[0], "capsules"):
		req.Action, args = "list", args[1:]
	case len(args) == 2:
		action := strings.ToLower(args[1])
		switch action {
		case "confirm", "cancel":
			req.Action = action
		case "executions", "relationships", "history", "output", "investigate", "resolve", "dismiss", "reopen":
			return req, bad
		default:
			req.Action, req.ID = "detail", args[1]
		}
		return req, nil
	case len(args) >= 3:
		req.Action, req.ID, args = strings.ToLower(args[1]), args[2], args[3:]
		switch req.Action {
		case "executions", "relationships", "history", "output", "investigate", "resolve", "dismiss", "reopen":
		default:
			return req, bad
		}
	default:
		return req, bad
	}
	seen := map[string]bool{}
	for len(args) > 0 {
		flag := args[0]
		if len(args) < 2 || seen[flag] {
			return req, bad
		}
		seen[flag] = true
		value := args[1]
		var err error
		switch {
		case req.Action == "list" && flag == "--repo":
			req.Repository = value
		case req.Action == "list" && flag == "--status":
			req.Status = value
		case (req.Action == "list" || req.Action == "output") && flag == "--offset":
			req.Offset, err = strconv.Atoi(value)
		case req.Action == "output" && flag == "--stream":
			req.Stream = value
		case (req.Action == "executions" || req.Action == "relationships") && flag == "--before",
			req.Action == "history" && flag == "--after":
			req.Cursor, err = strconv.ParseInt(value, 10, 64)
		case flag == "--note" && (req.Action == "investigate" || req.Action == "resolve" ||
			req.Action == "dismiss" || req.Action == "reopen"):
			req.Note = strings.Join(args[1:], " ")
			return req, nil
		default:
			return req, bad
		}
		if err != nil {
			return req, bad
		}
		args = args[2:]
	}
	return req, nil
}

type capsuleDone struct {
	request  app.CapsuleRequest
	response app.CapsuleResponse
	err      error
}

func (m *model) runCapsule(args []string) tea.Cmd {
	req, err := parseCapsuleCommand(args)
	if err != nil {
		m.showReference("Capsule help", referenceText("Check the capsule command and its arguments.",
			"/radar capsules --status OPEN", capsuleReference))
		return nil
	}
	if m.settings.Capsules == nil {
		m.add("Bug Capsules", "Local capsule storage is unavailable.")
		return nil
	}
	if m.capsuleBusy {
		return nil
	}
	switch req.Action {
	case "cancel":
		m.capsulePending = nil
		m.add("Bug Capsules", "Confirmation cleared.")
		return nil
	case "confirm":
		if m.capsulePending == nil {
			m.add("Bug Capsules", "No lifecycle change is waiting for confirmation.")
			return nil
		}
		req = *m.capsulePending
	}
	m.capsulePending, m.capsuleBusy = nil, true
	parent, channel, run := m.ctx, m.approval.events, m.settings.Capsules
	m.worker.Go(func() {
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		response, err := run(ctx, req)
		select {
		case channel <- capsuleDone{req, response, err}:
		case <-parent.Done():
		}
	})
	return nil
}

func (m *model) finishCapsule(event capsuleDone) {
	m.capsuleBusy = false
	if event.err != nil {
		m.add("Bug Capsules", event.err.Error())
		return
	}
	result := event.response
	if intent := result.Confirmation; intent != nil {
		pending := event.request
		pending.Confirmation = intent
		m.capsulePending = &pending
		m.add("Bug Capsules", fmt.Sprintf("%s capsule %s (%s → %s)?\nRun /radar capsule confirm or /radar capsule cancel.",
			intent.Action, intent.ID, intent.From, intent.To))
		return
	}
	m.add("Bug Capsules", formatCapsule(event.request, result))
}

func formatCapsule(req app.CapsuleRequest, result app.CapsuleResponse) string {
	var out strings.Builder
	if result.ChangedTo != "" {
		fmt.Fprintf(&out, "Lifecycle change saved as %s.\n", result.ChangedTo)
		if result.RefreshUnavailable {
			return out.String() + "Refresh the capsule to see its details."
		}
	}
	if detail := result.Details; detail != nil {
		fmt.Fprintf(&out, "%s · %s\nID\n%s\nRepository %s\nCreated    %s\nUpdated    %s\n",
			detail.Status, detail.Title, detail.ID, detail.RepositoryID, capsuleTimeLabel(detail.CreatedAt), capsuleTimeLabel(detail.UpdatedAt))
		if detail.ResolutionReason != "" {
			fmt.Fprintf(&out, "Resolution note %s\n", detail.ResolutionReason)
		}
		out.WriteString("\nOriginal failure\n")
		writeCapsuleExecution(&out, detail.Original)
		fmt.Fprintf(&out, "Recovery and relationships\nExecutions  %d\nCandidates  %d\nRecurrences %d\nRelated     %d\n",
			detail.ExecutionCount, detail.RecoveryCandidateCount, detail.RecurrenceCount, detail.RelatedCount)
		return strings.TrimSpace(out.String())
	}

	switch req.Action {
	case "list":
		for _, row := range result.Summaries {
			fmt.Fprintf(&out, "%s · %s\n%s\nUpdated %s · %d executions · %d relationships\n\n",
				row.Status, row.Title, row.ID, capsuleTimeLabel(row.UpdatedAt),
				row.ExecutionCount, row.RecurrenceCount+row.RelatedCount)
		}
	case "executions":
		for _, execution := range result.Executions {
			writeCapsuleExecution(&out, execution)
		}
	case "relationships":
		for _, row := range result.Relationships {
			other := row.RightCapsuleID
			if other == req.ID {
				other = row.LeftCapsuleID
			}
			fmt.Fprintf(&out, "%s · %s · %s\n%s\nMatched %s\nDifferent %s\nUnknown %s\nFingerprints %s\n/radar capsule %s\n\n",
				row.Kind, other, capsuleTimeLabel(row.CreatedAt), row.Reason, listCapsuleFields(row.Evidence.Matching),
				listCapsuleFields(row.Evidence.Different), listCapsuleFields(row.Evidence.Unknown), listCapsuleFields(row.Evidence.Signatures), other)
		}
	case "history":
		for _, entry := range result.History {
			fmt.Fprintf(&out, "%s · %s · %s", capsuleTimeLabel(entry.At), entry.Action, entry.Origin)
			if entry.NewStatus != "" {
				fmt.Fprintf(&out, " · %s → %s", entry.PreviousStatus, entry.NewStatus)
			}
			if entry.OperationID != "" {
				fmt.Fprintf(&out, "\nOperation %s", entry.OperationID)
			}
			if entry.Evidence != "" {
				fmt.Fprintf(&out, " · Evidence %s", entry.Evidence)
			}
			if entry.Note != "" {
				fmt.Fprintf(&out, "\n%s", entry.Note)
			}
			out.WriteString("\n\n")
		}
	case "output":
		for _, stream := range result.Output {
			fmt.Fprintf(&out, "%s · capture truncated %t · redacted %t\n", stream.Stream, stream.Truncated, stream.Redacted)
			switch {
			case stream.Missing:
				out.WriteString("(capture unavailable)\n")
			case stream.Text == "":
				out.WriteString("(no output at this offset)\n")
			default:
				fmt.Fprintln(&out, stream.Text)
			}
			if stream.NextOffset > 0 {
				fmt.Fprintf(&out, "More: /radar capsule output %s --stream %s --offset %d\n", req.ID, stream.Stream, stream.NextOffset)
			}
			out.WriteByte('\n')
		}
	}
	if out.Len() == 0 {
		return "No capsule records matched."
	}
	if result.Next != 0 {
		switch req.Action {
		case "list":
			fmt.Fprintf(&out, "More: /radar capsules --offset %d", result.Next)
			if req.Repository != "" {
				fmt.Fprintf(&out, " --repo %s", req.Repository)
			}
			if req.Status != "" {
				fmt.Fprintf(&out, " --status %s", req.Status)
			}
		case "history":
			fmt.Fprintf(&out, "More: /radar capsule history %s --after %d", req.ID, result.Next)
		default:
			fmt.Fprintf(&out, "More: /radar capsule %s %s --before %d", req.Action, req.ID, result.Next)
		}
	}
	return strings.TrimSpace(out.String())
}

func writeCapsuleExecution(out *strings.Builder, e app.CapsuleExecutionView) {
	exit := "unknown"
	if e.ExitCode != nil {
		exit = strconv.Itoa(*e.ExitCode)
	}
	fmt.Fprintf(out, "%s · %s · exit %s\nOperation  %s\nStarted    %s\nFinished   %s\nExecutable\n%q\n",
		e.Role, e.Outcome, exit, e.OperationID, capsuleTimeLabel(e.StartedAt), capsuleTimeLabel(e.FinishedAt), e.Executable)
	if len(e.Arguments) != 0 {
		out.WriteString("Arguments (ordered)\n")
		for i, argument := range e.Arguments {
			fmt.Fprintf(out, "  %d  %q\n", i+1, argument)
		}
	}
	fmt.Fprintf(out, "Directory  %s\nGit        %s · %s · %s · %s\nToolchain  %s · %s/%s\n\n",
		e.WorkingDirectory, e.GitObservation, capsuleValue(e.Branch), capsuleValue(e.Commit),
		e.DirtyState, capsuleValue(e.GoVersion), capsuleValue(e.OS), capsuleValue(e.Architecture))
	if e.Agent != nil {
		fmt.Fprintf(out, "Agent run %s · %s\nCall fingerprint %s\n\n", e.Agent.RunID, e.Agent.Tool, e.Agent.CallFingerprint)
	}
	if e.Role == "recovery candidate" {
		out.WriteString("Passing execution evidence. Resolution requires your confirmation.\n\n")
	}
}

func capsuleTimeLabel(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func listCapsuleFields(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

func capsuleValue(value string) string {
	if value == "" {
		return string(events.CapsuleUnknown)
	}
	return value
}
