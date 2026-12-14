package authbroker

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

const (
	RefreshChallengePath         = "/v1/github/refresh/challenge"
	RefreshRecoverPath           = "/v1/github/refresh/recover"
	RefreshAckPath               = "/v1/github/refresh/ack"
	refreshRecoveryResponseLimit = 8192
)

type RefreshChallengeScope struct {
	RefreshScope
	AccountID   string              `json:"account_id"`
	Origin      string              `json:"origin"`
	Action      refreshstore.Action `json:"action"`
	ClientNonce string              `json:"client_nonce"`
}

type RefreshChallengeInput struct {
	RefreshChallengeScope
	Issued  int64 `json:"issued"`
	Expires int64 `json:"expires"`
}

type RefreshChallengeResponse struct {
	RefreshChallengeScope
	authproto.Nonce
}

type RefreshBoundResponse struct {
	RefreshScope
	LeaseID     string `json:"lease_id"`
	LeaseDigest string `json:"lease_digest"`
	AccountID   string `json:"account_id"`
	Origin      string `json:"origin"`
}

// RefreshOperationStatus is also the approved future rotate response. The
// disabled rotate handler does not sign a successful status.
type RefreshOperationStatus struct {
	RefreshBoundResponse
	State         refreshstore.State `json:"state"`
	DispatchUntil *int64             `json:"dispatch_until"`
}

type RefreshRecoveryResult struct {
	Context         json.RawMessage `json:"context"`
	EncapsulatedKey string          `json:"encapsulated_key"`
	Ciphertext      string          `json:"ciphertext"`
}

type RefreshRecoveryResponse struct {
	RefreshOperationStatus
	Result *RefreshRecoveryResult `json:"result"`
}

type RefreshAckInput struct {
	RefreshTerminalInput
	Receipt string `json:"receipt"`
}

type RefreshAckResponse struct {
	RefreshBoundResponse
	State refreshstore.State `json:"state"`
}

func (RefreshRotateInput) Format(w fmt.State, _ rune) {
	_, _ = io.WriteString(w, "[refresh rotate redacted]")
}
func (RefreshRotateInput) LogValue() slog.Value { return slog.StringValue("[refresh rotate redacted]") }
func (RefreshAckInput) Format(w fmt.State, _ rune) {
	_, _ = io.WriteString(w, "[refresh acknowledgment redacted]")
}
func (RefreshAckInput) LogValue() slog.Value {
	return slog.StringValue("[refresh acknowledgment redacted]")
}

func (s *RefreshLeases) IssueChallenge(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	var in RefreshChallengeInput
	if len(body) > protocolRequestLimit || authproto.Decode(body, &in) != nil || !authproto.Valid(in.ClientNonce) ||
		!authproto.ValidGitHubAccountID(in.AccountID) || in.Origin != s.origin {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	switch in.Action {
	case refreshstore.LeaseAction, refreshstore.RotateAction, refreshstore.RecoverAction, refreshstore.AckAction, refreshstore.TerminalAction:
	default:
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	scope, c, err := s.scopedConnection(r, in.RefreshScope, in.Action, RefreshChallengePath)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	if c.AccountID != in.AccountID {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	client := authproto.Nonce{Value: in.ClientNonce, Issued: in.Issued, Expires: in.Expires}
	err = s.store.WithLeaseAuthority(r.Context(), func(now int64) error {
		if in.Expires <= now {
			return refreshstore.ErrReplay
		}
		if !authproto.VerifyChallengeRequest(r, body, s.origin+RefreshChallengePath, c.Key, client, time.Unix(now, 0)) {
			return refreshstore.ErrInvalid
		}
		return nil
	})
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	challenge, err := s.store.IssueChallenge(r.Context(), refreshstore.ChallengeRequest{Scope: scope, ClientNonce: in.ClientNonce,
		Created: in.Issued, Expires: in.Expires, Origin: in.Origin, AccountID: in.AccountID})
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	data, err := authproto.CanonicalProtocolJSON(RefreshChallengeResponse{RefreshChallengeScope: in.RefreshChallengeScope, Nonce: challenge.Nonce})
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	return s.sign(r.Context(), data, body, RefreshChallengePath, authproto.RefreshChallengeSignatureTag)
}

func (s *RefreshLeases) Recover(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	var in RefreshTerminalInput
	if len(body) > protocolRequestLimit || authproto.Decode(body, &in) != nil {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	ref, err := in.ref()
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	proof, c, err := s.verify(r, body, in.RefreshRequestScope, refreshstore.RecoverAction, RefreshRecoverPath)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	got, err := s.store.Recover(r.Context(), proof, ref)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	out := RefreshRecoveryResponse{RefreshOperationStatus: RefreshOperationStatus{RefreshBoundResponse: in.bound(c), State: got.State}}
	if got.DispatchUntil != 0 {
		out.DispatchUntil = &got.DispatchUntil
	}
	if payload := got.Payload; payload != nil {
		context := recovery.Context{Operation: recovery.Operation{
			Connection:  recovery.Connection{Origin: c.Origin, ClientID: c.ClientID, AccountID: c.AccountID, ConnectionID: c.ID, SigningKeyID: proof.KeyID},
			OperationID: proof.OperationID, ExpectedGeneration: proof.Generation, SenderKeyID: payload.SenderKeyID},
			RecoveryExpires: got.RecoveryExpires}
		encoded, err := context.Canonical()
		if err != nil {
			return SignedRefreshResponse{}, refreshstore.ErrUnavailable
		}
		out.Result = &RefreshRecoveryResult{Context: encoded, EncapsulatedKey: base64.RawURLEncoding.EncodeToString(payload.EncapsulatedKey[:]),
			Ciphertext: base64.RawURLEncoding.EncodeToString(payload.Ciphertext)}
	}
	data, err := authproto.CanonicalProtocolJSON(out)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	return s.sign(r.Context(), data, body, RefreshRecoverPath, authproto.RefreshRecoverSignatureTag)
}

func (s *RefreshLeases) Ack(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	var in RefreshAckInput
	if len(body) > protocolRequestLimit || authproto.Decode(body, &in) != nil || !authproto.Valid(in.Receipt) {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	ref, err := in.ref()
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	proof, c, err := s.verify(r, body, in.RefreshRequestScope, refreshstore.AckAction, RefreshAckPath)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	if err := s.store.Acknowledge(r.Context(), proof, ref, sha256.Sum256([]byte(in.Receipt))); err != nil {
		return SignedRefreshResponse{}, err
	}
	data, err := authproto.CanonicalProtocolJSON(RefreshAckResponse{RefreshBoundResponse: in.bound(c), State: refreshstore.Acknowledged})
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	return s.sign(r.Context(), data, body, RefreshAckPath, authproto.RefreshAckSignatureTag)
}

func (in RefreshTerminalInput) bound(c refreshstore.Connection) RefreshBoundResponse {
	return RefreshBoundResponse{RefreshScope: in.RefreshScope, LeaseID: in.LeaseID, LeaseDigest: in.LeaseDigest,
		AccountID: c.AccountID, Origin: c.Origin}
}
