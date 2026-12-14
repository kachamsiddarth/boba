package authbroker

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
)

const (
	RefreshLeasePath    = "/v1/github/refresh/lease"
	RefreshRotatePath   = "/v1/github/refresh/rotate"
	RefreshTerminalPath = "/v1/github/refresh/terminal"
)

// RefreshLeases is a protocol service for a future transport. It does not
// register routes, exchange GitHub tokens, or retain credential material.
type RefreshLeases struct {
	store  refreshLeaseStore
	origin string
	key    ed25519.PrivateKey
}

type refreshLeaseStore interface {
	refreshstore.LeaseStore
	Claim(context.Context, refreshstore.Rotate) (refreshstore.Claim, error)
}

func NewRefreshLeases(store refreshLeaseStore, origin string, key ed25519.PrivateKey) (*RefreshLeases, error) {
	if _, err := authproto.Origin(origin); err != nil || store == nil || len(key) != ed25519.PrivateKeySize {
		return nil, authproto.ErrRequest
	}
	return &RefreshLeases{store, origin, append(ed25519.PrivateKey(nil), key...)}, nil
}

type RefreshRequestScope struct {
	ClientID           string `json:"client_id"`
	ConnectionID       string `json:"connection_id"`
	OperationID        string `json:"operation_id"`
	ExpectedGeneration string `json:"expected_generation"`
	SigningKeyID       string `json:"signing_key_id"`
	Nonce              string `json:"nonce"`
}

type RefreshLeaseInput struct {
	RefreshRequestScope
	AccountID          string `json:"account_id"`
	RecipientPublicKey string `json:"recipient_public_key"`
}

type RefreshTerminalInput struct {
	RefreshRequestScope
	LeaseID     string `json:"lease_id"`
	LeaseDigest string `json:"lease_digest"`
}

type RefreshRotateInput struct {
	RefreshTerminalInput
	RecipientPublicKey string `json:"recipient_public_key"`
	SenderKeyID        string `json:"sender_key_id"`
}

type SignedRefreshResponse struct {
	Body   []byte
	Header http.Header
}

func (s *RefreshLeases) Issue(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	var in RefreshLeaseInput
	if len(body) > 2048 || authproto.Decode(body, &in) != nil || !authproto.Valid(in.RecipientPublicKey) {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	proof, err := s.verify(r, body, in.RefreshRequestScope, refreshstore.LeaseAction, RefreshLeasePath)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	raw, _ := base64.RawURLEncoding.Strict().DecodeString(in.RecipientPublicKey)
	lease, err := s.store.IssueLease(r.Context(), refreshstore.LeaseRequest{Proof: proof, Origin: s.origin,
		AccountID: in.AccountID, Recipient: [32]byte(raw)})
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	data, err := lease.Canonical()
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	return s.sign(r.Context(), data, body, RefreshLeasePath, authproto.LeaseSignatureTag)
}

// Claim requires the broker-derived fingerprint of the presented token. The
// fingerprint is supplied by the trusted caller, never decoded from client JSON.
func (s *RefreshLeases) Claim(r *http.Request, body []byte, fingerprint refreshstore.Digest) (refreshstore.Claim, error) {
	var in RefreshRotateInput
	if len(body) > 2048 || authproto.Decode(body, &in) != nil || !authproto.Valid(in.RecipientPublicKey) {
		return refreshstore.Claim{}, authproto.ErrRequest
	}
	ref, err := in.ref()
	if err != nil {
		return refreshstore.Claim{}, err
	}
	proof, err := s.verify(r, body, in.RefreshRequestScope, refreshstore.RotateAction, RefreshRotatePath)
	if err != nil {
		return refreshstore.Claim{}, err
	}
	raw, _ := base64.RawURLEncoding.Strict().DecodeString(in.RecipientPublicKey)
	return s.store.Claim(r.Context(), refreshstore.Rotate{Proof: proof, LeaseRef: ref, Fingerprint: fingerprint,
		Recipient: [32]byte(raw), SenderKeyID: in.SenderKeyID})
}

func (s *RefreshLeases) Terminal(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	var in RefreshTerminalInput
	if len(body) > 2048 || authproto.Decode(body, &in) != nil {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	ref, err := in.ref()
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	proof, err := s.verify(r, body, in.RefreshRequestScope, refreshstore.TerminalAction, RefreshTerminalPath)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	out, err := s.store.Terminal(r.Context(), refreshstore.TerminalRequest{Proof: proof, LeaseRef: ref})
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	data, err := json.Marshal(out)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	return s.sign(r.Context(), data, body, RefreshTerminalPath, authproto.TerminalSignatureTag)
}

func (in RefreshTerminalInput) ref() (refreshstore.LeaseRef, error) {
	if !authproto.Valid(in.LeaseDigest) || !authproto.Valid(in.LeaseID) {
		return refreshstore.LeaseRef{}, authproto.ErrRequest
	}
	digest, _ := base64.RawURLEncoding.Strict().DecodeString(in.LeaseDigest)
	return refreshstore.LeaseRef{LeaseID: in.LeaseID, LeaseDigest: [32]byte(digest)}, nil
}

func (s *RefreshLeases) verify(r *http.Request, body []byte, in RefreshRequestScope, action refreshstore.Action, path string) (refreshstore.Proof, error) {
	gen, err := strconv.ParseUint(in.ExpectedGeneration, 10, 64)
	if r == nil || r.URL == nil || r.URL.String() != s.origin+path && r.URL.String() != path ||
		err != nil || strconv.FormatUint(gen, 10) != in.ExpectedGeneration || !authproto.Valid(in.Nonce) {
		return refreshstore.Proof{}, authproto.ErrRequest
	}
	ctx := r.Context()
	scope := refreshstore.Scope{ConnectionID: refreshstore.ConnectionID{ClientID: in.ClientID, ID: in.ConnectionID},
		KeyID: in.SigningKeyID, OperationID: in.OperationID, Generation: gen, Action: action}
	c, err := s.store.Connection(ctx, scope.ConnectionID)
	if err != nil {
		return refreshstore.Proof{}, err
	}
	if c.Origin != s.origin || !authproto.Match(c.Key.ID(), scope.KeyID) {
		return refreshstore.Proof{}, authproto.ErrRequest
	}
	challenge, err := s.store.Challenge(ctx, scope, in.Nonce)
	if err != nil {
		return refreshstore.Proof{}, err
	}
	err = s.store.WithLeaseAuthority(ctx, func(now int64) error {
		if !authproto.Verify(r, body, s.origin+path, c.Key, challenge.Nonce, time.Unix(now, 0)) {
			return refreshstore.ErrInvalid
		}
		return nil
	})
	if err != nil {
		return refreshstore.Proof{}, err
	}
	return refreshstore.Proof{Scope: scope, Nonce: challenge.Nonce}, nil
}

func (s *RefreshLeases) sign(ctx context.Context, data, request []byte, path, tag string) (SignedRefreshResponse, error) {
	var headers http.Header
	err := s.store.WithLeaseAuthority(ctx, func(now int64) error {
		var err error
		headers, err = authproto.SignLeaseResponse(s.key, data, request, s.origin+path, tag, now)
		return err
	})
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	return SignedRefreshResponse{Body: data, Header: headers}, nil
}
