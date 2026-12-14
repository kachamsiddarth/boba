package authbroker

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"time"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
)

type enrollmentRegistry interface {
	Register(context.Context, refreshstore.Registration) error
	Connection(context.Context, refreshstore.ConnectionID) (refreshstore.Connection, error)
	IssueChallenge(context.Context, refreshstore.ChallengeRequest) (refreshstore.Challenge, error)
	Challenge(context.Context, refreshstore.Scope, string) (refreshstore.Challenge, error)
	Activate(context.Context, refreshstore.Proof, refreshstore.Digest) error
	WithLeaseAuthority(context.Context, func(int64) error) error
}

// Enrollment is the signed enrollment service. Configure it before serving
// browser transactions.
type Enrollment struct {
	store          enrollmentRegistry
	origin         string
	key            ed25519.PrivateKey
	fingerprintKey [32]byte
	manifest       *ManifestService
	now            func() time.Time
}

// EnableEnrollment adds provisional registration to the existing redemption
// flow and enables its signed activation routes.
func (b *Broker) EnableEnrollment(store enrollmentRegistry, key ed25519.PrivateKey, fingerprintKey [32]byte) (*Enrollment, error) {
	if b.github == nil || store == nil || len(key) != ed25519.PrivateKeySize || fingerprintKey == ([32]byte{}) || b.enrollment != nil {
		return nil, authproto.ErrRequest
	}
	e := &Enrollment{store: store, origin: b.origin.String(), key: append(ed25519.PrivateKey(nil), key...),
		fingerprintKey: fingerprintKey, now: b.now}
	b.enrollment = e
	return e, nil
}

func (e *Enrollment) register(ctx context.Context, grant *authproto.GitHubGrant, key authproto.PublicKey) error {
	var trust *authproto.ManifestTrust
	var head *authproto.ManifestHead
	if e.manifest != nil {
		now := time.Now()
		if e.now != nil {
			now = e.now()
		}
		root, current, err := e.manifest.enrollment(ctx, now)
		if err != nil {
			return err
		}
		trust, head = &root, &current
	}
	id := refreshstore.ConnectionID{ClientID: grant.ClientID, ID: grant.ConnectionID}
	receipt, enrollment := authproto.Random(), authproto.Random()
	if err := e.store.Register(ctx, refreshstore.Registration{ConnectionID: id, Origin: e.origin, AccountID: grant.AccountID,
		EnrollmentID: enrollment, Key: key, Receipt: sha256.Sum256([]byte(receipt)),
		Fingerprint:    fingerprintRefreshToken(e.fingerprintKey, grant.ClientID, grant.RefreshToken),
		RefreshExpires: grant.RefreshExpires}); err != nil {
		return err
	}
	connection, err := e.store.Connection(ctx, id)
	if err != nil || connection.Status != refreshstore.EnrollmentPending || connection.EnrollmentID != enrollment {
		return authproto.ErrRequest
	}
	grant.Enrollment = &authproto.EnrollmentGrant{Origin: e.origin, ID: enrollment, Receipt: receipt,
		Expires: connection.EnrollmentExpires, ProtocolKey: base64.RawURLEncoding.EncodeToString(e.key.Public().(ed25519.PublicKey)),
		ManifestTrust: trust, ManifestHead: head}
	return nil
}

func (e *Enrollment) scope(ctx context.Context, in authproto.EnrollmentScope) (refreshstore.Scope, refreshstore.Connection, error) {
	id := refreshstore.ConnectionID{ClientID: in.ClientID, ID: in.ConnectionID}
	c, err := e.store.Connection(ctx, id)
	if err != nil {
		return refreshstore.Scope{}, refreshstore.Connection{}, err
	}
	if in.Origin != e.origin || c.Origin != e.origin || in.AccountID != c.AccountID || in.Generation != 0 ||
		in.EnrollmentID != c.EnrollmentID || !authproto.Match(c.Key.ID(), in.KeyID) {
		return refreshstore.Scope{}, refreshstore.Connection{}, authproto.ErrRequest
	}
	return refreshstore.Scope{ConnectionID: id, KeyID: in.KeyID, OperationID: in.EnrollmentID, Action: refreshstore.ActivateAction}, c, nil
}

func (e *Enrollment) Challenge(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	var in authproto.EnrollmentChallenge
	if len(body) > 2048 || authproto.Decode(body, &in) != nil || !authproto.Valid(in.Nonce.Value) {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	scope, c, err := e.scope(r.Context(), in.EnrollmentScope)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	if err := e.verify(r, body, authproto.EnrollmentChallengePath, c.Key, in.Nonce); err != nil {
		return SignedRefreshResponse{}, err
	}
	got, err := e.store.IssueChallenge(r.Context(), refreshstore.ChallengeRequest{Scope: scope, ClientNonce: in.Nonce.Value,
		Created: in.Nonce.Issued, Expires: in.Nonce.Expires})
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	return e.response(r.Context(), authproto.EnrollmentChallenge{EnrollmentScope: in.EnrollmentScope, Nonce: got.Nonce},
		body, authproto.EnrollmentChallengePath, authproto.EnrollmentChallengeTag)
}

func (e *Enrollment) Activate(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	var in authproto.EnrollmentActivation
	if len(body) > 2048 || authproto.Decode(body, &in) != nil || !authproto.Valid(in.Receipt) || !authproto.Valid(in.Nonce) {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	scope, c, err := e.scope(r.Context(), in.EnrollmentScope)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	challenge, err := e.store.Challenge(r.Context(), scope, in.Nonce)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	if err := e.verify(r, body, authproto.EnrollmentActivatePath, c.Key, challenge.Nonce); err != nil {
		return SignedRefreshResponse{}, err
	}
	if err := e.store.Activate(r.Context(), refreshstore.Proof{Scope: scope, Nonce: challenge.Nonce}, sha256.Sum256([]byte(in.Receipt))); err != nil {
		return SignedRefreshResponse{}, err
	}
	c, err = e.store.Connection(r.Context(), scope.ConnectionID)
	if err != nil || c.Status != refreshstore.Active || c.Generation != 0 {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	return e.response(r.Context(), authproto.EnrollmentActive{EnrollmentScope: in.EnrollmentScope, Active: true}, body,
		authproto.EnrollmentActivatePath, authproto.EnrollmentActiveTag)
}

func (e *Enrollment) verify(r *http.Request, body []byte, path string, key authproto.PublicKey, nonce authproto.Nonce) error {
	target := e.origin + path
	if r.URL == nil || (r.URL.String() != target && r.URL.String() != path) {
		return authproto.ErrRequest
	}
	return e.store.WithLeaseAuthority(r.Context(), func(now int64) error {
		if !authproto.Verify(r, body, target, key, nonce, time.Unix(now, 0)) {
			return refreshstore.ErrInvalid
		}
		return nil
	})
}

func (e *Enrollment) response(ctx context.Context, result any, request []byte, path, tag string) (SignedRefreshResponse, error) {
	data, err := authproto.CanonicalProtocolJSON(result)
	if err != nil {
		return SignedRefreshResponse{}, authproto.ErrRequest
	}
	var headers http.Header
	err = e.store.WithLeaseAuthority(ctx, func(now int64) error {
		var err error
		headers, err = authproto.SignLeaseResponse(e.key, data, request, e.origin+path, tag, now)
		return err
	})
	if err != nil {
		clear(data)
		return SignedRefreshResponse{}, err
	}
	return SignedRefreshResponse{Body: data, Header: headers}, nil
}
