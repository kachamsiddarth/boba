package events

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"
)

type CapsuleStatus string

const (
	CapsuleOpen          CapsuleStatus = "OPEN"
	CapsuleInvestigating CapsuleStatus = "INVESTIGATING"
	CapsuleResolved      CapsuleStatus = "RESOLVED"
	CapsuleDismissed     CapsuleStatus = "DISMISSED"
)

const (
	MaxCapsuleStreamBytes = 32 << 10
	MaxCapsuleStoreBytes  = 8 << 20
	maxCapsulePage        = 100
)

var (
	ErrInvalidCapsule  = errors.New("invalid Radar capsule input")
	ErrCapsuleNotFound = errors.New("Radar capsule record not found")
	ErrCapsuleConflict = errors.New("Radar capsule record conflicts with existing evidence")
	ErrCapsuleLimit    = errors.New("Radar capsule storage limit exceeded")
)

type Capsule struct {
	ID, RepositoryID, OriginOperationID string
	Status                              CapsuleStatus
	CreatedAt, UpdatedAt                time.Time
	Title, ResolutionReason             string
	ResolvedAt                          *time.Time
}

// CapsuleCursor is the creation time and ID of the last row on a page.
type CapsuleCursor struct {
	CreatedAt time.Time
	ID        string
}

type CapsuleQuery struct {
	RepositoryID string
	Status       CapsuleStatus
	Before       *CapsuleCursor
	Limit        int
}

// CreateCapsule persists the original failed execution and creation history
// together. A retry for the same repository and operation returns the original.
func (s *Store) CreateCapsule(ctx context.Context, title string, execution CapsuleExecution) (Capsule, error) {
	arguments, provenance, err := encodeCapsuleExecution(execution)
	if err != nil {
		return Capsule{}, err
	}
	if !validCapsuleText(title, 512) || execution.Outcome != CapsuleExecutionFailed ||
		execution.ExitCode == nil || *execution.ExitCode <= 0 {
		return Capsule{}, ErrInvalidCapsule
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Capsule{}, ErrStore
	}
	defer tx.Rollback()
	existing, err := scanCapsule(tx.QueryRowContext(ctx, capsuleSelect+" WHERE origin_operation=?", execution.OperationID))
	if err == nil {
		if existing.RepositoryID != execution.RepositoryID {
			return Capsule{}, ErrCapsuleConflict
		}
		return existing, nil
	}
	if !errors.Is(err, ErrCapsuleNotFound) {
		return Capsule{}, err
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	capsule := Capsule{ID: rand.Text(), RepositoryID: execution.RepositoryID, OriginOperationID: execution.OperationID,
		Status: CapsuleOpen, CreatedAt: now, UpdatedAt: now, Title: title}
	if _, err := tx.ExecContext(ctx, `INSERT INTO capsules
 (id,repo,origin_operation,status,created_at,updated_at,title,resolution_reason) VALUES(?,?,?,?,?,?,?,'')`,
		capsule.ID, capsule.RepositoryID, capsule.OriginOperationID, capsule.Status, now.UnixMilli(), now.UnixMilli(), title); err != nil {
		return Capsule{}, ErrStore
	}
	if err := insertCapsuleExecution(ctx, tx, capsule.ID, execution, arguments, provenance); err != nil {
		return Capsule{}, err
	}
	entry := CapsuleHistoryEntry{NewStatus: CapsuleOpen, Action: "created", Origin: "boba", OperationID: execution.OperationID}
	if err := insertCapsuleHistory(ctx, tx, capsule.ID, now, entry); err != nil {
		return Capsule{}, err
	}
	if err := commitCapsuleWrite(ctx, tx); err != nil {
		return Capsule{}, err
	}
	return capsule, nil
}

const capsuleSelect = "SELECT id,repo,origin_operation,status,created_at,updated_at,title,resolved_at,resolution_reason FROM capsules"

func (s *Store) Capsule(ctx context.Context, id string) (Capsule, error) {
	if !validCapsuleToken(id) {
		return Capsule{}, ErrInvalidCapsule
	}
	return scanCapsule(s.db.QueryRowContext(ctx, capsuleSelect+" WHERE id=?", id))
}

type capsuleRow interface{ Scan(...any) error }

func scanCapsule(row capsuleRow) (Capsule, error) {
	var c Capsule
	var created, updated int64
	var resolved sql.NullInt64
	err := row.Scan(&c.ID, &c.RepositoryID, &c.OriginOperationID, &c.Status,
		&created, &updated, &c.Title, &resolved, &c.ResolutionReason)
	if errors.Is(err, sql.ErrNoRows) {
		return Capsule{}, ErrCapsuleNotFound
	}
	if err != nil {
		return Capsule{}, ErrStore
	}
	c.CreatedAt, c.UpdatedAt = capsuleTime(created), capsuleTime(updated)
	if resolved.Valid {
		at := capsuleTime(resolved.Int64)
		c.ResolvedAt = &at
	}
	return c, nil
}

// Capsules returns summaries only, ordered by immutable creation time and ID.
func (s *Store) Capsules(ctx context.Context, q CapsuleQuery) ([]Capsule, error) {
	if !validCapsuleLimit(q.Limit) || (q.RepositoryID != "" && !validID(q.RepositoryID)) ||
		(q.Status != "" && !validCapsuleStatus(q.Status)) {
		return nil, ErrInvalidCapsule
	}
	var beforeID string
	var beforeAt int64
	if q.Before != nil {
		if !validCapsuleToken(q.Before.ID) || q.Before.CreatedAt.IsZero() {
			return nil, ErrInvalidCapsule
		}
		beforeID, beforeAt = q.Before.ID, q.Before.CreatedAt.UnixMilli()
	}
	rows, err := s.db.QueryContext(ctx, capsuleSelect+`
 WHERE (?='' OR repo=?) AND (?='' OR status=?) AND (?='' OR (created_at,id)<(?,?))
 ORDER BY created_at DESC,id DESC LIMIT ?`,
		q.RepositoryID, q.RepositoryID, q.Status, q.Status, beforeID, beforeAt, beforeID, q.Limit)
	if err != nil {
		return nil, ErrStore
	}
	defer rows.Close()
	result := make([]Capsule, 0)
	for rows.Next() {
		c, err := scanCapsule(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, c)
	}
	if rows.Err() != nil {
		return nil, ErrStore
	}
	return result, nil
}

func validCapsuleStatus(status CapsuleStatus) bool {
	switch status {
	case CapsuleOpen, CapsuleInvestigating, CapsuleResolved, CapsuleDismissed:
		return true
	}
	return false
}

func validCapsuleLimit(limit int) bool { return limit > 0 && limit <= maxCapsulePage }

func capsuleTime(millis int64) time.Time { return time.UnixMilli(millis).UTC() }

// Budget logical payload bytes plus a fixed per-row allowance for numeric
// fields and small records. The existing SQLite page limit still bounds disk.
// Writers hold an immediate transaction while checking the shared budget.
func commitCapsuleWrite(ctx context.Context, tx *sql.Tx) error {
	var bytes int64
	err := tx.QueryRowContext(ctx, `SELECT sum(bytes) FROM (
 SELECT coalesce(sum(128+length(CAST(id||repo||origin_operation||status||title||resolution_reason AS BLOB))),0) AS bytes FROM capsules
 UNION ALL SELECT coalesce(sum(128+length(CAST(capsule_id||operation||executable||arguments||directory||outcome||commit_sha||branch||dirty_state||provenance AS BLOB))),0) FROM capsule_executions
 UNION ALL SELECT coalesce(sum(128+length(content)+length(CAST(capsule_id||operation||stream||metadata AS BLOB))),0) FROM capsule_output
 UNION ALL SELECT coalesce(sum(128+length(CAST(capsule_id||fingerprint||role AS BLOB))),0) FROM capsule_event_links
 UNION ALL SELECT coalesce(sum(128+length(CAST(capsule_id||coalesce(previous_status,'')||coalesce(new_status,'')||action||origin||note||coalesce(operation,'')||evidence AS BLOB))),0) FROM capsule_history
 UNION ALL SELECT coalesce(sum(128+length(CAST(repo||left_capsule||right_capsule||left_operation||right_operation||kind||reason||evidence AS BLOB))),0) FROM capsule_relationships
 )`).Scan(&bytes)
	if err != nil {
		return ErrStore
	}
	if bytes > MaxCapsuleStoreBytes {
		return ErrCapsuleLimit
	}
	if tx.Commit() != nil {
		return ErrStore
	}
	return nil
}
