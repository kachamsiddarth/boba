package events

import (
	"context"
	"encoding/json"
)

const relationshipSelect = `SELECT id,repo,left_capsule,right_capsule,left_operation,right_operation,kind,reason,evidence,created_at
 FROM capsule_relationships`

// CapsuleRelationships lists persisted relationships for a checkout, newest
// row first. Pass the last returned ID as before to fetch the next page.
func (s *Store) CapsuleRelationships(ctx context.Context, repositoryID string, before int64, limit int) ([]CapsuleRelationship, error) {
	return s.capsuleRelationships(ctx, repositoryID, "", before, limit)
}

func (s *Store) CapsuleRelationshipsFor(ctx context.Context, repositoryID, capsuleID string, before int64, limit int) ([]CapsuleRelationship, error) {
	if !validCapsuleToken(capsuleID) {
		return nil, ErrInvalidCapsule
	}
	return s.capsuleRelationships(ctx, repositoryID, capsuleID, before, limit)
}

func (s *Store) capsuleRelationships(ctx context.Context, repositoryID, capsuleID string, before int64, limit int) ([]CapsuleRelationship, error) {
	if !validID(repositoryID) || before < 0 || !validCapsuleLimit(limit) {
		return nil, ErrInvalidCapsule
	}
	rows, err := s.db.QueryContext(ctx, relationshipSelect+`
 WHERE repo=? AND (?='' OR left_capsule=? OR right_capsule=?) AND (?=0 OR id<?) ORDER BY id DESC LIMIT ?`,
		repositoryID, capsuleID, capsuleID, capsuleID, before, before, limit)
	if err != nil {
		return nil, ErrStore
	}
	defer rows.Close()
	relationships := make([]CapsuleRelationship, 0)
	for rows.Next() {
		relationship, err := scanRelationship(rows)
		if err != nil {
			return nil, err
		}
		relationships = append(relationships, relationship)
	}
	if rows.Err() != nil {
		return nil, ErrStore
	}
	return relationships, nil
}

func scanRelationship(row capsuleRow) (CapsuleRelationship, error) {
	var r CapsuleRelationship
	var evidence []byte
	var at int64
	if err := row.Scan(&r.ID, &r.RepositoryID, &r.LeftCapsuleID, &r.RightCapsuleID, &r.LeftOperationID,
		&r.RightOperationID, &r.Kind, &r.Reason, &evidence, &at); err != nil ||
		len(evidence) > maxCapsuleEvidenceJSON || json.Unmarshal(evidence, &r.Evidence) != nil {
		return r, ErrStore
	}
	r.CreatedAt = capsuleTime(at)
	return r, nil
}

func (s *Store) persistCorrelation(ctx context.Context, result *CapsuleCorrelation) error {
	var accepted []*CapsuleRelationship
	for _, decision := range result.Decisions {
		if decision.Relationship != nil {
			accepted = append(accepted, decision.Relationship)
		}
	}
	if len(accepted) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrStore
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	for _, r := range accepted {
		evidence, err := json.Marshal(r.Evidence)
		if err != nil {
			return ErrStore
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO capsule_relationships
 (repo,left_capsule,right_capsule,left_operation,right_operation,kind,reason,evidence,created_at)
 VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(repo,left_capsule,right_capsule) DO NOTHING`,
			r.RepositoryID, r.LeftCapsuleID, r.RightCapsuleID, r.LeftOperationID, r.RightOperationID,
			r.Kind, r.Reason, string(evidence), now)
		if err != nil {
			return ErrStore
		}
		stored, err := scanRelationship(tx.QueryRowContext(ctx, relationshipSelect+" WHERE repo=? AND left_capsule=? AND right_capsule=?",
			r.RepositoryID, r.LeftCapsuleID, r.RightCapsuleID))
		if err != nil {
			return err
		}
		*r = stored
	}
	return commitCapsuleWrite(ctx, tx)
}
