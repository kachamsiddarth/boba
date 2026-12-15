package authflow

import (
	"context"
	"errors"
	"net/http"
	"time"

	"boba/internal/authproto"
	"boba/internal/credentials"
)

var ErrEnrollment = errors.New("GitHub enrollment could not be confirmed; resume with the same broker and profile")

type enrollmentProfiles interface {
	WithProfile(context.Context, credentials.ProfileID, func(*credentials.Edit) error) error
	OpenSigningKey(context.Context, credentials.KeyRef) (credentials.SigningKey, error)
}

// WithEnrollmentTransport overrides the transport for an already trusted
// enrollment client, primarily for isolated tests.
func (c *Client) WithEnrollmentTransport(transport http.RoundTripper) *Client {
	copy := *c
	if transport != nil {
		copy.enrollmentHTTP = &http.Client{Transport: transport, Timeout: c.http.Timeout, CheckRedirect: c.http.CheckRedirect}
	}
	return &copy
}

// ResumeEnrollment reconciles a saved enrollment without opening a browser.
func (c *Client) ResumeEnrollment(ctx context.Context, store enrollmentProfiles, id credentials.ProfileID) (string, error) {
	if c.trust == nil {
		return "", ErrManifestTrust
	}
	staged, ok := store.(stagedProfiles)
	if !ok {
		return "", ErrEnrollment
	}
	return c.resumeTrusted(ctx, staged, id)
}

func (c *Client) activate(ctx context.Context, store enrollmentProfiles, p credentials.Profile) error {
	e := p.Enrollment
	key, err := store.OpenSigningKey(ctx, p.SigningKey)
	if err != nil {
		return err
	}
	pub, err := key.PublicKey(ctx)
	if err != nil {
		return err
	}
	signing, err := authproto.NewPublicKey(pub)
	if err != nil || !authproto.Match(signing.ID(), e.KeyID) || p.Generation != 0 {
		return ErrEnrollment
	}
	scope := authproto.EnrollmentScope{Origin: e.Origin, ClientID: e.AppID, AccountID: p.AccountID,
		ConnectionID: p.ConnectionID, EnrollmentID: e.ID, KeyID: e.KeyID}
	start := time.Now().Unix()
	clientNonce := authproto.Nonce{Value: authproto.Random(), Issued: start, Expires: start + 60}
	var challenge authproto.EnrollmentChallenge
	if err := c.enrollmentPost(ctx, e, authproto.EnrollmentChallengePath, authproto.EnrollmentChallengeTag,
		authproto.EnrollmentChallenge{EnrollmentScope: scope, Nonce: clientNonce}, key, signing, clientNonce, &challenge); err != nil {
		return err
	}
	if challenge.EnrollmentScope != scope || !authproto.Valid(challenge.Nonce.Value) || challenge.Nonce.Value == clientNonce.Value ||
		challenge.Nonce.Expires <= time.Now().Unix() || challenge.Nonce.Issued > time.Now().Unix()+10 ||
		challenge.Nonce.Issued <= 0 || challenge.Nonce.Expires <= challenge.Nonce.Issued || challenge.Nonce.Expires-challenge.Nonce.Issued > 60 {
		return ErrEnrollment
	}
	var active authproto.EnrollmentActive
	if err := c.enrollmentPost(ctx, e, authproto.EnrollmentActivatePath, authproto.EnrollmentActiveTag,
		authproto.EnrollmentActivation{EnrollmentScope: scope, Nonce: challenge.Nonce.Value, Receipt: e.Receipt},
		key, signing, challenge.Nonce, &active); err != nil {
		return err
	}
	if !active.Active || active.EnrollmentScope != scope {
		return ErrEnrollment
	}
	return nil
}

func (c *Client) enrollmentPost(ctx context.Context, e *credentials.Enrollment, path, tag string,
	input any, key credentials.SigningKey, public authproto.PublicKey, nonce authproto.Nonce, result any) error {
	err := c.postVerified(ctx, c.enrollmentHTTP, path, input, func(r *http.Request, data []byte) error {
		return authproto.Sign(r, data, key, public, nonce)
	}, result, func(r *http.Response, raw, request []byte) bool {
		return authproto.VerifyLeaseResponse(e.PublicKey(), r.StatusCode, r.Header, raw, request, c.origin+path, tag, time.Now().Unix())
	})
	if err != nil && ctx.Err() == nil {
		return ErrEnrollment
	}
	return err
}
