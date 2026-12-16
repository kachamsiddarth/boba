package github

import (
	"context"
	"errors"
	"time"

	"boba/internal/authproto"
	"boba/internal/credentials"
)

var (
	errClientID          = errors.New("this build has no project GitHub App identity; use a configured release or set integrations.github.client_id for a development App")
	errExpired           = errors.New("GitHub access token expired")
	errEnrollmentPending = errors.New("GitHub enrollment has not been confirmed")
)

const Reconnect = "run boba integrations github connect with the same configuration and profile"

type ProfileStore interface {
	Read(context.Context, credentials.ProfileID) (credentials.Profile, error)
	Delete(context.Context, credentials.ProfileID) error
}

// LocalCredentials uses the same vault namespace as the browser handoff.
type LocalCredentials struct {
	registration string
	store        ProfileStore
	refresh      RefreshAccess
}

type RefreshAccess interface {
	CanRefresh(credentials.Profile, credentials.ProfileID) bool
	AccessToken(context.Context, credentials.ProfileID, string, string) (string, error)
}

func NewLocalCredentials(clientID string, store ProfileStore) (*LocalCredentials, error) {
	if !authproto.ValidGitHubClientID(clientID) {
		return nil, errClientID
	}
	if store == nil {
		local, err := credentials.OpenLocal()
		if err != nil {
			return nil, err
		}
		store = local
	}
	return &LocalCredentials{registration: authproto.GitHubRegistration(clientID), store: store}, nil
}

func (c *LocalCredentials) WithRefresh(refresh RefreshAccess) *LocalCredentials {
	copy := *c
	copy.refresh = refresh
	return &copy
}

func (c *LocalCredentials) id(name string) credentials.ProfileID {
	return credentials.ProfileID{Service: "github", Registration: c.registration, Name: name}
}

type ProfileStatus struct {
	Login, AccountID              string
	AccessExpires, RefreshExpires time.Time
}

func (c *LocalCredentials) Status(ctx context.Context, name string) (ProfileStatus, error) {
	profile, err := c.read(ctx, c.id(name))
	if err != nil && !errors.Is(err, errExpired) {
		return ProfileStatus{}, err
	}
	return ProfileStatus{profile.AccountLogin, profile.AccountID, profile.AccessExpires, profile.RefreshExpires}, err
}

func (c *LocalCredentials) Disconnect(ctx context.Context, name string) error {
	return c.store.Delete(ctx, c.id(name))
}

func (c *LocalCredentials) Source(name string) (TokenSource, error) {
	id := c.id(name)
	profile, err := c.read(context.Background(), id)
	if err != nil && !(errors.Is(err, errExpired) && c.refresh != nil && c.refresh.CanRefresh(profile, id)) {
		return nil, err
	}
	return localToken{c, id, profile.AccountID, profile.ConnectionID}, nil
}

func (c *LocalCredentials) read(ctx context.Context, id credentials.ProfileID) (credentials.Profile, error) {
	profile, err := c.store.Read(ctx, id)
	if err != nil {
		return credentials.Profile{}, err
	}
	if !authproto.ValidGitHubAccount(profile.AccountID, profile.AccountLogin) || !authproto.Valid(profile.ConnectionID) ||
		!authproto.ValidGitHubToken(profile.AccessToken) || !authproto.ValidGitHubToken(profile.RefreshToken) ||
		profile.AccessToken == profile.RefreshToken || profile.AccessExpires.IsZero() || profile.RefreshExpires.IsZero() ||
		(profile.Pending != nil && (c.refresh == nil || !c.refresh.CanRefresh(profile, id))) {
		return credentials.Profile{}, credentials.ErrCorrupt
	}
	if e := profile.Enrollment; e != nil {
		if !e.Valid() || authproto.GitHubRegistration(e.AppID) != id.Registration {
			return credentials.Profile{}, credentials.ErrCorrupt
		}
		if !e.Active {
			return credentials.Profile{}, errEnrollmentPending
		}
	}
	if !time.Now().Before(profile.AccessExpires) {
		return profile, errExpired
	}
	return profile, nil
}

type localToken struct {
	credentials             *LocalCredentials
	id                      credentials.ProfileID
	accountID, connectionID string
}

func (s localToken) Token(ctx context.Context) (string, error) {
	profile, err := s.credentials.read(ctx, s.id)
	if err != nil && !(errors.Is(err, errExpired) && s.credentials.refresh != nil && s.credentials.refresh.CanRefresh(profile, s.id)) {
		return "", err
	}
	if profile.AccountID != s.accountID || profile.ConnectionID != s.connectionID {
		return "", ErrCredentials
	}
	if s.credentials.refresh != nil && s.credentials.refresh.CanRefresh(profile, s.id) {
		return s.credentials.refresh.AccessToken(ctx, s.id, s.accountID, s.connectionID)
	}
	return profile.AccessToken, nil
}

// CredentialDiagnostic never includes vault-supplied error text or metadata.
func CredentialDiagnostic(err error) string {
	switch {
	case errors.Is(err, errDeviceVault):
		return errDeviceVault.Error()
	case errors.Is(err, errClientID):
		return errClientID.Error()
	case errors.Is(err, credentials.ErrUnsupported):
		return credentials.ErrUnsupported.Error()
	case errors.Is(err, credentials.ErrVaultUnavailable), errors.Is(err, credentials.ErrKeyUnavailable), errors.Is(err, credentials.ErrLockUnavailable):
		return "could not access secure credential storage; check Windows Credential Manager and CNG"
	case errors.Is(err, credentials.ErrNotFound):
		return "the credential profile is missing; " + Reconnect
	case errors.Is(err, credentials.ErrCorrupt):
		return "the saved credential profile is corrupt or unusable; remove it with boba integrations github disconnect --profile <name>, then " + Reconnect
	case errors.Is(err, credentials.ErrKeyNotFound):
		return "the profile signing key is missing; " + Reconnect
	case errors.Is(err, errExpired):
		return errExpired.Error() + "; " + Reconnect
	case errors.Is(err, errEnrollmentPending):
		return "GitHub enrollment is pending; resume activation with the same broker and profile"
	default:
		return "the configured credential profile could not be resolved; " + Reconnect
	}
}
