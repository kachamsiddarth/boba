package events

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"boba/internal/commandrun"
)

func (s *Store) savePassedCapture(ctx context.Context, kind string, capture *commandCapture) {
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.recordRecoveryCandidate(write, kind, capture.execution); err != nil {
		capture.options.warning("Radar could not save recovery candidate evidence.")
	}
}

// recoveryRunner accepts only the argument vectors constructed by Boba's Go
// runners. Go build's output path and workspace-mode flag remain part of the
// identity. The argv comparison preserves order, boundaries and case.
func recoveryRunner(kind string, e CapsuleExecution) string {
	if !filepath.IsAbs(e.Executable) || filepath.Clean(e.Executable) != e.Executable ||
		strings.Contains(e.Executable, redacted) || strings.Contains(e.WorkingDirectory, redacted) {
		return ""
	}
	switch filepath.Base(e.Executable) {
	case "go", "go.exe":
	default:
		return ""
	}
	switch kind {
	case "TEST":
		if len(e.Arguments) == 2 && e.Arguments[0] == "test" {
			if _, valid := commandrun.GoTestDirectory(e.Arguments[1]); valid {
				return "Go test"
			}
		}
	case "BUILD":
		args := e.Arguments
		if slices.Equal(args, []string{"build", "./..."}) {
			return "Go build"
		}
		if len(args) == 0 || args[0] != "build" {
			return ""
		}
		args = args[1:]
		if len(args) == 4 && args[0] == "-mod=mod" {
			args = args[1:]
		}
		if len(args) == 3 && args[0] == "-o" && args[2] == "." && filepath.IsAbs(args[1]) &&
			filepath.Clean(args[1]) == args[1] && !strings.Contains(args[1], redacted) {
			return "Go build"
		}
	}
	return ""
}

// recordRecoveryCandidate makes the passing execution and its history entry
// visible together. Store transactions acquire SQLite's write lock before the
// matching and operation-ID checks, including across independent Stores.
func (s *Store) recordRecoveryCandidate(ctx context.Context, kind string, passed CapsuleExecution) error {
	if passed.Outcome != CapsuleExecutionPassed {
		return nil
	}
	runner := recoveryRunner(kind, passed)
	if runner == "" {
		return nil
	}
	arguments, provenance, err := encodeCapsuleExecution(passed)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrStore
	}
	defer tx.Rollback()

	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM capsule_executions WHERE operation=?)",
		passed.OperationID).Scan(&exists); err != nil {
		return ErrStore
	}
	if exists {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id,e.operation,e.commit_sha,e.branch,e.dirty_state,e.provenance
 FROM capsules c JOIN capsule_executions e ON e.capsule_id=c.id AND e.operation=c.origin_operation
 WHERE c.repo=? AND c.status IN ('OPEN','INVESTIGATING') AND e.outcome='FAILED' AND e.exit_code>0
 AND e.executable=? AND e.arguments=? AND e.directory=? AND e.finished_at<=?
 AND coalesce(json_extract(e.provenance,'$.ExecutionProfile'),'')=
     coalesce(json_extract(?,'$.ExecutionProfile'),'')
 LIMIT 2`, passed.RepositoryID, passed.Executable, arguments, passed.WorkingDirectory, passed.StartedAt.UnixMilli(), provenance)
	if err != nil {
		return ErrStore
	}
	var id string
	var failed CapsuleExecution
	var failedProvenance []byte
	if !rows.Next() {
		err := rows.Err()
		rows.Close()
		if err != nil {
			return ErrStore
		}
		return nil
	}
	if err := rows.Scan(&id, &failed.OperationID, &failed.Commit, &failed.Branch, &failed.DirtyState, &failedProvenance); err != nil {
		rows.Close()
		return ErrStore
	}
	ambiguous := rows.Next()
	queryErr := rows.Err()
	closeErr := rows.Close()
	if queryErr != nil || closeErr != nil {
		return ErrStore
	}
	if ambiguous {
		return nil
	}
	failed.Provenance = failedProvenance

	if err := insertCapsuleExecution(ctx, tx, id, passed, arguments, provenance); err != nil {
		return err
	}
	entry := CapsuleHistoryEntry{
		Action: "recovery_candidate", Origin: "boba", OperationID: passed.OperationID,
		Evidence: failed.OperationID, Note: recoveryNote(runner, failed, passed),
	}
	if err := insertCapsuleHistory(ctx, tx, id, s.now().UTC(), entry); err != nil {
		return err
	}
	return s.finishCapsuleWrite(ctx, tx, id)
}

func recoveryNote(runner string, failed, passed CapsuleExecution) string {
	var before, after executionProvenance
	_ = json.Unmarshal(failed.Provenance, &before)
	_ = json.Unmarshal(passed.Provenance, &after)
	return "Same repository, " + runner + " executable, arguments and working directory. " +
		"Revision " + compareRecoveryEvidence(failed.Commit, passed.Commit) + ". " +
		"Branch " + compareRecoveryEvidence(failed.Branch, passed.Branch) + ". " +
		"Dirty state " + compareRecoveryEvidence(knownDirtyState(failed.DirtyState), knownDirtyState(passed.DirtyState)) + ". " +
		"Go executable version " + compareRecoveryEvidence(before.ExecutableGoVersion, after.ExecutableGoVersion) + ". " +
		"OS " + compareRecoveryEvidence(before.OS, after.OS) + ". " +
		"Architecture " + compareRecoveryEvidence(before.Architecture, after.Architecture) + "."
}

func knownDirtyState(state CapsuleDirtyState) string {
	if state == CapsuleClean || state == CapsuleDirty {
		return string(state)
	}
	return ""
}

func compareRecoveryEvidence(before, after string) string {
	switch {
	case before == "" || after == "" || strings.Contains(before, redacted) || strings.Contains(after, redacted):
		return "unknown"
	case before == after:
		return "unchanged"
	default:
		return "changed"
	}
}
