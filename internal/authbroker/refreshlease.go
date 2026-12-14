package authbroker

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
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

// RefreshLeases is the transport-independent signed refresh service. It does
// not exchange GitHub tokens or retain credential material.
type RefreshLeases struct {
	store          refreshLeaseStore
	origin         string
	key            ed25519.PrivateKey
	fingerprintKey [32]byte
	worker         *RefreshWorker
}

type refreshLeaseStore interface {
	refreshstore.LeaseStore
	IssueChallenge(context.Context, refreshstore.ChallengeRequest) (refreshstore.Challenge, error)
	CheckRotate(context.Context, refreshstore.Rotate) error
	Claim(context.Context, refreshstore.Rotate) (refreshstore.Claim, error)
	Dispatch(context.Context, refreshstore.Permit, func(context.Context)) error
	PrepareSeal(context.Context, refreshstore.Permit) (int64, error)
	Commit(context.Context, refreshstore.Permit, refreshstore.SealedResult) error
	CloseDispatch(context.Context, refreshstore.Permit, refreshstore.State) error
	Recover(context.Context, refreshstore.Proof, refreshstore.LeaseRef) (refreshstore.Recovery, error)
	Acknowledge(context.Context, refreshstore.Proof, refreshstore.LeaseRef, refreshstore.Digest) error
}

func NewRefreshLeases(store refreshLeaseStore, origin string, key ed25519.PrivateKey, fingerprintKey [32]byte) (*RefreshLeases, error) {
	if _, err := authproto.Origin(origin); err != nil || store == nil || len(key) != ed25519.PrivateKeySize || fingerprintKey == ([32]byte{}) {
		return nil, authproto.ErrRequest
	}
	return &RefreshLeases{store: store, origin: origin, key: append(ed25519.PrivateKey(nil), key...), fingerprintKey: fingerprintKey}, nil
}

type RefreshScope struct {
	ClientID           string `json:"client_id"`
	ConnectionID       string `json:"connection_id"`
	OperationID        string `json:"operation_id"`
	ExpectedGeneration string `json:"expected_generation"`
	SigningKeyID       string `json:"signing_key_id"`
}

type RefreshRequestScope struct {
	RefreshScope
	Nonce string `json:"nonce"`
}

type RefreshLeaseInput struct {
	RefreshRequestScope
	AccountID          string `json:"account_id"`
	RecipientPublicKey string `json:"recipient_public_key"`
	LeaseProtocol      string `json:"lease_protocol,omitempty"`
	SenderKeyID        string `json:"sender_key_id,omitempty"`
	ManifestRootEpoch  string `json:"manifest_root_epoch,omitempty"`
	ManifestRootKeyID  string `json:"manifest_root_key_id,omitempty"`
	ManifestVersion    string `json:"manifest_version,omitempty"`
	ManifestDigest     string `json:"manifest_digest,omitempty"`
}

type RefreshTerminalInput struct {
	RefreshRequestScope
	LeaseID     string `json:"lease_id"`
	LeaseDigest string `json:"lease_digest"`
}

type RefreshRotateInput struct {
	RefreshTerminalInput
	RecipientPublicKey string `json:"recipient_public_key"`
	LeaseProtocol      string `json:"lease_protocol,omitempty"`
	SenderKeyID        string `json:"sender_key_id"`
	ManifestRootEpoch  string `json:"manifest_root_epoch,omitempty"`
	ManifestRootKeyID  string `json:"manifest_root_key_id,omitempty"`
	ManifestVersion    string `json:"manifest_version,omitempty"`
	ManifestDigest     string `json:"manifest_digest,omitempty"`
	RefreshToken       string `json:"refresh_token"`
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
	protocol := in.LeaseProtocol
	if protocol == "" {
		protocol = authproto.LeaseProtocol
	}
	if protocol != authproto.LeaseProtocol && protocol != authproto.LeaseProtocolV2 {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	proof, _, err := s.verify(r, body, in.RefreshRequestScope, refreshstore.LeaseAction, RefreshLeasePath)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	raw, _ := base64.RawURLEncoding.Strict().DecodeString(in.RecipientPublicKey)
	req := refreshstore.LeaseRequest{Proof: proof, Origin: s.origin, AccountID: in.AccountID,
		Recipient: [32]byte(raw), Protocol: protocol, SenderKeyID: in.SenderKeyID}
	if protocol == authproto.LeaseProtocolV2 {
		rootEpoch, rootErr := strconv.ParseUint(in.ManifestRootEpoch, 10, 64)
		version, versionErr := strconv.ParseUint(in.ManifestVersion, 10, 64)
		digest, digestErr := decodeDigest(in.ManifestDigest)
		if !authproto.Valid(in.SenderKeyID) || !authproto.Valid(in.ManifestRootKeyID) || rootErr != nil || versionErr != nil ||
			rootEpoch == 0 || version == 0 || strconv.FormatUint(rootEpoch, 10) != in.ManifestRootEpoch ||
			strconv.FormatUint(version, 10) != in.ManifestVersion || digestErr != nil {
			return SignedRefreshResponse{}, authproto.ErrRequest
		}
		req.ManifestRootEpoch, req.ManifestVersion, req.ManifestRootKeyID, req.ManifestDigest = rootEpoch, version, in.ManifestRootKeyID, digest
	} else if in.SenderKeyID != "" || in.ManifestRootEpoch != "" || in.ManifestRootKeyID != "" ||
		in.ManifestVersion != "" || in.ManifestDigest != "" {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	lease, err := s.store.IssueLease(r.Context(), req)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	data, err := lease.Canonical()
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	tag := authproto.LeaseSignatureTag
	if lease.Protocol == authproto.LeaseProtocolV2 {
		tag = authproto.LeaseV2SignatureTag
	}
	return s.sign(r.Context(), data, body, RefreshLeasePath, tag)
}

func decodeDigest(value string) (refreshstore.Digest, error) {
	var digest refreshstore.Digest
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(raw) != len(digest) {
		return digest, authproto.ErrRequest
	}
	copy(digest[:], raw)
	return digest, nil
}

// Claim derives an App-scoped fingerprint from the token in the signed request
// and passes only that digest to the transactional store.
func (s *RefreshLeases) Claim(r *http.Request, body []byte) (refreshstore.Claim, error) {
	claim, err := s.rotateProof(r, body)
	if err != nil {
		return refreshstore.Claim{}, err
	}
	return s.store.Claim(r.Context(), claim)
}

func (s *RefreshLeases) rotateProof(r *http.Request, body []byte) (refreshstore.Rotate, error) {
	var in RefreshRotateInput
	if len(body) > 2048 || authproto.Decode(body, &in) != nil || !authproto.Valid(in.RecipientPublicKey) ||
		!authproto.Valid(in.SenderKeyID) || in.RefreshToken == "" || !authproto.ValidGitHubToken(in.RefreshToken) {
		return refreshstore.Rotate{}, authproto.ErrRequest
	}
	leaseProtocol := in.LeaseProtocol
	if leaseProtocol == "" {
		leaseProtocol = authproto.LeaseProtocol
	}
	if leaseProtocol != authproto.LeaseProtocol && leaseProtocol != authproto.LeaseProtocolV2 {
		return refreshstore.Rotate{}, authproto.ErrRequest
	}
	var rootEpoch, manifestVersion uint64
	var manifestDigest refreshstore.Digest
	if leaseProtocol == authproto.LeaseProtocolV2 {
		var rootErr, versionErr, digestErr error
		rootEpoch, rootErr = strconv.ParseUint(in.ManifestRootEpoch, 10, 64)
		manifestVersion, versionErr = strconv.ParseUint(in.ManifestVersion, 10, 64)
		manifestDigest, digestErr = decodeDigest(in.ManifestDigest)
		if rootErr != nil || versionErr != nil || digestErr != nil || rootEpoch == 0 || manifestVersion == 0 ||
			strconv.FormatUint(rootEpoch, 10) != in.ManifestRootEpoch || strconv.FormatUint(manifestVersion, 10) != in.ManifestVersion ||
			!authproto.Valid(in.ManifestRootKeyID) {
			return refreshstore.Rotate{}, authproto.ErrRequest
		}
	} else if in.ManifestRootEpoch != "" || in.ManifestRootKeyID != "" || in.ManifestVersion != "" || in.ManifestDigest != "" {
		return refreshstore.Rotate{}, authproto.ErrRequest
	}
	ref, err := in.ref()
	if err != nil {
		return refreshstore.Rotate{}, err
	}
	proof, _, err := s.verify(r, body, in.RefreshRequestScope, refreshstore.RotateAction, RefreshRotatePath)
	if err != nil {
		return refreshstore.Rotate{}, err
	}
	raw, _ := base64.RawURLEncoding.Strict().DecodeString(in.RecipientPublicKey)
	fingerprint := fingerprintRefreshToken(s.fingerprintKey, in.ClientID, in.RefreshToken)
	return refreshstore.Rotate{Proof: proof, LeaseRef: ref, Fingerprint: fingerprint, LeaseProtocol: leaseProtocol,
		Recipient: [32]byte(raw), SenderKeyID: in.SenderKeyID, ManifestRootEpoch: rootEpoch,
		ManifestRootKeyID: in.ManifestRootKeyID, ManifestVersion: manifestVersion, ManifestDigest: manifestDigest}, nil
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
	proof, _, err := s.verify(r, body, in.RefreshRequestScope, refreshstore.TerminalAction, RefreshTerminalPath)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	out, err := s.store.Terminal(r.Context(), refreshstore.TerminalRequest{Proof: proof, LeaseRef: ref})
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	data, err := authproto.CanonicalProtocolJSON(out)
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

func (s *RefreshLeases) scopedConnection(r *http.Request, in RefreshScope, action refreshstore.Action, path string) (refreshstore.Scope, refreshstore.Connection, error) {
	gen, err := strconv.ParseUint(in.ExpectedGeneration, 10, 64)
	if r == nil || r.URL == nil || r.URL.String() != s.origin+path && r.URL.String() != path ||
		err != nil || gen == ^uint64(0) || strconv.FormatUint(gen, 10) != in.ExpectedGeneration ||
		!authproto.ValidGitHubClientID(in.ClientID) || !authproto.Valid(in.ConnectionID) ||
		!authproto.Valid(in.OperationID) || !authproto.Valid(in.SigningKeyID) {
		return refreshstore.Scope{}, refreshstore.Connection{}, authproto.ErrRequest
	}
	ctx := r.Context()
	scope := refreshstore.Scope{ConnectionID: refreshstore.ConnectionID{ClientID: in.ClientID, ID: in.ConnectionID},
		KeyID: in.SigningKeyID, OperationID: in.OperationID, Generation: gen, Action: action}
	c, err := s.store.Connection(ctx, scope.ConnectionID)
	if err != nil {
		return refreshstore.Scope{}, refreshstore.Connection{}, err
	}
	if c.Origin != s.origin || !authproto.Match(c.Key.ID(), scope.KeyID) {
		return refreshstore.Scope{}, refreshstore.Connection{}, authproto.ErrRequest
	}
	return scope, c, nil
}

func (s *RefreshLeases) verify(r *http.Request, body []byte, in RefreshRequestScope, action refreshstore.Action, path string) (refreshstore.Proof, refreshstore.Connection, error) {
	if !authproto.Valid(in.Nonce) {
		return refreshstore.Proof{}, refreshstore.Connection{}, authproto.ErrRequest
	}
	scope, c, err := s.scopedConnection(r, in.RefreshScope, action, path)
	if err != nil {
		return refreshstore.Proof{}, refreshstore.Connection{}, err
	}
	ctx := r.Context()
	challenge, err := s.store.Challenge(ctx, scope, in.Nonce)
	if err != nil {
		return refreshstore.Proof{}, refreshstore.Connection{}, err
	}
	err = s.store.WithLeaseAuthority(ctx, func(now int64) error {
		if !authproto.Verify(r, body, s.origin+path, c.Key, challenge.Nonce, time.Unix(now, 0)) {
			return refreshstore.ErrInvalid
		}
		return nil
	})
	if err != nil {
		return refreshstore.Proof{}, refreshstore.Connection{}, err
	}
	return refreshstore.Proof{Scope: scope, Nonce: challenge.Nonce}, c, nil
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
