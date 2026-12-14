package refreshstore

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"strconv"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

type LeaseRef struct {
	LeaseID     string
	LeaseDigest Digest
}

func (ref LeaseRef) valid() bool {
	return authproto.Valid(ref.LeaseID) && ref.LeaseDigest != (Digest{})
}

type LeaseRequest struct {
	Proof
	Origin, AccountID string
	Recipient         [32]byte
}

type TerminalRequest struct {
	Proof
	LeaseRef
}

// LeaseStore accepts only inputs authenticated by the protocol layer.
type LeaseStore interface {
	Connection(context.Context, ConnectionID) (Connection, error)
	Challenge(context.Context, Scope, string) (Challenge, error)
	IssueLease(context.Context, LeaseRequest) (authproto.RefreshLease, error)
	Terminal(context.Context, TerminalRequest) (authproto.TerminalDisposition, error)
	// WithLeaseAuthority holds the restore fence during a bounded local signing
	// callback. The callback must not reenter storage or perform network I/O.
	WithLeaseAuthority(context.Context, func(now int64) error) error
}

func (s *Local) WithLeaseAuthority(ctx context.Context, sign func(int64) error) error {
	if sign == nil {
		return ErrInvalid
	}
	return s.guard(ctx, false, func(_ *sql.Tx, now int64) error { return sign(now) })
}

type leaseRow struct {
	authproto.RefreshLease
	digest      Digest
	claimBefore int64
	maxExpiry   int64
	closed      bool
}

func readLease(ctx context.Context, tx *sql.Tx, operation string) (leaseRow, bool, error) {
	var row leaseRow
	var body []byte
	var id, app, connection string
	err := tx.QueryRowContext(ctx, `SELECT body,lease_id,app,connection,claim_before,max_recovery_expires,closed
		FROM leases WHERE operation=?`, operation).Scan(&body, &id, &app, &connection, &row.claimBefore, &row.maxExpiry, &row.closed)
	if errors.Is(err, sql.ErrNoRows) {
		return leaseRow{}, false, nil
	}
	if err != nil {
		return leaseRow{}, false, err
	}
	l, err := authproto.ParseRefreshLease(body)
	if err != nil || l.OperationID != operation || l.LeaseID != id || l.ClientID != app || l.ConnectionID != connection ||
		l.ClaimBefore != strconv.FormatInt(row.claimBefore, 10) || l.MaxRecoveryExpires != strconv.FormatInt(row.maxExpiry, 10) {
		return leaseRow{}, false, ErrUnavailable
	}
	row.RefreshLease = l
	row.digest, err = l.Digest()
	return row, true, err
}

func leaseTuple(c connectionRow, scope Scope, recipient string) authproto.LeaseTuple {
	return authproto.LeaseTuple{AccountID: c.AccountID, ClientID: c.ClientID, ConnectionID: c.ID,
		ExpectedGeneration: generation(scope.Generation), OperationID: scope.OperationID, Origin: c.Origin,
		RecipientKeyID: recipient, SigningKeyID: scope.KeyID}
}

func (r leaseRow) matches(c connectionRow, scope Scope, ref LeaseRef) bool {
	return authproto.Match(r.LeaseID, ref.LeaseID) && subtle.ConstantTimeCompare(r.digest[:], ref.LeaseDigest[:]) == 1 &&
		r.Tuple() == leaseTuple(c, scope, r.RecipientKeyID)
}

func (s *Local) IssueLease(ctx context.Context, req LeaseRequest) (authproto.RefreshLease, error) {
	recipient, err := recovery.SenderKeyID(req.Recipient[:])
	if err != nil || !validScope(req.Scope) || req.Action != LeaseAction || req.Generation == ^uint64(0) {
		return authproto.RefreshLease{}, ErrInvalid
	}
	var out authproto.RefreshLease
	err = s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		c, err := readConnection(ctx, tx, req.ConnectionID, now)
		if err != nil {
			return err
		}
		if !authproto.Match(c.Key.ID(), req.KeyID) || c.Origin != req.Origin || c.AccountID != req.AccountID {
			return ErrConflict
		}
		tuple := leaseTuple(c, req.Scope, recipient)
		row, found, err := readLease(ctx, tx, req.OperationID)
		if err != nil {
			return err
		}
		if found && row.Tuple() != tuple {
			return ErrConflict
		}
		if err := consume(ctx, tx, req.Proof, now); err != nil {
			return err
		}
		if found {
			out = row.RefreshLease
			return nil
		}
		if c.Status != Active || c.Generation != req.Generation || c.RefreshExpires <= now {
			return ErrConflict
		}
		out = authproto.NewRefreshLease(tuple, now)
		body, err := out.Canonical()
		if err != nil {
			return ErrUnavailable
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO leases
			(operation,lease_id,app,connection,claim_before,max_recovery_expires,body) VALUES (?,?,?,?,?,?,?)`,
			out.OperationID, out.LeaseID, out.ClientID, out.ConnectionID, now+authproto.LeaseClaimSeconds,
			now+authproto.LeaseClaimSeconds+dispatchLifetime+recoveryLifetime, body)
		return err
	})
	if err != nil {
		return authproto.RefreshLease{}, err
	}
	return out, nil
}

func (s *Local) Terminal(ctx context.Context, req TerminalRequest) (authproto.TerminalDisposition, error) {
	if !validScope(req.Scope) || req.Action != TerminalAction || !req.LeaseRef.valid() || req.Generation == ^uint64(0) {
		return authproto.TerminalDisposition{}, ErrInvalid
	}
	var out authproto.TerminalDisposition
	err := s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		c, err := readConnection(ctx, tx, req.ConnectionID, now)
		if err != nil {
			return err
		}
		lease, found, err := readLease(ctx, tx, req.OperationID)
		if err != nil {
			return err
		}
		if !found || !allows(c, req.Scope) || !lease.matches(c, req.Scope, req.LeaseRef) {
			return ErrConflict
		}
		if err := consume(ctx, tx, req.Proof, now); err != nil {
			return err
		}
		row, dispatched, err := readOperation(ctx, tx, req.OperationID)
		if err != nil {
			return err
		}
		reason, err := terminalReason(ctx, tx, c, req.Scope, row, dispatched, now)
		if err != nil {
			return err
		}
		out = authproto.TerminalDisposition{Lease: lease.RefreshLease, LeaseDigest: base64.RawURLEncoding.EncodeToString(lease.digest[:]),
			Protocol: authproto.TerminalProtocol, Reason: reason}
		return nil
	})
	if err != nil {
		return authproto.TerminalDisposition{}, err
	}
	return out, nil
}

func terminalReason(ctx context.Context, tx *sql.Tx, c connectionRow, scope Scope, row operationRow, dispatched bool, now int64) (authproto.TerminalReason, error) {
	if !dispatched {
		result, err := tx.ExecContext(ctx, `UPDATE leases SET closed=1 WHERE operation=?`, scope.OperationID)
		return authproto.UnusedClosed, one(result, err, ErrConflict)
	}
	if !row.matches(scope) {
		return "", ErrConflict
	}
	op, err := persistExpiry(ctx, tx, scope, row, now)
	if err != nil {
		return "", err
	}
	switch op.State {
	case Rejected, Uncertain:
		if row.hasPayload {
			return "", ErrUnavailable
		}
		return authproto.DispatchTerminal, nil
	case PayloadExpired:
		return authproto.PayloadIneligible, nil
	case Committed, Acknowledged:
		if row.hasPayload && now < op.RecoveryExpires && c.Generation <= scope.Generation+1 {
			next, err := hasDispatch(ctx, tx, scope.ConnectionID, scope.Generation+1)
			if err != nil {
				return "", err
			}
			if !next {
				return "", ErrConflict
			}
		}
		// Retire bytes durably before attesting to expiry or supersession.
		result, err := tx.ExecContext(ctx, `UPDATE operations SET
			state=CASE WHEN state='committed' THEN 'payload_expired' ELSE state END,
			encapsulated_key=NULL,ciphertext=NULL WHERE id=?`, scope.OperationID)
		return authproto.PayloadIneligible, one(result, err, ErrConflict)
	default:
		return "", ErrConflict
	}
}
