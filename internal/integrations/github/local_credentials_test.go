package github

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"boba/internal/authproto"
	"boba/internal/credentials"
)

type localTestStore struct {
	profile credentials.Profile
	err     error
}

type testRefreshAccess struct {
	eligible bool
	calls    int
}

func (r *testRefreshAccess) CanRefresh(credentials.Profile, credentials.ProfileID) bool {
	return r.eligible
}

func (r *testRefreshAccess) AccessToken(_ context.Context, id credentials.ProfileID, account, connection string) (string, error) {
	r.calls++
	if id.Name != "work" || account != "1234" || !authproto.Valid(connection) {
		return "", ErrCredentials
	}
	return "refreshed-fixture", nil
}

func TestExpiredGitHubProfileDelegatesToRefresh(t *testing.T) {
	now := time.Now()
	store := &localTestStore{profile: credentials.Profile{AccountID: "1234", AccountLogin: "fixture",
		ConnectionID: authproto.Random(), AccessToken: "access-fixture", RefreshToken: "refresh-fixture",
		AccessExpires: now.Add(-time.Minute), RefreshExpires: now.Add(time.Hour)}}
	local, err := NewLocalCredentials("fixture-app", store)
	if err != nil {
		t.Fatal(err)
	}
	refresh := &testRefreshAccess{eligible: true}
	local = local.WithRefresh(refresh)
	source, err := local.Source("work")
	if err != nil || refresh.calls != 0 {
		t.Fatal("registration performed refresh or rejected a refreshable profile", err)
	}
	if token, err := source.Token(context.Background()); err != nil || token != "refreshed-fixture" || refresh.calls != 1 {
		t.Fatal("token source did not invoke coordinator", err)
	}
	refresh.eligible = false
	if _, err := local.Source("work"); !errors.Is(err, errExpired) {
		t.Fatal("unrefreshable profile was admitted", err)
	}
}

func (s *localTestStore) Read(ctx context.Context, id credentials.ProfileID) (credentials.Profile, error) {
	if err := ctx.Err(); err != nil {
		return credentials.Profile{}, err
	}
	if id != (credentials.ProfileID{Service: "github", Registration: "github.com/fixture-app", Name: "work"}) {
		return credentials.Profile{}, credentials.ErrNotFound
	}
	return s.profile, s.err
}

func (*localTestStore) Delete(context.Context, credentials.ProfileID) error {
	panic("unexpected deletion")
}

func TestLocalCredentials(t *testing.T) {
	now := time.Now()
	saved := credentials.Profile{AccountID: "1234", AccountLogin: "test-user", ConnectionID: authproto.Random(),
		AccessToken: "access-marker", RefreshToken: "refresh-marker", AccessExpires: now.Add(time.Hour), RefreshExpires: now.Add(24 * time.Hour)}
	for _, test := range []struct {
		name, diagnostic string
		change           func(*localTestStore)
		want             error
	}{
		{"valid", "", func(*localTestStore) {}, nil},
		{"missing", "profile is missing", func(s *localTestStore) { s.err = credentials.ErrNotFound }, credentials.ErrNotFound},
		{"corrupt", "profile is corrupt or unusable", func(s *localTestStore) { s.err = credentials.ErrCorrupt }, credentials.ErrCorrupt},
		{"missing key", "signing key is missing", func(s *localTestStore) { s.err = credentials.ErrKeyNotFound }, credentials.ErrKeyNotFound},
		{"expired", "access token expired", func(s *localTestStore) { s.profile.AccessExpires = now.Add(-time.Second) }, errExpired},
		{"bad login", "profile is corrupt or unusable", func(s *localTestStore) { s.profile.AccountLogin = "bad\x1b[31m" }, credentials.ErrCorrupt},
		{"bad token", "profile is corrupt or unusable", func(s *localTestStore) { s.profile.AccessToken = "not a bearer" }, credentials.ErrCorrupt},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &localTestStore{profile: saved}
			test.change(store)
			local, err := NewLocalCredentials("fixture-app", store)
			if err != nil {
				t.Fatal(err)
			}
			source, err := local.Source("work")
			if !errors.Is(err, test.want) {
				t.Fatalf("source error = %v, want %v", err, test.want)
			}
			if err != nil {
				if source != nil || !strings.Contains(CredentialDiagnostic(err), test.diagnostic) {
					t.Fatal("unusable profile returned a source or lacked a diagnostic")
				}
				return
			}
			ctx := context.Background()
			if token, err := source.Token(ctx); err != nil || token != saved.AccessToken {
				t.Fatal("source did not return the saved access token")
			}
			store.profile.AccessExpires = now.Add(-time.Second)
			if token, err := source.Token(ctx); token != "" || !errors.Is(err, errExpired) {
				t.Fatal("source returned a token after it expired")
			}
			store.profile = saved
			store.profile.ConnectionID = authproto.Random()
			if token, err := source.Token(ctx); token != "" || !errors.Is(err, ErrCredentials) {
				t.Fatal("source accepted a different connection during the run")
			}
			store.err = credentials.ErrNotFound
			if token, err := source.Token(ctx); token != "" || !errors.Is(err, credentials.ErrNotFound) {
				t.Fatal("source returned a token after disconnect")
			}
		})
	}
}
