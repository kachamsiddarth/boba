package events

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"time"
	"unicode/utf8"
)

type CapsuleExecutionOutcome string

const (
	CapsuleExecutionPassed         CapsuleExecutionOutcome = "PASSED"
	CapsuleExecutionFailed         CapsuleExecutionOutcome = "FAILED"
	CapsuleExecutionCanceled       CapsuleExecutionOutcome = "CANCELED"
	CapsuleExecutionTimedOut       CapsuleExecutionOutcome = "TIMED_OUT"
	CapsuleExecutionInfrastructure CapsuleExecutionOutcome = "INFRASTRUCTURE"
)

type CapsuleDirtyState string

const (
	CapsuleClean   CapsuleDirtyState = "clean"
	CapsuleDirty   CapsuleDirtyState = "dirty"
	CapsuleUnknown CapsuleDirtyState = "unknown"
)

type CapsuleExecution struct {
	ID                           int64
	OperationID, RepositoryID    string
	Executable, WorkingDirectory string
	// Arguments and Provenance must be screened for secrets by the caller.
	Arguments             []string
	StartedAt, FinishedAt time.Time
	Outcome               CapsuleExecutionOutcome
	ExitCode              *int
	Commit, Branch        string
	DirtyState            CapsuleDirtyState
	Provenance            json.RawMessage
	RecoveryCandidate     bool
}

type CapsuleOutput struct {
	Stream string
	// Content and Metadata must be redacted before they reach storage.
	Content             []byte
	Truncated, Redacted bool
	Metadata            json.RawMessage
}

const maxCapsuleEvidenceJSON = 4 << 10

func validCapsuleToken(s string) bool {
	return len(s) > 0 && len(s) <= 64 &&
		strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

func validCapsuleText(s string, limit int) bool {
	return len(s) <= limit && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func capsuleJSONObject(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "{}", nil
	}
	data := bytes.TrimSpace(raw)
	if len(raw) > maxCapsuleEvidenceJSON || len(data) == 0 || data[0] != '{' || !utf8.Valid(data) || !json.Valid(data) {
		return "", ErrInvalidCapsule
	}
	return string(data), nil
}

func encodeCapsuleExecution(e CapsuleExecution) (string, string, error) {
	if !validID(e.RepositoryID) || !validCapsuleToken(e.OperationID) ||
		e.Executable == "" || !validCapsuleText(e.Executable, 1024) ||
		!validCapsuleText(e.WorkingDirectory, 1024) || !fs.ValidPath(e.WorkingDirectory) ||
		strings.ContainsAny(e.WorkingDirectory, "\\:") || !validCapsuleText(e.Branch, 256) ||
		(e.Commit != "" && ((len(e.Commit) != 40 && len(e.Commit) != 64) || strings.Trim(e.Commit, "0123456789abcdef") != "")) ||
		e.StartedAt.IsZero() || e.FinishedAt.IsZero() || e.FinishedAt.Before(e.StartedAt) ||
		(e.DirtyState != CapsuleClean && e.DirtyState != CapsuleDirty && e.DirtyState != CapsuleUnknown) {
		return "", "", ErrInvalidCapsule
	}
	switch e.Outcome {
	case CapsuleExecutionPassed:
		if e.ExitCode == nil || *e.ExitCode != 0 {
			return "", "", ErrInvalidCapsule
		}
	case CapsuleExecutionFailed:
		if e.ExitCode == nil || *e.ExitCode <= 0 {
			return "", "", ErrInvalidCapsule
		}
	case CapsuleExecutionCanceled, CapsuleExecutionTimedOut, CapsuleExecutionInfrastructure:
	default:
		return "", "", ErrInvalidCapsule
	}
	args := e.Arguments
	if args == nil {
		args = []string{}
	}
	if len(args) > 64 {
		return "", "", ErrInvalidCapsule
	}
	size := 0
	for _, arg := range args {
		if !validCapsuleText(arg, maxCapsuleEvidenceJSON) {
			return "", "", ErrInvalidCapsule
		}
		size += len(arg)
	}
	if size > maxCapsuleEvidenceJSON {
		return "", "", ErrInvalidCapsule
	}
	arguments, err := json.Marshal(args)
	if err != nil || len(arguments) > maxCapsuleEvidenceJSON {
		return "", "", ErrInvalidCapsule
	}
	provenance, err := capsuleJSONObject(e.Provenance)
	return string(arguments), provenance, err
}

// LinkCapsuleExecution adds one immutable execution from the capsule's repository.
func (s *Store) LinkCapsuleExecution(ctx context.Context, id string, execution CapsuleExecution) error {
	if !validCapsuleToken(id) {
		return ErrInvalidCapsule
	}
	arguments, provenance, err := encodeCapsuleExecution(execution)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrStore
	}
	defer tx.Rollback()
	capsule, err := scanCapsule(tx.QueryRowContext(ctx, capsuleSelect+" WHERE id=?", id))
	if err != nil {
		return err
	}
	if capsule.RepositoryID != execution.RepositoryID {
		return ErrCapsuleConflict
	}
	if err := insertCapsuleExecution(ctx, tx, id, execution, arguments, provenance); err != nil {
		return err
	}
	return s.finishCapsuleWrite(ctx, tx, id)
}

func insertCapsuleExecution(ctx context.Context, tx *sql.Tx, id string, e CapsuleExecution, arguments, provenance string) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO capsule_executions
 (capsule_id,operation,executable,arguments,directory,started_at,finished_at,outcome,exit_code,commit_sha,branch,dirty_state,provenance)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(capsule_id,operation) DO NOTHING`,
		id, e.OperationID, e.Executable, arguments, e.WorkingDirectory, e.StartedAt.UnixMilli(), e.FinishedAt.UnixMilli(),
		e.Outcome, e.ExitCode, e.Commit, e.Branch, e.DirtyState, provenance)
	return requireCapsuleInsert(result, err)
}

func requireCapsuleInsert(result sql.Result, err error) error {
	if err != nil {
		return ErrStore
	}
	count, err := result.RowsAffected()
	if err != nil {
		return ErrStore
	}
	if count == 0 {
		return ErrCapsuleConflict
	}
	return nil
}

func (s *Store) finishCapsuleWrite(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE capsules SET updated_at=max(updated_at,?) WHERE id=?", s.now().UnixMilli(), id); err != nil {
		return ErrStore
	}
	return commitCapsuleWrite(ctx, tx)
}

const capsuleExecutionSelect = `SELECT e.id,e.operation,c.repo,e.executable,e.arguments,e.directory,e.started_at,e.finished_at,
 e.outcome,e.exit_code,e.commit_sha,e.branch,e.dirty_state,e.provenance,
 EXISTS(SELECT 1 FROM capsule_history h WHERE h.capsule_id=e.capsule_id AND h.operation=e.operation AND h.action='recovery_candidate')
 FROM capsule_executions e JOIN capsules c ON c.id=e.capsule_id`

// CapsuleExecutions pages through linked executions without loading output.
func (s *Store) CapsuleExecutions(ctx context.Context, id string, before int64, limit int) ([]CapsuleExecution, error) {
	if !validCapsuleToken(id) || before < 0 || !validCapsuleLimit(limit) {
		return nil, ErrInvalidCapsule
	}
	rows, err := s.db.QueryContext(ctx, capsuleExecutionSelect+`
 WHERE e.capsule_id=? AND (?=0 OR e.id<?) ORDER BY e.id DESC LIMIT ?`, id, before, before, limit)
	if err != nil {
		return nil, ErrStore
	}
	defer rows.Close()
	result := make([]CapsuleExecution, 0)
	for rows.Next() {
		e, err := scanCapsuleExecution(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, e)
	}
	if rows.Err() != nil {
		return nil, ErrStore
	}
	return result, nil
}

func (s *Store) OriginalCapsuleExecution(ctx context.Context, id string) (CapsuleExecution, error) {
	if !validCapsuleToken(id) {
		return CapsuleExecution{}, ErrInvalidCapsule
	}
	return scanCapsuleExecution(s.db.QueryRowContext(ctx, capsuleExecutionSelect+
		" WHERE c.id=? AND e.operation=c.origin_operation", id))
}

func scanCapsuleExecution(row capsuleRow) (CapsuleExecution, error) {
	var e CapsuleExecution
	var arguments, provenance []byte
	var started, finished int64
	var exit sql.NullInt64
	err := row.Scan(&e.ID, &e.OperationID, &e.RepositoryID, &e.Executable, &arguments, &e.WorkingDirectory,
		&started, &finished, &e.Outcome, &exit, &e.Commit, &e.Branch, &e.DirtyState, &provenance, &e.RecoveryCandidate)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrCapsuleNotFound
	}
	if err != nil || len(arguments) > maxCapsuleEvidenceJSON || len(provenance) > maxCapsuleEvidenceJSON ||
		json.Unmarshal(arguments, &e.Arguments) != nil {
		return e, ErrStore
	}
	e.Provenance = provenance
	e.StartedAt, e.FinishedAt = capsuleTime(started), capsuleTime(finished)
	if exit.Valid {
		code := int(exit.Int64)
		e.ExitCode = &code
	}
	return e, nil
}

func validCapsuleStream(stream string) bool { return stream == "stdout" || stream == "stderr" }

// StoreCapsuleOutput stores a caller-redacted stream once. It rejects an
// oversized stream rather than altering the evidence or truncation flag.
func (s *Store) StoreCapsuleOutput(ctx context.Context, id, operation string, output CapsuleOutput) error {
	if !validCapsuleToken(id) || !validCapsuleToken(operation) || !validCapsuleStream(output.Stream) {
		return ErrInvalidCapsule
	}
	if len(output.Content) > MaxCapsuleStreamBytes {
		return ErrCapsuleLimit
	}
	metadata, err := capsuleJSONObject(output.Metadata)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrStore
	}
	defer tx.Rollback()
	var exists int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM capsule_executions WHERE capsule_id=? AND operation=?", id, operation).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCapsuleNotFound
	}
	if err != nil {
		return ErrStore
	}
	content := output.Content
	if content == nil {
		content = []byte{}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO capsule_output
 (capsule_id,operation,stream,content,truncated,redacted,metadata) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(capsule_id,operation,stream) DO NOTHING`,
		id, operation, output.Stream, content, output.Truncated, output.Redacted, metadata)
	if err := requireCapsuleInsert(result, err); err != nil {
		return err
	}
	return s.finishCapsuleWrite(ctx, tx, id)
}

func (s *Store) CapsuleOutput(ctx context.Context, id, operation, stream string) (CapsuleOutput, error) {
	if !validCapsuleToken(id) || !validCapsuleToken(operation) || !validCapsuleStream(stream) {
		return CapsuleOutput{}, ErrInvalidCapsule
	}
	out := CapsuleOutput{Stream: stream}
	var metadata []byte
	err := s.db.QueryRowContext(ctx, `SELECT content,truncated,redacted,metadata FROM capsule_output
 WHERE capsule_id=? AND operation=? AND stream=?`, id, operation, stream).
		Scan(&out.Content, &out.Truncated, &out.Redacted, &metadata)
	if errors.Is(err, sql.ErrNoRows) {
		return CapsuleOutput{}, ErrCapsuleNotFound
	}
	if err != nil || len(out.Content) > MaxCapsuleStreamBytes || len(metadata) > maxCapsuleEvidenceJSON {
		return CapsuleOutput{}, ErrStore
	}
	out.Metadata = metadata
	return out, nil
}
