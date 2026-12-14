// Package recovery implements the authenticated GitHub refresh envelope.
// It does not perform network I/O or persist credentials or key material.
package recovery

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strconv"

	"boba/internal/authproto"
)

const (
	Info            = "boba-github-refresh-recovery-v1"
	maxContextBytes = 2048
	maxUnixTime     = 253402300799
)

var (
	ErrContext  = errors.New("invalid refresh recovery context")
	ErrKey      = errors.New("invalid refresh recovery key")
	ErrManifest = errors.New("invalid refresh sender-key manifest")
	ErrEnvelope = errors.New("invalid refresh recovery envelope")
)

type Connection struct {
	Origin, ClientID, AccountID, ConnectionID, SigningKeyID string
}

func (c Connection) valid() bool {
	_, err := authproto.Origin(c.Origin)
	return err == nil && len(c.Origin) <= 1024 && authproto.ValidGitHubClientID(c.ClientID) && authproto.ValidGitHubAccountID(c.AccountID) &&
		authproto.Valid(c.ConnectionID) && authproto.Valid(c.SigningKeyID)
}

// Operation may be pinned before the store assigns the recovery expiry.
type Operation struct {
	Connection
	OperationID, SenderKeyID string
	ExpectedGeneration       uint64
}

func (o Operation) valid() bool {
	return o.Connection.valid() && authproto.Valid(o.OperationID) && authproto.Valid(o.SenderKeyID) &&
		o.ExpectedGeneration < math.MaxUint64
}

type Context struct {
	Operation
	RecoveryExpires int64
}

// All JSON keys are in JCS order and all permitted values are ASCII strings
// with no escapes. Generations are decimal strings to retain all 64 bits.
type contextJSON struct {
	AccountID          string `json:"account_id"`
	ClientID           string `json:"client_id"`
	ConnectionID       string `json:"connection_id"`
	ExpectedGeneration string `json:"expected_generation"`
	OperationID        string `json:"operation_id"`
	Origin             string `json:"origin"`
	RecoveryExpires    string `json:"recovery_expires_at"`
	ResultGeneration   string `json:"result_generation"`
	SenderKeyID        string `json:"sender_key_id"`
	SigningKeyID       string `json:"signing_key_id"`
}

func validTime(value int64) bool { return value > 0 && value <= maxUnixTime }

func (c Context) Canonical() ([]byte, error) {
	if !c.Operation.valid() || !validTime(c.RecoveryExpires) {
		return nil, ErrContext
	}
	return json.Marshal(contextJSON{
		AccountID: c.AccountID, ClientID: c.ClientID, ConnectionID: c.ConnectionID,
		ExpectedGeneration: strconv.FormatUint(c.ExpectedGeneration, 10), OperationID: c.OperationID, Origin: c.Origin,
		RecoveryExpires: strconv.FormatInt(c.RecoveryExpires, 10), ResultGeneration: strconv.FormatUint(c.ExpectedGeneration+1, 10),
		SenderKeyID: c.SenderKeyID, SigningKeyID: c.SigningKeyID,
	})
}

func ParseContext(data []byte) (Context, error) {
	var wire contextJSON
	if len(data) > maxContextBytes || authproto.Decode(data, &wire) != nil {
		return Context{}, ErrContext
	}
	gen, genErr := strconv.ParseUint(wire.ExpectedGeneration, 10, 64)
	expires, timeErr := strconv.ParseInt(wire.RecoveryExpires, 10, 64)
	if genErr != nil || timeErr != nil {
		return Context{}, ErrContext
	}
	c := Context{Operation: Operation{
		Connection: Connection{Origin: wire.Origin, ClientID: wire.ClientID, AccountID: wire.AccountID,
			ConnectionID: wire.ConnectionID, SigningKeyID: wire.SigningKeyID},
		OperationID: wire.OperationID, SenderKeyID: wire.SenderKeyID, ExpectedGeneration: gen,
	}, RecoveryExpires: expires}
	canonical, err := c.Canonical()
	if err != nil || !bytes.Equal(data, canonical) {
		return Context{}, ErrContext
	}
	return c, nil
}
