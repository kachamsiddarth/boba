package events

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type CapsuleEventLink struct {
	ID          int64
	EventID     *int64
	Fingerprint string
	Role        string
}

type CapsuleHistoryEntry struct {
	ID                        int64
	PreviousStatus, NewStatus CapsuleStatus
	Action, Origin, Note      string
	OperationID, Evidence     string
	At                        time.Time
}

// LinkCapsuleEvent obtains the fingerprint from the event store and only links
// events from the capsule's repository. Retention clears the event ID.
func (s *Store) LinkCapsuleEvent(ctx context.Context, id string, eventID int64, role string) error {
	if !validCapsuleToken(id) || eventID < 1 || !validCapsuleToken(role) {
		return ErrInvalidCapsule
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrStore
	}
	defer tx.Rollback()
	var fingerprint string
	err = tx.QueryRowContext(ctx, `SELECT e.fingerprint FROM events e JOIN capsules c ON c.repo=e.repo
 WHERE c.id=? AND e.id=?`, id, eventID).Scan(&fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCapsuleNotFound
	}
	if err != nil || !validID(fingerprint) {
		return ErrStore
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO capsule_event_links(capsule_id,event_id,fingerprint,role) VALUES(?,?,?,?)
 ON CONFLICT(capsule_id,fingerprint,role) DO NOTHING`, id, eventID, fingerprint, role)
	if err := requireCapsuleInsert(result, err); err != nil {
		return err
	}
	return s.finishCapsuleWrite(ctx, tx, id)
}

func (s *Store) CapsuleEventLinks(ctx context.Context, id string, before int64, limit int) ([]CapsuleEventLink, error) {
	if !validCapsuleToken(id) || before < 0 || !validCapsuleLimit(limit) {
		return nil, ErrInvalidCapsule
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,event_id,fingerprint,role FROM capsule_event_links
 WHERE capsule_id=? AND (?=0 OR id<?) ORDER BY id DESC LIMIT ?`, id, before, before, limit)
	if err != nil {
		return nil, ErrStore
	}
	defer rows.Close()
	result := make([]CapsuleEventLink, 0)
	for rows.Next() {
		var link CapsuleEventLink
		if rows.Scan(&link.ID, &link.EventID, &link.Fingerprint, &link.Role) != nil {
			return nil, ErrStore
		}
		result = append(result, link)
	}
	if rows.Err() != nil {
		return nil, ErrStore
	}
	return result, nil
}

// AppendCapsuleHistory adds a note or records an explicit status change. A
// change requires the expected previous status and commits with the history.
// Lifecycle rules belong to the application service.
func (s *Store) AppendCapsuleHistory(ctx context.Context, id string, entry CapsuleHistoryEntry) error {
	return s.appendCapsuleHistory(ctx, id, entry, nil)
}

// CapsuleLifecycleState reads the status and latest lifecycle history ID in
// one snapshot. Evidence notes do not invalidate an outstanding confirmation.
func (s *Store) CapsuleLifecycleState(ctx context.Context, id string) (CapsuleStatus, int64, error) {
	if !validCapsuleToken(id) {
		return "", 0, ErrInvalidCapsule
	}
	var status CapsuleStatus
	var revision int64
	err := s.db.QueryRowContext(ctx, `SELECT status,
 (SELECT coalesce(max(id),0) FROM capsule_history WHERE capsule_id=c.id AND new_status IS NOT NULL)
 FROM capsules c WHERE c.id=?`, id).Scan(&status, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, ErrCapsuleNotFound
	}
	if err != nil {
		return "", 0, ErrStore
	}
	return status, revision, nil
}

func (s *Store) TransitionCapsule(ctx context.Context, id string, entry CapsuleHistoryEntry, revision int64) error {
	if revision < 0 || entry.PreviousStatus == "" || entry.NewStatus == "" {
		return ErrInvalidCapsule
	}
	return s.appendCapsuleHistory(ctx, id, entry, &revision)
}

func (s *Store) appendCapsuleHistory(ctx context.Context, id string, entry CapsuleHistoryEntry, revision *int64) error {
	if !validCapsuleToken(id) || !validCapsuleToken(entry.Action) || !validCapsuleToken(entry.Origin) ||
		!validCapsuleText(entry.Note, 2048) || !validCapsuleText(entry.Evidence, 512) ||
		(entry.OperationID != "" && !validCapsuleToken(entry.OperationID)) {
		return ErrInvalidCapsule
	}
	transition := entry.NewStatus != "" || entry.PreviousStatus != ""
	if transition && (!validCapsuleStatus(entry.PreviousStatus) || !validCapsuleStatus(entry.NewStatus) ||
		entry.PreviousStatus == entry.NewStatus) {
		return ErrInvalidCapsule
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrStore
	}
	defer tx.Rollback()
	current, err := scanCapsule(tx.QueryRowContext(ctx, capsuleSelect+" WHERE id=?", id))
	if err != nil {
		return err
	}
	if entry.OperationID != "" {
		var exists int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM capsule_executions WHERE capsule_id=? AND operation=?", id, entry.OperationID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCapsuleNotFound
		}
		if err != nil {
			return ErrStore
		}
	}
	at := s.now().UTC()
	if transition {
		if current.Status != entry.PreviousStatus {
			return ErrCapsuleConflict
		}
		if revision != nil {
			var actual int64
			err := tx.QueryRowContext(ctx, `SELECT coalesce(max(id),0) FROM capsule_history
 WHERE capsule_id=? AND new_status IS NOT NULL`, id).Scan(&actual)
			if err != nil {
				return ErrStore
			}
			if actual != *revision {
				return ErrCapsuleConflict
			}
		}
		var resolvedAt *int64
		reason := ""
		if entry.NewStatus == CapsuleResolved {
			ms := at.UnixMilli()
			resolvedAt, reason = &ms, entry.Note
		}
		if _, err := tx.ExecContext(ctx, "UPDATE capsules SET status=?,resolved_at=?,resolution_reason=? WHERE id=?",
			entry.NewStatus, resolvedAt, reason, id); err != nil {
			return ErrStore
		}
	}
	if err := insertCapsuleHistory(ctx, tx, id, at, entry); err != nil {
		return err
	}
	return s.finishCapsuleWrite(ctx, tx, id)
}

func insertCapsuleHistory(ctx context.Context, tx *sql.Tx, id string, at time.Time, entry CapsuleHistoryEntry) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO capsule_history
 (capsule_id,previous_status,new_status,action,at,origin,note,operation,evidence)
 VALUES(?,NULLIF(?,''),NULLIF(?,''),?,?,?, ?,NULLIF(?,''),?)`, id, entry.PreviousStatus, entry.NewStatus,
		entry.Action, at.UnixMilli(), entry.Origin, entry.Note, entry.OperationID, entry.Evidence)
	if err != nil {
		return ErrStore
	}
	return nil
}

func (s *Store) CapsuleHistory(ctx context.Context, id string, before int64, limit int) ([]CapsuleHistoryEntry, error) {
	return s.capsuleHistory(ctx, id, before, limit, "AND (?=0 OR id<?) ORDER BY id DESC")
}

// CapsuleTimeline pages forward from the oldest history entry.
func (s *Store) CapsuleTimeline(ctx context.Context, id string, after int64, limit int) ([]CapsuleHistoryEntry, error) {
	return s.capsuleHistory(ctx, id, after, limit, "AND (?=0 OR id>?) ORDER BY id")
}

func (s *Store) capsuleHistory(ctx context.Context, id string, cursor int64, limit int, order string) ([]CapsuleHistoryEntry, error) {
	if !validCapsuleToken(id) || cursor < 0 || !validCapsuleLimit(limit) {
		return nil, ErrInvalidCapsule
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,coalesce(previous_status,''),coalesce(new_status,''),action,at,origin,note,coalesce(operation,''),evidence
 FROM capsule_history WHERE capsule_id=? `+order+" LIMIT ?", id, cursor, cursor, limit)
	if err != nil {
		return nil, ErrStore
	}
	defer rows.Close()
	result := make([]CapsuleHistoryEntry, 0)
	for rows.Next() {
		var entry CapsuleHistoryEntry
		var at int64
		if rows.Scan(&entry.ID, &entry.PreviousStatus, &entry.NewStatus, &entry.Action, &at,
			&entry.Origin, &entry.Note, &entry.OperationID, &entry.Evidence) != nil {
			return nil, ErrStore
		}
		entry.At = capsuleTime(at)
		result = append(result, entry)
	}
	if rows.Err() != nil {
		return nil, ErrStore
	}
	return result, nil
}
