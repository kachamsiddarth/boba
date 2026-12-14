package refreshstore

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"

	"boba/internal/authproto"
)

const enrollmentLifetime = 24 * 60 * 60

func (s *Local) Register(ctx context.Context, in Registration) error {
	if _, err := authproto.Origin(in.Origin); err != nil {
		return ErrInvalid
	}
	if _, err := in.Key.ECDSA(); err != nil {
		return ErrInvalid
	}
	if !validID(in.ConnectionID) || !authproto.Valid(in.EnrollmentID) || !authproto.ValidGitHubAccountID(in.AccountID) ||
		in.Receipt == (Digest{}) || in.Fingerprint == (Digest{}) {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		if in.RefreshExpires <= now {
			return ErrInvalid
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO connections
            (app,id,origin,account,key_x,key_y,enrollment_id,enrollment_receipt,enrollment_expires,status,generation,fingerprint,refresh_expires)
            VALUES (?,?,?,?,?,?,?,?,?,'enrollment_pending','0',?,?) ON CONFLICT DO NOTHING`,
			in.ClientID, in.ID, in.Origin, in.AccountID, in.Key.X, in.Key.Y, in.EnrollmentID,
			in.Receipt[:], now+enrollmentLifetime, in.Fingerprint[:], in.RefreshExpires)
		if err := one(result, err, ErrConflict); err != nil {
			return err
		}
		return reserveFingerprint(ctx, tx, in.ConnectionID, in.Fingerprint, in.RefreshExpires)
	})
}

func reserveFingerprint(ctx context.Context, tx *sql.Tx, id ConnectionID, digest Digest, expires int64) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO fingerprints (app,fingerprint,connection,expires)
        VALUES (?,?,?,?) ON CONFLICT DO NOTHING`, id.ClientID, digest[:], id.ID, expires)
	return one(result, err, ErrConflict)
}

func (s *Local) Connection(ctx context.Context, id ConnectionID) (Connection, error) {
	if !validID(id) {
		return Connection{}, ErrInvalid
	}
	var out Connection
	err := s.guard(ctx, false, func(tx *sql.Tx, now int64) error {
		row, err := readConnection(ctx, tx, id, now)
		out = row.Connection
		return err
	})
	if err != nil {
		return Connection{}, err
	}
	return out, nil
}

func (s *Local) Activate(ctx context.Context, proof Proof, receipt Digest) error {
	if !validScope(proof.Scope) || proof.Action != ActivateAction || receipt == (Digest{}) {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		c, err := readConnection(ctx, tx, proof.ConnectionID, now)
		if err != nil {
			return err
		}
		if !allows(c, proof.Scope) || subtle.ConstantTimeCompare(c.receipt, receipt[:]) != 1 {
			return ErrConflict
		}
		if err := consume(ctx, tx, proof, now); err != nil || c.activated {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE connections SET status='active', activated=1
            WHERE app=? AND id=? AND status='enrollment_pending'
			AND enrollment_expires>COALESCE(?,unixepoch()) AND refresh_expires>COALESCE(?,unixepoch())`,
			c.ClientID, c.ID, s.clockOverride(), s.clockOverride())
		return one(result, err, ErrConflict)
	})
}

func allows(c connectionRow, scope Scope) bool {
	if !authproto.Match(c.Key.ID(), scope.KeyID) {
		return false
	}
	switch scope.Action {
	case ActivateAction:
		return (c.Status == EnrollmentPending || c.activated) && scope.Generation == 0 && scope.OperationID == c.EnrollmentID
	case RotateAction:
		return c.Status == Active
	case LeaseAction, TerminalAction:
		return c.Status != EnrollmentPending && c.activated
	default:
		return c.Status != EnrollmentPending
	}
}

const challengeLifetime = 60

func (s *Local) IssueChallenge(ctx context.Context, req ChallengeRequest) (Challenge, error) {
	if !validScope(req.Scope) || !authproto.Valid(req.ClientNonce) {
		return Challenge{}, ErrInvalid
	}
	var out Challenge
	err := s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		if req.Created < now-challengeLifetime || req.Created > now+10 || req.Expires <= now ||
			req.Expires <= req.Created || req.Expires-req.Created > challengeLifetime {
			return ErrReplay
		}
		c, err := readConnection(ctx, tx, req.ConnectionID, now)
		if err != nil {
			return err
		}
		if !allows(c, req.Scope) {
			return ErrConflict
		}
		if req.Origin != "" || req.AccountID != "" {
			if req.Origin != c.Origin || req.AccountID != c.AccountID || req.Action == ActivateAction {
				return ErrConflict
			}
			lease, found, err := readLease(ctx, tx, req.OperationID)
			if err != nil {
				return err
			}
			if found {
				if !lease.matchesScope(c, req.Scope) {
					return ErrConflict
				}
			} else if req.Action != LeaseAction || c.Status != Active || c.Generation != req.Generation || c.RefreshExpires <= now {
				return ErrConflict
			}
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO challenge_replays (key_id,nonce,expires)
            VALUES (?,?,?) ON CONFLICT DO NOTHING`, req.KeyID, req.ClientNonce, req.Expires)
		if err := one(result, err, ErrReplay); err != nil {
			return err
		}
		expires := now + challengeLifetime
		if req.Action == ActivateAction && c.Status == EnrollmentPending {
			expires = min(expires, c.EnrollmentExpires)
		}
		nonce := authproto.Nonce{Value: authproto.Random(), Issued: now, Expires: expires}
		_, err = tx.ExecContext(ctx, `INSERT INTO challenges
            (nonce,client_nonce,app,connection,key_id,operation,generation,action,issued,expires)
            VALUES (?,?,?,?,?,?,?,?,?,?)`, nonce.Value, req.ClientNonce, req.ClientID, req.ID,
			req.KeyID, req.OperationID, generation(req.Generation), req.Action, nonce.Issued, nonce.Expires)
		out = Challenge{Scope: req.Scope, ClientNonce: req.ClientNonce, Nonce: nonce}
		return err
	})
	if err != nil {
		return Challenge{}, err
	}
	return out, nil
}

// Challenge loads the authoritative nonce for signature verification. A
// successful lookup does not admit the action. Only consumption does.
func (s *Local) Challenge(ctx context.Context, scope Scope, nonce string) (Challenge, error) {
	if !validScope(scope) || !authproto.Valid(nonce) {
		return Challenge{}, ErrInvalid
	}
	var out Challenge
	err := s.guard(ctx, false, func(tx *sql.Tx, now int64) error {
		var err error
		out, err = readChallenge(ctx, tx, scope, nonce, now)
		return err
	})
	if err != nil {
		return Challenge{}, err
	}
	return out, nil
}

func readChallenge(ctx context.Context, tx *sql.Tx, scope Scope, nonce string, now int64) (Challenge, error) {
	out := Challenge{Scope: scope, Nonce: authproto.Nonce{Value: nonce}}
	err := tx.QueryRowContext(ctx, `SELECT client_nonce,issued,expires FROM challenges WHERE nonce=? AND
		app=? AND connection=? AND key_id=? AND operation=? AND generation=? AND action=? AND expires>?`,
		nonce, scope.ClientID, scope.ID, scope.KeyID, scope.OperationID, generation(scope.Generation), scope.Action, now).
		Scan(&out.ClientNonce, &out.Nonce.Issued, &out.Nonce.Expires)
	if errors.Is(err, sql.ErrNoRows) {
		return Challenge{}, ErrReplay
	}
	return out, err
}

func consume(ctx context.Context, tx *sql.Tx, proof Proof, now int64) error {
	result, err := tx.ExecContext(ctx, `DELETE FROM challenges WHERE nonce=? AND app=? AND connection=?
        AND key_id=? AND operation=? AND generation=? AND action=? AND issued=? AND expires=? AND expires>?`,
		proof.Nonce.Value, proof.ClientID, proof.ID, proof.KeyID, proof.OperationID, generation(proof.Generation),
		proof.Action, proof.Nonce.Issued, proof.Nonce.Expires, now)
	return one(result, err, ErrReplay)
}
