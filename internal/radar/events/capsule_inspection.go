package events

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"unicode"
)

type CapsuleSummary struct {
	Capsule
	ExecutionCount, RecoveryCandidateCount, RecurrenceCount, RelatedCount int
}

const capsuleSummarySelect = `SELECT c.id,c.repo,c.origin_operation,c.status,c.created_at,c.updated_at,c.title,c.resolved_at,c.resolution_reason,
 (SELECT count(*) FROM capsule_executions e WHERE e.capsule_id=c.id),
 (SELECT count(DISTINCT h.operation) FROM capsule_history h JOIN capsule_executions e
  ON e.capsule_id=h.capsule_id AND e.operation=h.operation
  WHERE h.capsule_id=c.id AND h.action='recovery_candidate' AND e.outcome='PASSED'),
 (SELECT count(*) FROM capsule_relationships r WHERE r.repo=c.repo AND (r.left_capsule=c.id OR r.right_capsule=c.id) AND r.kind='recurrence'),
 (SELECT count(*) FROM capsule_relationships r WHERE r.repo=c.repo AND (r.left_capsule=c.id OR r.right_capsule=c.id) AND r.kind='related')
 FROM `

func (s *Store) CapsuleSummary(ctx context.Context, id string) (CapsuleSummary, error) {
	if !validCapsuleToken(id) {
		return CapsuleSummary{}, ErrInvalidCapsule
	}
	return scanCapsuleSummary(s.db.QueryRowContext(ctx, capsuleSummarySelect+"capsules c WHERE c.id=?", id))
}

// CapsuleSummaries returns a bounded metadata-only page, newest update first.
func (s *Store) CapsuleSummaries(ctx context.Context, repo string, status CapsuleStatus, offset, limit int) ([]CapsuleSummary, error) {
	if (repo != "" && !validID(repo)) || (status != "" && !validCapsuleStatus(status)) || offset < 0 ||
		!validCapsuleLimit(limit) {
		return nil, ErrInvalidCapsule
	}
	rows, err := s.db.QueryContext(ctx, capsuleSummarySelect+`(
 SELECT * FROM capsules c
 WHERE (?='' OR c.repo=?) AND (?='' OR c.status=?)
 ORDER BY c.updated_at DESC,c.id DESC LIMIT ? OFFSET ?
 ) c ORDER BY c.updated_at DESC,c.id DESC`, repo, repo, status, status, limit, offset)
	if err != nil {
		return nil, ErrStore
	}
	defer rows.Close()
	result := make([]CapsuleSummary, 0)
	for rows.Next() {
		row, err := scanCapsuleSummary(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	if rows.Err() != nil {
		return nil, ErrStore
	}
	return result, nil
}

func scanCapsuleSummary(row capsuleRow) (CapsuleSummary, error) {
	var s CapsuleSummary
	var created, updated int64
	var resolved sql.NullInt64
	err := row.Scan(&s.ID, &s.RepositoryID, &s.OriginOperationID, &s.Status, &created, &updated,
		&s.Title, &resolved, &s.ResolutionReason, &s.ExecutionCount, &s.RecoveryCandidateCount, &s.RecurrenceCount, &s.RelatedCount)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrCapsuleNotFound
	}
	if err != nil {
		return s, ErrStore
	}
	s.CreatedAt, s.UpdatedAt = capsuleTime(created), capsuleTime(updated)
	if resolved.Valid {
		at := capsuleTime(resolved.Int64)
		s.ResolvedAt = &at
	}
	return s, nil
}

// CapsuleDisplay reuses capture redaction before evidence leaves local storage.
// It also removes terminal control and directional formatting characters.
type CapsuleDisplay struct{ scrub captureRedactor }

func NewCapsuleDisplay(providerEnv, providerKey string) CapsuleDisplay {
	return CapsuleDisplay{newCaptureRedactor(os.Environ(), providerEnv, providerKey)}
}

func (d CapsuleDisplay) Text(text string) string { return safeDisplayText(d.scrub.text(text)) }

func (d CapsuleDisplay) Arguments(args []string) []string {
	result := d.scrub.arguments(args)
	for i := range result {
		result[i] = safeDisplayText(result[i])
	}
	return result
}

func safeDisplayText(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, text)
}
