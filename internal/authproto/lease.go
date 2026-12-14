package authproto

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strconv"
)

const (
	LeaseProtocol          = "boba-github-refresh-lease-v1"
	TerminalProtocol       = "boba-github-refresh-terminal-v1"
	LeaseClaimSeconds      = 60
	RefreshDispatchSeconds = 30
	RefreshRecoverySeconds = 86400
)

// LeaseTuple is ordered by JSON key for the restricted JCS string encoding.
type LeaseTuple struct {
	AccountID          string `json:"account_id"`
	ClientID           string `json:"client_id"`
	ConnectionID       string `json:"connection_id"`
	ExpectedGeneration string `json:"expected_generation"`
	OperationID        string `json:"operation_id"`
	Origin             string `json:"origin"`
	RecipientKeyID     string `json:"recipient_key_id"`
	SigningKeyID       string `json:"signing_key_id"`
}

type RefreshLease struct {
	AccountID          string `json:"account_id"`
	ClaimBefore        string `json:"claim_before"`
	ClientID           string `json:"client_id"`
	ConnectionID       string `json:"connection_id"`
	ExpectedGeneration string `json:"expected_generation"`
	IssuedAt           string `json:"issued_at"`
	LeaseID            string `json:"lease_id"`
	MaxRecoveryExpires string `json:"max_recovery_expires_at"`
	OperationID        string `json:"operation_id"`
	Origin             string `json:"origin"`
	Protocol           string `json:"protocol"`
	RecipientKeyID     string `json:"recipient_key_id"`
	SigningKeyID       string `json:"signing_key_id"`
}

func (l RefreshLease) Tuple() LeaseTuple {
	return LeaseTuple{l.AccountID, l.ClientID, l.ConnectionID, l.ExpectedGeneration, l.OperationID,
		l.Origin, l.RecipientKeyID, l.SigningKeyID}
}

func NewRefreshLease(t LeaseTuple, now int64) RefreshLease {
	return RefreshLease{
		AccountID: t.AccountID, ClaimBefore: strconv.FormatInt(now+LeaseClaimSeconds, 10), ClientID: t.ClientID,
		ConnectionID: t.ConnectionID, ExpectedGeneration: t.ExpectedGeneration, IssuedAt: strconv.FormatInt(now, 10),
		LeaseID: Random(), MaxRecoveryExpires: strconv.FormatInt(now+LeaseClaimSeconds+RefreshDispatchSeconds+RefreshRecoverySeconds, 10),
		OperationID: t.OperationID, Origin: t.Origin, Protocol: LeaseProtocol, RecipientKeyID: t.RecipientKeyID, SigningKeyID: t.SigningKeyID,
	}
}

func (l RefreshLease) Canonical() ([]byte, error) {
	i, ie := strconv.ParseInt(l.IssuedAt, 10, 64)
	g, ge := strconv.ParseUint(l.ExpectedGeneration, 10, 64)
	_, oe := Origin(l.Origin)
	if l.Protocol != LeaseProtocol || ie != nil || i <= 0 || i > 253402300799-LeaseClaimSeconds-RefreshDispatchSeconds-RefreshRecoverySeconds ||
		l.IssuedAt != strconv.FormatInt(i, 10) ||
		l.ClaimBefore != strconv.FormatInt(i+LeaseClaimSeconds, 10) ||
		l.MaxRecoveryExpires != strconv.FormatInt(i+LeaseClaimSeconds+RefreshDispatchSeconds+RefreshRecoverySeconds, 10) ||
		ge != nil || g == ^uint64(0) || l.ExpectedGeneration != strconv.FormatUint(g, 10) || oe != nil ||
		!ValidGitHubClientID(l.ClientID) || !ValidGitHubAccountID(l.AccountID) ||
		!Valid(l.ConnectionID) || !Valid(l.OperationID) || !Valid(l.LeaseID) ||
		!Valid(l.RecipientKeyID) || !Valid(l.SigningKeyID) {
		return nil, ErrRequest
	}
	return json.Marshal(l)
}

func ParseRefreshLease(body []byte) (RefreshLease, error) {
	var lease RefreshLease
	if len(body) > 2048 || Decode(body, &lease) != nil {
		return RefreshLease{}, ErrRequest
	}
	if canonical, err := lease.Canonical(); err != nil || !bytes.Equal(canonical, body) {
		return RefreshLease{}, ErrRequest
	}
	return lease, nil
}

func (l RefreshLease) Digest() ([32]byte, error) {
	body, err := l.Canonical()
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(body), nil
}

type TerminalReason string

const (
	UnusedClosed      TerminalReason = "unused_closed"
	DispatchTerminal  TerminalReason = "dispatch_terminal"
	PayloadIneligible TerminalReason = "payload_ineligible"
)

type TerminalDisposition struct {
	Lease       RefreshLease   `json:"lease"`
	LeaseDigest string         `json:"lease_digest"`
	Protocol    string         `json:"protocol"`
	Reason      TerminalReason `json:"reason"`
}
