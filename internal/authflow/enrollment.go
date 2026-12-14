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

// WithEnrollmentTransport enables the enrollment lifecycle for callers with
// an authenticated activation transport. The browser transport stays intact.
func (c *Client) WithEnrollmentTransport(transport http.RoundTripper) *Client {
	copy := *c
	if transport != nil {
		copy.enrollmentHTTP = &http.Client{Transport: transport, Timeout: c.http.Timeout, CheckRedirect: c.http.CheckRedirect}
	}
	return &copy
}

// ResumeEnrollment reconciles a saved enrollment without opening a browser.
func (c *Client) ResumeEnrollment(ctx context.Context, store enrollmentProfiles, id credentials.ProfileID) (string, error) {
	return c.resumeEnrollment(ctx, store, id, nil)
}

func sameEnrollmentProfile(a, b credentials.Profile) bool {
	return a.Enrollment != nil && b.Enrollment != nil && *a.Enrollment == *b.Enrollment &&
		a.AccountID == b.AccountID && a.AccountLogin == b.AccountLogin && a.ConnectionID == b.ConnectionID &&
		a.SigningKey == b.SigningKey && a.Generation == b.Generation && a.AccessToken == b.AccessToken &&
		a.RefreshToken == b.RefreshToken && a.AccessExpires.Equal(b.AccessExpires) && a.RefreshExpires.Equal(b.RefreshExpires)
}

func (c *Client) resumeEnrollment(ctx context.Context, store enrollmentProfiles, id credentials.ProfileID, expected *credentials.Profile) (string, error) {
	if c.enrollmentHTTP == nil {
		return "", ErrEnrollment
	}
	var resultErr error
	var updated credentials.Profile
	var login string
	err := store.WithProfile(ctx, id, func(edit *credentials.Edit) error {
		p, err := edit.Current()
		switch {
		case err != nil:
			resultErr = err
			return nil
		case p.Enrollment == nil:
			return credentials.ErrConnectionMismatch
		case p.Enrollment.Origin != c.origin || authproto.GitHubRegistration(p.Enrollment.AppID) != id.Registration:
			return credentials.ErrConnectionMismatch
		case expected != nil && !sameEnrollmentProfile(p, *expected):
			return credentials.ErrConnectionMismatch
		}
		if p.Enrollment.Active {
			login = p.AccountLogin
			return nil
		}
		bounded, cancel := context.WithTimeout(ctx, c.enrollmentHTTP.Timeout)
		defer cancel()
		if err := c.activate(bounded, store, p); err != nil {
			resultErr = err
			return nil
		}
		p.Enrollment.Active = true
		updated = p
		edit.Replace(p)
		login = p.AccountLogin
		return nil
	})
	if err != nil {
		if updated.Enrollment == nil || (!errors.Is(err, credentials.ErrVaultUnavailable) && !errors.Is(err, credentials.ErrLockUnavailable)) {
			return "", err
		}
		// A failed vault call may still have written the active record. Reread
		// under the mutex, and do not send another activation in this attempt.
		confirmed := false
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		checkErr := store.WithProfile(check, id, func(edit *credentials.Edit) error {
			p, readErr := edit.Current()
			confirmed = readErr == nil && sameEnrollmentProfile(p, updated)
			return nil
		})
		if checkErr != nil || !confirmed {
			return "", ErrEnrollment
		}
	}
	if resultErr != nil {
		return "", resultErr
	}
	return login, nil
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
