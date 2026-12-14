package refreshstore

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"time"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

const (
	dispatchLifetime = authproto.RefreshDispatchSeconds
	recoveryLifetime = authproto.RefreshRecoverySeconds
)

type operationRow struct {
	Operation
	app, connection, generation, owner, sender, rootID, manifestRootEpoch, manifestVersion string
	manifestDigest                                                                         []byte
	recipient, fingerprint, receipt                                                        []byte
	started, hasPayload                                                                    bool
}

func readOperation(ctx context.Context, tx *sql.Tx, id string) (operationRow, bool, error) {
	var row operationRow
	err := tx.QueryRowContext(ctx, `SELECT app,connection,generation,state,owner,dispatch_until,sender_key,
		manifest_root_epoch,manifest_root_id,manifest_version,manifest_digest,
		recipient,fingerprint,recovery_expires,receipt,started,ciphertext IS NOT NULL FROM operations WHERE id=?`, id).Scan(
		&row.app, &row.connection, &row.generation, &row.State, &row.owner, &row.DispatchUntil,
		&row.sender, &row.manifestRootEpoch, &row.rootID, &row.manifestVersion, &row.manifestDigest,
		&row.recipient, &row.fingerprint, &row.RecoveryExpires, &row.receipt, &row.started, &row.hasPayload)
	if errors.Is(err, sql.ErrNoRows) {
		return operationRow{}, false, nil
	}
	return row, err == nil, err
}

func (row operationRow) matches(scope Scope) bool {
	return row.app == scope.ClientID && row.connection == scope.ID && row.generation == generation(scope.Generation)
}

func (row operationRow) at(now int64) Operation {
	op := row.Operation
	op.SenderKeyID = row.sender
	op.ManifestRootKeyID = row.rootID
	op.ManifestRootEpoch, _ = strconv.ParseUint(row.manifestRootEpoch, 10, 64)
	op.ManifestVersion, _ = strconv.ParseUint(row.manifestVersion, 10, 64)
	if len(row.manifestDigest) == len(op.ManifestDigest) {
		copy(op.ManifestDigest[:], row.manifestDigest)
	}
	switch {
	case op.State == DispatchRecorded && now >= op.DispatchUntil:
		op.State = Uncertain
	case op.State == Committed && now >= op.RecoveryExpires:
		op.State = PayloadExpired
	}
	return op
}

func (s *Local) Claim(ctx context.Context, req Rotate) (Claim, error) {
	if !validScope(req.Scope) || req.Action != RotateAction || req.Generation == math.MaxUint64 ||
		req.Fingerprint == (Digest{}) || !req.LeaseRef.valid() || !authproto.Valid(req.SenderKeyID) {
		return Claim{}, ErrInvalid
	}
	recipientID, err := recovery.SenderKeyID(req.Recipient[:])
	if err != nil {
		return Claim{}, ErrInvalid
	}
	var out Claim
	var expired bool
	err = s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		c, err := readConnection(ctx, tx, req.ConnectionID, now)
		if err != nil {
			return err
		}
		if !allows(c, req.Scope) {
			return ErrConflict
		}
		lease, err := boundLease(ctx, tx, c, req.Scope, req.LeaseRef)
		if err != nil {
			return err
		}
		if lease.closed || lease.Protocol != authproto.LeaseProtocolV2 || lease.RecipientKeyID != recipientID ||
			!matchesRotateLease(lease.RefreshLease, req) {
			return ErrConflict
		}
		if err := validateLeasedSender(ctx, tx, lease, now); err != nil {
			return err
		}
		manifestDigest, err := decodeManifestDigest(lease.ManifestDigest)
		if err != nil {
			return ErrUnavailable
		}
		manifestEpoch, _ := strconv.ParseUint(lease.ManifestRootEpoch, 10, 64)
		manifestVersion, _ := strconv.ParseUint(lease.ManifestVersion, 10, 64)
		row, found, err := readOperation(ctx, tx, req.OperationID)
		if err != nil {
			return err
		}
		if found {
			if !row.matches(req.Scope) || row.sender != req.SenderKeyID || row.rootID != lease.ManifestRootKeyID ||
				row.manifestRootEpoch != lease.ManifestRootEpoch || row.manifestVersion != lease.ManifestVersion ||
				subtle.ConstantTimeCompare(row.manifestDigest, manifestDigest[:]) != 1 ||
				subtle.ConstantTimeCompare(row.recipient, req.Recipient[:]) != 1 ||
				subtle.ConstantTimeCompare(row.fingerprint, req.Fingerprint[:]) != 1 {
				return ErrConflict
			}
			if err := consume(ctx, tx, req.Proof, now); err != nil {
				return err
			}
			out.Operation, err = persistExpiry(ctx, tx, req.Scope, row, now)
			return err
		}
		if c.Generation != req.Generation || c.awaiting != "" || c.RefreshExpires <= now ||
			subtle.ConstantTimeCompare(c.fingerprint, req.Fingerprint[:]) != 1 {
			return ErrConflict
		}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(?,unixepoch())`, s.clockOverride()).Scan(&now); err != nil {
			return err
		}
		if err := consume(ctx, tx, req.Proof, now); err != nil {
			return err
		}
		if now >= lease.claimBefore {
			expired = true
			result, err := tx.ExecContext(ctx, `UPDATE leases SET closed=1 WHERE operation=? AND closed=0`, req.OperationID)
			return one(result, err, ErrConflict)
		}
		owner := authproto.Random()
		until := now + dispatchLifetime
		result, err := tx.ExecContext(ctx, `INSERT INTO operations
            (id,app,connection,generation,state,owner,dispatch_until,sender_key,manifest_root_epoch,manifest_root_id,
             manifest_version,manifest_digest,recipient,fingerprint)
            VALUES (?,?,?,?,'dispatch_recorded',?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
			req.OperationID, req.ClientID, req.ID, generation(req.Generation), owner, until,
			req.SenderKeyID, lease.ManifestRootEpoch, lease.ManifestRootKeyID, lease.ManifestVersion,
			manifestDigest[:], req.Recipient[:], req.Fingerprint[:])
		if err := one(result, err, ErrConflict); err != nil {
			return err
		}
		out = Claim{Operation: Operation{State: DispatchRecorded, DispatchUntil: until,
			ManifestRootEpoch: manifestEpoch, ManifestRootKeyID: lease.ManifestRootKeyID,
			ManifestVersion: manifestVersion, ManifestDigest: manifestDigest,
			SenderKeyID: lease.SenderKeyID}, Permit: &Permit{Scope: req.Scope, Owner: owner}}
		return nil
	})
	if err != nil {
		return Claim{}, err
	}
	if expired {
		return Claim{}, ErrConflict
	}
	return out, nil
}

// CheckRotate verifies lease and challenge eligibility without consuming the
// nonce, creating a claim, or granting dispatch authority.
func (s *Local) CheckRotate(ctx context.Context, req Rotate) error {
	if !validScope(req.Scope) || req.Action != RotateAction || req.Generation == math.MaxUint64 ||
		req.Fingerprint == (Digest{}) || !req.LeaseRef.valid() || !authproto.Valid(req.SenderKeyID) {
		return ErrInvalid
	}
	recipientID, err := recovery.SenderKeyID(req.Recipient[:])
	if err != nil {
		return ErrInvalid
	}
	return s.guard(ctx, false, func(tx *sql.Tx, now int64) error {
		c, err := readConnection(ctx, tx, req.ConnectionID, now)
		if err != nil {
			return err
		}
		lease, err := boundLease(ctx, tx, c, req.Scope, req.LeaseRef)
		if err != nil {
			return err
		}
		if !allows(c, req.Scope) || lease.closed ||
			lease.RecipientKeyID != recipientID || !matchesRotateLease(lease.RefreshLease, req) {
			return ErrConflict
		}
		var manifestDigest Digest
		if lease.Protocol == authproto.LeaseProtocolV2 {
			if err := validateLeasedSender(ctx, tx, lease, now); err != nil {
				return err
			}
			manifestDigest, err = decodeManifestDigest(lease.ManifestDigest)
			if err != nil {
				return ErrUnavailable
			}
		} else if lease.Protocol != authproto.LeaseProtocol {
			return ErrConflict
		}
		challenge, err := readChallenge(ctx, tx, req.Scope, req.Nonce.Value, now)
		if err != nil {
			return err
		}
		if challenge.Nonce != req.Nonce {
			return ErrReplay
		}
		row, found, err := readOperation(ctx, tx, req.OperationID)
		if err != nil {
			return err
		}
		if found {
			if lease.Protocol != authproto.LeaseProtocolV2 {
				return ErrConflict
			}
			if !row.matches(req.Scope) || row.sender != req.SenderKeyID || row.rootID != lease.ManifestRootKeyID ||
				row.manifestRootEpoch != lease.ManifestRootEpoch || row.manifestVersion != lease.ManifestVersion ||
				subtle.ConstantTimeCompare(row.manifestDigest, manifestDigest[:]) != 1 ||
				subtle.ConstantTimeCompare(row.recipient, req.Recipient[:]) != 1 {
				return ErrConflict
			}
			if subtle.ConstantTimeCompare(row.fingerprint, req.Fingerprint[:]) != 1 {
				return ErrConflict
			}
			return nil
		}
		if c.Generation != req.Generation || c.awaiting != "" || c.RefreshExpires <= now || now >= lease.claimBefore ||
			subtle.ConstantTimeCompare(c.fingerprint, req.Fingerprint[:]) != 1 {
			return ErrConflict
		}
		dispatched, err := hasDispatch(ctx, tx, req.ConnectionID, req.Generation)
		if err == nil && dispatched {
			return ErrConflict
		}
		return err
	})
}

const dispatchCondition = ` WHERE id=? AND app=? AND connection=? AND generation=? AND owner=?
    AND state='dispatch_recorded' AND dispatch_until>COALESCE(?,unixepoch())`

func (s *Local) clockOverride() any {
	if s.now != nil {
		return s.now()
	}
	return nil
}

func dispatchArgs(permit Permit, now any) []any {
	return []any{permit.OperationID, permit.ClientID, permit.ID, generation(permit.Generation), permit.Owner, now}
}

func (s *Local) Dispatch(ctx context.Context, permit Permit, send func(context.Context)) error {
	if !validPermit(permit) || send == nil {
		return ErrInvalid
	}
	if err := s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		if err := checkDispatch(ctx, tx, permit, now); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE operations SET started=1`+dispatchCondition+` AND started=0`,
			dispatchArgs(permit, s.clockOverride())...)
		return one(result, err, ErrConflict)
	}); err != nil {
		return err
	}
	// Admission is already spent. Reacquire the guard so a restore detected
	// in the gap cannot let this worker send. Detection and egress use the
	// same authority lock. An attempt already in flight cannot be recalled.
	// database/sql must not release the fencing locks asynchronously when the
	// request is canceled. SQLite's busy timeout bounds lock acquisition.
	guardCtx := context.WithoutCancel(ctx)
	return s.guard(guardCtx, false, func(tx *sql.Tx, now int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkDispatch(guardCtx, tx, permit, now); err != nil {
			return err
		}
		var until, checked int64
		if err := tx.QueryRowContext(guardCtx, `SELECT dispatch_until, COALESCE(?,unixepoch()) FROM operations
            WHERE id=? AND started=1`, s.clockOverride(), permit.OperationID).Scan(&until, &checked); err != nil {
			return err
		}
		if checked >= until {
			return ErrConflict
		}
		attempt, cancel := context.WithTimeout(ctx, time.Duration(until-checked)*time.Second)
		defer cancel()
		if err := attempt.Err(); err != nil {
			return err
		}
		send(attempt)
		return nil
	})
}

func (s *Local) PrepareSeal(ctx context.Context, permit Permit) (int64, error) {
	if !validPermit(permit) {
		return 0, ErrInvalid
	}
	var expiry int64
	err := s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		if err := checkDispatch(ctx, tx, permit, now); err != nil {
			return err
		}
		clock := s.clockOverride()
		args := append([]any{clock, recoveryLifetime}, dispatchArgs(permit, clock)...)
		args = append(args, clock, recoveryLifetime)
		err := tx.QueryRowContext(ctx, `UPDATE operations SET recovery_expires=CASE WHEN recovery_expires=0
			THEN COALESCE(?,unixepoch())+? ELSE recovery_expires END`+dispatchCondition+`
			AND (CASE WHEN recovery_expires=0 THEN COALESCE(?,unixepoch())+? ELSE recovery_expires END)
				<= (SELECT max_recovery_expires FROM leases WHERE operation=operations.id AND closed=0)
            RETURNING recovery_expires`, args...).Scan(&expiry)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	return expiry, nil
}

func (s *Local) Commit(ctx context.Context, permit Permit, sealed SealedResult) error {
	if !validPermit(permit) || sealed.Fingerprint == (Digest{}) || sealed.Receipt == (Digest{}) || sealed.RecoveryExpires <= 0 ||
		sealed.EncapsulatedKey == ([32]byte{}) || len(sealed.Ciphertext) < 17 || len(sealed.Ciphertext) > 4096 {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		if sealed.RefreshExpires <= now {
			return ErrInvalid
		}
		if err := checkDispatch(ctx, tx, permit, now); err != nil {
			return err
		}
		if err := reserveFingerprint(ctx, tx, permit.ConnectionID, sealed.Fingerprint, sealed.RefreshExpires); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE connections SET generation=?,fingerprint=?,refresh_expires=?,awaiting_op=?
            WHERE app=? AND id=? AND generation=? AND status='active' AND awaiting_op=''`, generation(permit.Generation+1),
			sealed.Fingerprint[:], sealed.RefreshExpires, permit.OperationID, permit.ClientID, permit.ID, generation(permit.Generation))
		if err := one(result, err, ErrConflict); err != nil {
			return err
		}
		// Check the deadline at the last state-changing SQL statement. If the
		// deadline passed during this edit, roll back the generation and token fence.
		clock := s.clockOverride()
		args := append([]any{sealed.Receipt[:], sealed.EncapsulatedKey[:], sealed.Ciphertext}, dispatchArgs(permit, clock)...)
		args = append(args, sealed.RecoveryExpires, clock)
		result, err = tx.ExecContext(ctx, `UPDATE operations SET state='committed',receipt=?,encapsulated_key=?,ciphertext=?`+
			dispatchCondition+` AND started=1 AND recovery_expires=? AND recovery_expires>COALESCE(?,unixepoch())
				AND recovery_expires <= (SELECT max_recovery_expires FROM leases WHERE operation=operations.id AND closed=0)`, args...)
		return one(result, err, ErrConflict)
	})
}

func (s *Local) CloseDispatch(ctx context.Context, permit Permit, state State) error {
	if !validPermit(permit) || (state != Rejected && state != Uncertain) {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		if err := checkDispatch(ctx, tx, permit, now); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE connections SET status='inactive' WHERE app=? AND id=?`, permit.ClientID, permit.ID)
		if err := one(result, err, ErrConflict); err != nil {
			return err
		}
		result, err = tx.ExecContext(ctx, `UPDATE operations SET state=?`+dispatchCondition,
			append([]any{state}, dispatchArgs(permit, s.clockOverride())...)...)
		return one(result, err, ErrConflict)
	})
}

func validPermit(permit Permit) bool {
	return validScope(permit.Scope) && permit.Action == RotateAction && permit.Generation != math.MaxUint64 && authproto.Valid(permit.Owner)
}

func checkDispatch(ctx context.Context, tx *sql.Tx, permit Permit, now int64) error {
	c, err := readConnection(ctx, tx, permit.ConnectionID, now)
	if err != nil {
		return err
	}
	if !allows(c, permit.Scope) || c.Generation != permit.Generation || c.awaiting != "" {
		return ErrConflict
	}
	row, found, err := readOperation(ctx, tx, permit.OperationID)
	if err != nil {
		return err
	}
	if !found || !row.matches(permit.Scope) || row.at(now).State != DispatchRecorded || !authproto.Match(row.owner, permit.Owner) {
		return ErrConflict
	}
	return nil
}

// Recover consumes the scoped nonce and returns sealed bytes only from the
// same transaction that verifies the generation and payload eligibility.
func (s *Local) Recover(ctx context.Context, proof Proof, ref LeaseRef) (Recovery, error) {
	if !validScope(proof.Scope) || proof.Action != RecoverAction || proof.Generation == math.MaxUint64 || !ref.valid() {
		return Recovery{}, ErrInvalid
	}
	var out Recovery
	err := s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		c, err := readConnection(ctx, tx, proof.ConnectionID, now)
		if err != nil {
			return err
		}
		if !allows(c, proof.Scope) {
			return ErrConflict
		}
		lease, err := boundLease(ctx, tx, c, proof.Scope, ref)
		if err != nil {
			return err
		}
		row, found, err := readOperation(ctx, tx, proof.OperationID)
		if err != nil {
			return err
		}
		if found {
			if lease.closed || !row.matches(proof.Scope) {
				return ErrConflict
			}
			if row.RecoveryExpires > lease.maxExpiry {
				return ErrConflict
			}
			out.Operation, err = persistExpiry(ctx, tx, proof.Scope, row, now)
			if err != nil {
				return err
			}
			if out.State == Committed || out.State == Acknowledged {
				if c.Generation != proof.Generation+1 {
					return ErrConflict
				}
				next, err := hasDispatch(ctx, tx, proof.ConnectionID, c.Generation)
				if err != nil {
					return err
				}
				if next {
					return ErrConflict
				}
				out.Payload, err = s.recoverPayload(ctx, tx, proof.OperationID, row.sender)
				if err != nil {
					return err
				}
				if out.Payload == nil && out.State == Committed {
					out.State = PayloadExpired
				}
			}
		} else {
			if c.Status != Active || c.Generation != proof.Generation || c.awaiting != "" || c.RefreshExpires <= now || c.Generation == math.MaxUint64 {
				return ErrConflict
			}
			dispatched, err := hasDispatch(ctx, tx, proof.ConnectionID, proof.Generation)
			if err != nil {
				return err
			}
			if dispatched {
				return ErrConflict
			}
			out.State = Open
		}
		return consume(ctx, tx, proof, now)
	})
	if err != nil {
		return Recovery{}, err
	}
	return out, nil
}

func (s *Local) recoverPayload(ctx context.Context, tx *sql.Tx, id, sender string) (*RecoveryPayload, error) {
	payload := RecoveryPayload{SenderKeyID: sender}
	var enc []byte
	err := tx.QueryRowContext(ctx, `SELECT encapsulated_key,ciphertext FROM operations WHERE id=? AND
        state IN ('committed','acknowledged') AND ciphertext IS NOT NULL AND recovery_expires>COALESCE(?,unixepoch())
		AND recovery_expires <= (SELECT max_recovery_expires FROM leases WHERE operation=operations.id AND closed=0)`,
		id, s.clockOverride()).Scan(&enc, &payload.Ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		// The final eligibility read can cross the deadline after the earlier
		// state check. Record the lost eligibility before a clock correction.
		_, err = tx.ExecContext(ctx, `UPDATE operations SET state=CASE WHEN state='committed'
            THEN 'payload_expired' ELSE state END, encapsulated_key=NULL, ciphertext=NULL
            WHERE id=? AND state IN ('committed','acknowledged')`, id)
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if len(enc) != len(payload.EncapsulatedKey) {
		return nil, ErrUnavailable
	}
	copy(payload.EncapsulatedKey[:], enc)
	return &payload, nil
}

func hasDispatch(ctx context.Context, tx *sql.Tx, id ConnectionID, gen uint64) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE app=? AND connection=? AND generation=?)`,
		id.ClientID, id.ID, generation(gen)).Scan(&exists)
	return exists, err
}

// Persist expiry when a successful request observes it, even between cleanup
// passes. A later clock correction cannot reopen an observed terminal state.
func persistExpiry(ctx context.Context, tx *sql.Tx, scope Scope, row operationRow, now int64) (Operation, error) {
	op := row.at(now)
	switch {
	case row.State == DispatchRecorded && op.State == Uncertain:
		if _, err := tx.ExecContext(ctx, `UPDATE operations SET state='uncertain' WHERE id=?`, scope.OperationID); err != nil {
			return Operation{}, err
		}
		_, err := tx.ExecContext(ctx, `UPDATE connections SET status='inactive' WHERE app=? AND id=? AND generation=?`,
			scope.ClientID, scope.ID, generation(scope.Generation))
		return op, err
	case (row.State == Committed || row.State == Acknowledged) && now >= op.RecoveryExpires:
		_, err := tx.ExecContext(ctx, `UPDATE operations SET state=?, encapsulated_key=NULL, ciphertext=NULL
            WHERE id=? AND ciphertext IS NOT NULL`, op.State, scope.OperationID)
		return op, err
	default:
		return op, nil
	}
}

func (s *Local) Acknowledge(ctx context.Context, proof Proof, ref LeaseRef, receipt Digest) error {
	if !validScope(proof.Scope) || proof.Action != AckAction || proof.Generation == math.MaxUint64 || !ref.valid() || receipt == (Digest{}) {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		c, err := readConnection(ctx, tx, proof.ConnectionID, now)
		if err != nil {
			return err
		}
		if !allows(c, proof.Scope) {
			return ErrConflict
		}
		lease, err := boundLease(ctx, tx, c, proof.Scope, ref)
		if err != nil {
			return err
		}
		if lease.closed {
			return ErrConflict
		}
		row, found, err := readOperation(ctx, tx, proof.OperationID)
		if err != nil {
			return err
		}
		state := row.at(now).State
		if !found || !row.matches(proof.Scope) || subtle.ConstantTimeCompare(row.receipt, receipt[:]) != 1 ||
			(state != Committed && state != PayloadExpired && state != Acknowledged) {
			return ErrConflict
		}
		if err := consume(ctx, tx, proof, now); err != nil || state == Acknowledged {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE connections SET awaiting_op='' WHERE app=? AND id=? AND awaiting_op=?
            AND generation=?`, proof.ClientID, proof.ID, proof.OperationID, generation(proof.Generation+1))
		if err := one(result, err, ErrConflict); err != nil {
			return err
		}
		result, err = tx.ExecContext(ctx, `UPDATE operations SET state='acknowledged' WHERE id=?`, proof.OperationID)
		return one(result, err, ErrConflict)
	})
}

func (s *Local) Cleanup(ctx context.Context) error {
	return s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		for _, query := range []string{
			`DELETE FROM challenge_replays WHERE expires<=?`,
			`DELETE FROM challenges WHERE expires<=?`,
			`UPDATE leases SET closed=1 WHERE closed=0 AND claim_before<=?
				AND NOT EXISTS (SELECT 1 FROM operations WHERE id=leases.operation)`,
			`UPDATE operations SET state='uncertain' WHERE state='dispatch_recorded' AND dispatch_until<=?`,
			`UPDATE connections SET status='inactive' WHERE status='enrollment_pending' AND enrollment_expires<=?`,
			`UPDATE operations SET state=CASE WHEN state='committed' THEN 'payload_expired' ELSE state END,
                encapsulated_key=NULL, ciphertext=NULL WHERE recovery_expires<=? AND ciphertext IS NOT NULL`,
		} {
			if _, err := tx.ExecContext(ctx, query, now); err != nil {
				return err
			}
		}
		// Keep connection identities, spent fingerprints, and operation claims
		// as fences. No cleanup can make a generation dispatchable again.
		_, err := tx.ExecContext(ctx, `UPDATE connections AS c SET status='inactive' WHERE status='active'
            AND EXISTS (SELECT 1 FROM operations AS o WHERE o.app=c.app AND o.connection=c.id
            AND o.generation=c.generation AND o.state='uncertain')`)
		return err
	})
}
