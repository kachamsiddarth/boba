package authflow

import (
	"context"
	"errors"
	"strings"
	"time"

	"boba/internal/authproto"
	"boba/internal/credentials"
)

type stagedProfiles interface {
	enrollmentProfiles
	StageEnrollment(context.Context, credentials.ProfileID, bool, func(credentials.SigningKey) (credentials.Profile, error)) error
	ReadStagedEnrollment(context.Context, credentials.ProfileID) (credentials.StagedEnrollment, error)
	MarkEnrollmentVerified(context.Context, credentials.ProfileID, string, authproto.ManifestHead, int64) error
	CommitStagedEnrollment(context.Context, credentials.ProfileID, string) error
}

func (c *Client) connectTrusted(ctx context.Context, store stagedProfiles, name, app string,
	launch func(context.Context, string) error, replace bool) (string, error) {
	if c.trust == nil || !c.trust.valid(c.origin, app) {
		return "", ErrManifestTrust
	}
	id := credentials.ProfileID{Service: "github", Registration: authproto.GitHubRegistration(app), Name: name}
	if _, err := store.ReadStagedEnrollment(ctx, id); err == nil {
		return c.resumeTrusted(ctx, store, id)
	} else if !errors.Is(err, credentials.ErrNotFound) {
		return "", err
	}
	var current credentials.Profile
	var readErr error
	if err := store.WithProfile(ctx, id, func(e *credentials.Edit) error {
		current, readErr = e.Current()
		return nil
	}); err != nil {
		return "", err
	}
	if readErr == nil && !replace {
		if current.Enrollment != nil && current.Enrollment.Active && c.checkState(current, id) == nil {
			if login, ok := c.committedEnrollment(ctx, store, id, current.ConnectionID); ok {
				return login, nil
			}
			return "", ErrEnrollment
		}
		return "", credentials.ErrConnectionMismatch
	}
	if readErr != nil && !errors.Is(readErr, credentials.ErrNotFound) {
		return "", readErr
	}
	var stagedConnection string
	err := store.StageEnrollment(ctx, id, replace, func(key credentials.SigningKey) (credentials.Profile, error) {
		var grant authproto.GitHubGrant
		err := c.handoff(ctx, key, launch, func(g authproto.GitHubGrant) { grant = g })
		if err != nil {
			return credentials.Profile{}, err
		}
		e := grant.Enrollment
		if grant.ClientID != app || e == nil || e.ManifestTrust == nil || e.ManifestHead == nil ||
			*e.ManifestTrust != c.trust.ManifestRoot || e.ProtocolKey != c.trust.ProtocolKey {
			return credentials.Profile{}, ErrManifestTrust
		}
		stagedConnection = grant.ConnectionID
		p := credentials.Profile{AccountID: grant.AccountID, AccountLogin: grant.Login, ConnectionID: grant.ConnectionID,
			Generation: grant.Generation, SigningKey: key.Reference(), AccessToken: grant.AccessToken,
			RefreshToken: grant.RefreshToken, AccessExpires: time.Unix(grant.AccessExpires, 0),
			RefreshExpires: time.Unix(grant.RefreshExpires, 0),
			Enrollment:     &credentials.Enrollment{EnrollmentGrant: *e, AppID: app, KeyID: grant.KeyID}}
		p.Trust = &credentials.ManifestTrustState{Profile: credentials.ProfileID{Service: "github",
			Registration: id.Registration, Name: normalizedProfile(name)}, AccountID: p.AccountID,
			ConnectionID: p.ConnectionID, ProtocolKeyID: authproto.Ed25519KeyID(e.PublicKey()), SigningKeyID: grant.KeyID,
			Root: *e.ManifestTrust, Head: *e.ManifestHead, AcceptedAt: time.Now().Unix()}
		return p, nil
	})
	if err != nil {
		// A vault write can succeed even when its caller observes an error.
		// Never resume a different concurrent enrollment.
		stage, readErr := store.ReadStagedEnrollment(ctx, id)
		if stagedConnection == "" || readErr != nil || stage.Profile.ConnectionID != stagedConnection {
			return "", err
		}
	}
	return c.resumeTrusted(ctx, store, id)
}

func normalizedProfile(name string) string {
	if name == "" {
		return "default"
	}
	return strings.ToLower(name)
}

func (c *Client) resumeTrusted(ctx context.Context, store stagedProfiles, id credentials.ProfileID) (string, error) {
	stage, err := store.ReadStagedEnrollment(ctx, id)
	if errors.Is(err, credentials.ErrNotFound) {
		if login, ok := c.committedEnrollment(ctx, store, id, ""); ok {
			return login, nil
		}
	}
	if err != nil {
		return "", err
	}
	p := stage.Profile
	if c.checkState(p, id) != nil || p.Enrollment.Active {
		return "", ErrManifestTrust
	}
	// Verify the bootstrap before requesting a new head. No activation is
	// attempted until the verified trust record has been durably staged.
	accepted := time.Unix(p.Trust.AcceptedAt, 0)
	initial, err := c.manifestVersion(ctx, p.Trust.Root, p.Trust.Head, manifestConnection(p), accepted)
	if err != nil || !hasActiveSender(initial, accepted.Unix()) {
		return "", ErrManifestTrust
	}
	head, current, err := c.freshManifest(ctx, store, p, id)
	if err != nil || !hasActiveSender(current, time.Now().Unix()) {
		return "", ErrManifestTrust
	}
	if err := store.MarkEnrollmentVerified(ctx, id, p.ConnectionID, head, time.Now().Unix()); err != nil {
		if login, ok := c.committedEnrollment(ctx, store, id, p.ConnectionID); ok {
			return login, nil
		}
		return "", err
	}
	stage, err = store.ReadStagedEnrollment(ctx, id)
	if errors.Is(err, credentials.ErrNotFound) {
		if login, ok := c.committedEnrollment(ctx, store, id, p.ConnectionID); ok {
			return login, nil
		}
	}
	if err != nil || !stage.Verified || stage.Profile.ConnectionID != p.ConnectionID ||
		c.checkState(stage.Profile, id) != nil {
		return "", ErrEnrollment
	}
	if err := c.activate(ctx, store, stage.Profile); err != nil {
		return "", err
	}
	if err := store.CommitStagedEnrollment(ctx, id, p.ConnectionID); err != nil {
		return "", err
	}
	return p.AccountLogin, nil
}

func (c *Client) committedEnrollment(ctx context.Context, store stagedProfiles, id credentials.ProfileID, connection string) (string, bool) {
	var p credentials.Profile
	var readErr error
	err := store.WithProfile(ctx, id, func(edit *credentials.Edit) error {
		p, readErr = edit.Current()
		return nil
	})
	if err != nil || readErr != nil || c.checkState(p, id) != nil || !p.Enrollment.Active ||
		(connection != "" && p.ConnectionID != connection) {
		return "", false
	}
	key, err := store.OpenSigningKey(ctx, p.SigningKey)
	if err != nil {
		return "", false
	}
	public, err := key.PublicKey(ctx)
	if err != nil {
		return "", false
	}
	signing, err := authproto.NewPublicKey(public)
	if err != nil || signing.ID() != p.Trust.SigningKeyID {
		return "", false
	}
	return p.AccountLogin, true
}
