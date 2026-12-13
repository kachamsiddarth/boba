// Package refreshstore defines the transactional boundary of broker refresh.
// Callers authenticate signed requests before invoking the store. The store
// rechecks the persisted identity, scope, and replay state inside transactions.
package refreshstore

import (
	"context"
	"errors"

	"boba/internal/authproto"
)

var (
	ErrInvalid     = errors.New("invalid refresh store input")
	ErrConflict    = errors.New("refresh state or identity conflict")
	ErrReplay      = errors.New("refresh nonce unavailable")
	ErrUnavailable = errors.New("refresh storage unavailable")
	ErrFenced      = errors.New("refresh store history is fenced")
)

type State string

const (
	Open             State = "open" // An eligible generation without a dispatch record.
	DispatchRecorded State = "dispatch_recorded"
	Committed        State = "committed"
	Rejected         State = "rejected"
	Uncertain        State = "uncertain"
	PayloadExpired   State = "payload_expired"
	Acknowledged     State = "acknowledged"
)

type Enrollment string

const (
	EnrollmentPending Enrollment = "enrollment_pending"
	Active            Enrollment = "active"
	Inactive          Enrollment = "inactive"
)

type Action string

const (
	ActivateAction Action = "activate_enrollment"
	RotateAction   Action = "rotate"
	RecoverAction  Action = "recover"
	AckAction      Action = "ack"
)

// Digest is a SHA-256 receipt digest or a broker-keyed refresh-token fingerprint.
// The same App must use one fingerprint namespace across all broker instances.
type Digest [32]byte

type ConnectionID struct{ ClientID, ID string }

// Registration is passed only after the browser exchange verifies account and
// signing-key possession. Time fields on store inputs and outputs use Unix seconds.
type Registration struct {
	ConnectionID
	Origin, AccountID, EnrollmentID string
	Key                             authproto.PublicKey
	Receipt, Fingerprint            Digest
	RefreshExpires                  int64
}

type Connection struct {
	ConnectionID
	Origin, AccountID, EnrollmentID   string
	Key                               authproto.PublicKey
	Status                            Enrollment
	Generation                        uint64
	EnrollmentExpires, RefreshExpires int64
}

type Scope struct {
	ConnectionID
	KeyID, OperationID string
	Generation         uint64
	Action             Action
}

// ChallengeRequest describes an already verified challenge signature. Client
// nonce must match the signature parameter. Proof is verified against the
// exact challenge returned by IssueChallenge before use by its caller.
type ChallengeRequest struct {
	Scope
	ClientNonce      string
	Created, Expires int64
}

type Challenge struct {
	Scope
	ClientNonce string
	Nonce       authproto.Nonce
}

type Proof struct {
	Scope
	Nonce authproto.Nonce
}

type Rotate struct {
	Proof
	Fingerprint Digest
	SenderKeyID string
	Recipient   [32]byte
}

type Operation struct {
	State                          State
	DispatchUntil, RecoveryExpires int64
}

// Permit is returned only after a first claim commits. An ordinary state read
// or repeated claim never returns a permit. Owner is private to the caller
// holding the permit and must not be surfaced in a response or log.
type Permit struct {
	Scope
	Owner string
}

type Claim struct {
	Operation
	Permit *Permit
}

type Recovery struct {
	Operation
	Payload *RecoveryPayload
}

type RecoveryPayload struct {
	SenderKeyID     string
	EncapsulatedKey [32]byte
	Ciphertext      []byte
}

// SealedResult accepts only an already encrypted result. Encryption and
// payload delivery belong to the protocol layer, outside this store.
type SealedResult struct {
	Fingerprint, Receipt Digest
	RefreshExpires       int64
	RecoveryExpires      int64
	EncapsulatedKey      [32]byte
	Ciphertext           []byte
}

type Store interface {
	Register(context.Context, Registration) error
	Connection(context.Context, ConnectionID) (Connection, error)
	IssueChallenge(context.Context, ChallengeRequest) (Challenge, error)
	Challenge(context.Context, Scope, string) (Challenge, error)
	Activate(context.Context, Proof, Digest) error
	Claim(context.Context, Rotate) (Claim, error)
	// Dispatch invokes send at most once per permit under the authority guard.
	// send must perform a single bounded, synchronous attempt, respect the
	// supplied context, and must not call the store or start a background send.
	Dispatch(context.Context, Permit, func(context.Context)) error
	// PrepareSeal fixes the recovery expiry before encryption. Its return value
	// must be used in the authenticated envelope and passed to Commit unchanged.
	PrepareSeal(context.Context, Permit) (int64, error)
	Commit(context.Context, Permit, SealedResult) error
	CloseDispatch(context.Context, Permit, State) error
	Recover(context.Context, Proof) (Recovery, error)
	Acknowledge(context.Context, Proof, Digest) error
	Cleanup(context.Context) error
}
