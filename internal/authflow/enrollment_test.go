package authflow

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/authbroker"
	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
	"boba/internal/credentials"
	"boba/internal/integrations/github"
)

type testEnrollmentVault struct {
	*credentials.Store
	key     credentials.SigningKey
	saved   credentials.Profile
	outcome string
}

func (s *testEnrollmentVault) StageEnrollment(ctx context.Context, id credentials.ProfileID, replace bool, authorize func(credentials.SigningKey) (credentials.Profile, error)) error {
	err := s.Store.StageEnrollment(ctx, id, replace, func(key credentials.SigningKey) (credentials.Profile, error) {
		p, err := authorize(key)
		s.saved = p
		if err == nil && s.outcome == "no-write" {
			return credentials.Profile{}, credentials.ErrVaultUnavailable
		}
		return p, err
	})
	if err == nil && s.outcome == "ambiguous-write" {
		return credentials.ErrVaultUnavailable
	}
	return err
}

func (s *testEnrollmentVault) ConnectProfile(ctx context.Context, grant func(credentials.SigningKey) (credentials.ProfileID, credentials.Profile, error)) error {
	id, p, err := grant(s.key)
	if err != nil {
		return err
	}
	s.saved = p
	if s.outcome != "no-write" {
		if err := s.WithProfile(ctx, id, func(edit *credentials.Edit) error {
			edit.Replace(p)
			return nil
		}); err != nil {
			return err
		}
	}
	if s.outcome != "" {
		return credentials.ErrVaultUnavailable
	}
	return nil
}

func TestGitHubEnrollmentLifecycleWithFakeIssuer(t *testing.T) {
	if os.Getenv("BOBA_TEST_WINDOWS_CREDENTIALS") != "1" {
		t.Skip("enable disposable Windows CNG and vault fixtures")
	}
	ctx := context.Background()
	registry, err := refreshstore.CreateLocal(ctx, filepath.Join(t.TempDir(), "enrollment.db"), filepath.Join(t.TempDir(), "authority.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	const app = "enrollment-app"
	server := httptest.NewUnstartedServer(nil)
	origin := "https://" + server.Listener.Addr().String()
	var exchanges atomic.Int32
	broker, err := authbroker.NewGitHub(origin, app, "fake-client-secret", false, mockGitHubTransport(func(r *http.Request) (*http.Response, error) {
		var data string
		switch r.URL.String() {
		case "https://github.com/login/oauth/access_token":
			n := exchanges.Add(1)
			data = fmt.Sprintf(`{"access_token":"ghu_fixture_%d","refresh_token":"ghr_fixture_%d","expires_in":300,"refresh_token_expires_in":6000,"token_type":"bearer"}`, n, n)
		case "https://api.github.com/user":
			data = `{"id":42,"login":"octocat"}`
		default:
			return nil, errors.New("unexpected upstream endpoint")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, signing, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root, rootKey, _ := ed25519.GenerateKey(rand.Reader)
	defer clear(rootKey)
	sender, _ := recovery.GeneratePrivateKey()
	senderPublic, _ := sender.PublicKey()
	senderID, _ := recovery.SenderKeyID(senderPublic[:])
	now := time.Now()
	rootTrust := authproto.ManifestTrust{Algorithm: "Ed25519", ClientID: app, Origin: origin,
		NotBefore: now.Add(-time.Minute).Unix(), Protocol: authproto.ManifestTrustProtocol, RootEpoch: "1",
		RootKeyID: authproto.Ed25519KeyID(root), RootPublicKey: base64.RawURLEncoding.EncodeToString(root)}
	manifest := recovery.Manifest{ClientID: app, Origin: origin, Protocol: recovery.ManifestProtocol, Version: "1",
		NotBefore: now.Add(-time.Minute).Unix(), ExpiresAt: now.Add(48 * time.Hour).Unix(),
		Keys: []recovery.SenderKey{{KeyID: senderID, PublicKey: base64.RawURLEncoding.EncodeToString(senderPublic[:]),
			NotBefore: now.Add(-time.Minute).Unix(), NotAfter: now.Add(48 * time.Hour).Unix()}}}
	manifestBody, err := manifest.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	snapshot := refreshstore.ManifestSnapshot{Origin: origin, ClientID: app, RootKeyID: rootTrust.RootKeyID,
		RootEpoch: 1, Version: 1, Digest: refreshstore.Digest(sha256.Sum256(manifestBody)), RootPublicKey: root,
		Body: manifestBody, Signature: ed25519.Sign(rootKey, manifestBody)}
	if err := broker.EnableRefreshWithManifestHTTP(registry, signing, sha256.Sum256([]byte("fixture-fingerprint-key")),
		authbroker.ManifestBootstrap{Trust: rootTrust, Snapshots: []refreshstore.ManifestSnapshot{snapshot}}); err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = broker
	server.StartTLS()
	defer server.Close()
	base, browser := handoffClients(t, server)
	trust, err := DevelopmentReleaseTrust(origin, app, base64.RawURLEncoding.EncodeToString(signing.Public().(ed25519.PublicKey)),
		rootTrust.RootPublicKey, rootTrust.RootEpoch, rootTrust.NotBefore)
	if err != nil {
		t.Fatal(err)
	}
	base, err = base.WithReleaseTrust(trust)
	if err != nil {
		t.Fatal(err)
	}
	local, err := credentials.OpenLocal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.ConnectGitHub(ctx, local, "default", "different-app", func(context.Context, string) error {
		t.Fatal("wrong App opened a browser")
		return nil
	}); !errors.Is(err, ErrManifestTrust) {
		t.Fatal("wrong App accepted", err)
	}
	for _, mode := range []string{"success", "no-write", "ambiguous-write", "before-activation", "lost-response", "tampered-response", "tampered-grant", "wrong-generation", "expired-grant", "substituted-root", "substituted-protocol", "substituted-app"} {
		t.Run(mode, func(t *testing.T) {
			id := credentials.ProfileID{Service: "github", Registration: authproto.GitHubRegistration(app), Name: authproto.Random()}
			err := local.WithTemporarySigningKey(ctx, func(key credentials.SigningKey) error {
				defer local.Delete(ctx, id)
				vault := &testEnrollmentVault{Store: local, key: key}
				if mode == "no-write" || mode == "ambiguous-write" {
					vault.outcome = mode
				}
				var attempts atomic.Int32
				var failed atomic.Bool
				transport := mockGitHubTransport(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case authproto.EnrollmentChallengePath:
						return server.Client().Transport.RoundTrip(r)
					case authproto.EnrollmentActivatePath:
						attempts.Add(1)
						interrupted := !failed.Swap(true)
						if interrupted && mode == "before-activation" {
							return nil, errors.New("test-only secret diagnostic")
						}
						response, err := server.Client().Transport.RoundTrip(r)
						if err != nil {
							return nil, err
						}
						if interrupted && mode == "lost-response" {
							response.Body.Close()
							return nil, errors.New("test-only secret diagnostic")
						}
						if interrupted && mode == "tampered-response" {
							raw, err := io.ReadAll(response.Body)
							response.Body.Close()
							if err != nil {
								return nil, err
							}
							response.Body = io.NopCloser(bytes.NewReader(bytes.Replace(raw, []byte(`"account_id":"42"`), []byte(`"account_id":"43"`), 1)))
						}
						return response, nil
					default:
						return nil, errors.New("unexpected activation path")
					}
				})
				client := base.WithEnrollmentTransport(transport)
				if mode == "tampered-grant" || mode == "wrong-generation" || mode == "expired-grant" ||
					mode == "substituted-root" || mode == "substituted-protocol" || mode == "substituted-app" {
					copyHTTP := *client.http
					copyHTTP.Transport = mockGitHubTransport(func(r *http.Request) (*http.Response, error) {
						res, err := base.http.Transport.RoundTrip(r)
						if err == nil && strings.HasSuffix(r.URL.Path, "/redeem") {
							body, readErr := io.ReadAll(res.Body)
							res.Body.Close()
							if readErr != nil {
								return nil, readErr
							}
							if mode == "tampered-grant" {
								body = bytes.Replace(body, []byte(`"account_id":"42"`), []byte(`"account_id":"43"`), 1)
							} else {
								var result authproto.Result
								if err := authproto.Decode(body, &result); err != nil || result.Grant == nil || result.Grant.Enrollment == nil {
									return nil, errors.New("missing enrollment fixture")
								}
								switch mode {
								case "wrong-generation":
									result.Grant.Generation = 1
								case "expired-grant":
									result.Grant.Enrollment.Expires = time.Now().Unix()
								case "substituted-root":
									key, _, _ := ed25519.GenerateKey(rand.Reader)
									result.Grant.Enrollment.ManifestTrust.RootPublicKey = base64.RawURLEncoding.EncodeToString(key)
									result.Grant.Enrollment.ManifestTrust.RootKeyID = authproto.Ed25519KeyID(key)
									result.Grant.Enrollment.ManifestHead.RootKeyID = authproto.Ed25519KeyID(key)
								case "substituted-protocol":
									key, _, _ := ed25519.GenerateKey(rand.Reader)
									result.Grant.Enrollment.ProtocolKey = base64.RawURLEncoding.EncodeToString(key)
								case "substituted-app":
									result.Grant.ClientID = "other-app"
									result.Grant.Enrollment.ManifestTrust.ClientID = "other-app"
									result.Grant.Enrollment.ManifestHead.ClientID = "other-app"
								}
								body, err = json.Marshal(result)
								if err != nil {
									return nil, err
								}
								payload, err := r.GetBody()
								if err != nil {
									return nil, err
								}
								request, err := io.ReadAll(payload)
								payload.Close()
								if err != nil {
									return nil, err
								}
								res.Header, err = authproto.SignLeaseResponse(signing, body, request, r.URL.String(), authproto.EnrollmentGrantTag, time.Now().Unix())
								if err != nil {
									return nil, err
								}
								res.Header.Set("Content-Type", "application/json")
							}
							res.Body = io.NopCloser(bytes.NewReader(body))
						}
						return res, err
					})
					client.http = &copyHTTP
				}
				login, err := client.ConnectGitHub(ctx, vault, id.Name, app, func(ctx context.Context, target string) error {
					return simulateBrowser(ctx, browser, target, "mock-github")
				})
				if mode == "tampered-grant" || mode == "wrong-generation" || mode == "expired-grant" ||
					mode == "substituted-root" || mode == "substituted-protocol" || mode == "substituted-app" {
					if !errors.Is(err, ErrBroker) || vault.saved.Enrollment != nil || attempts.Load() != 0 {
						t.Fatalf("unauthenticated grant was accepted: %v", err)
					}
					return nil
				}
				if vault.saved.Enrollment == nil {
					t.Fatalf("missing authenticated grant: %v", err)
				}
				connection := refreshstore.ConnectionID{ClientID: app, ID: vault.saved.ConnectionID}
				state, readErr := registry.Connection(ctx, connection)
				if readErr != nil {
					return readErr
				}
				switch mode {
				case "success", "ambiguous-write":
					if err != nil || login != "octocat" || state.Status != refreshstore.Active {
						t.Fatalf("enrollment did not activate: %v", err)
					}
				case "no-write":
					if !errors.Is(err, credentials.ErrVaultUnavailable) || attempts.Load() != 0 || state.Status != refreshstore.EnrollmentPending {
						t.Fatalf("uncommitted grant reached activation: %v", err)
					}
					return nil
				default:
					if !errors.Is(err, ErrEnrollment) || login != "" || strings.Contains(err.Error(), "secret") {
						t.Fatalf("interruption did not produce a safe pending result: %v", err)
					}
					if mode == "before-activation" && state.Status != refreshstore.EnrollmentPending ||
						mode != "before-activation" && state.Status != refreshstore.Active {
						t.Fatal("unexpected broker crash-boundary state")
					}
					creds, err := github.NewLocalCredentials(app, local)
					if err != nil {
						return err
					}
					if _, err := creds.Source(id.Name); err == nil {
						t.Fatal("unverified local enrollment exposed a token source")
					}
					reopened, err := credentials.OpenLocal()
					if err != nil {
						return err
					}
					client := base.WithEnrollmentTransport(transport)
					n := exchanges.Load()
					resumed := make(chan error, 2)
					for range 2 {
						go func() {
							login, err := client.ResumeEnrollment(ctx, reopened, id)
							if err == nil && login != "octocat" {
								err = ErrEnrollment
							}
							resumed <- err
						}()
					}
					for range 2 {
						if err := <-resumed; err != nil {
							return err
						}
					}
					if n != exchanges.Load() || attempts.Load() < 2 || attempts.Load() > 3 {
						t.Fatal("restart repeated OAuth or made unexpected activation attempts")
					}
				}
				p, err := local.Read(ctx, id)
				if err != nil || p.Enrollment == nil || !p.Enrollment.Active || p.Enrollment.ID != vault.saved.Enrollment.ID || p.Generation != 0 {
					t.Fatalf("confirmed activation was not persisted: %v", err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEnrollmentExpiryValidation(t *testing.T) {
	// Boundaries are exclusive at the initial grant. Once committed, expiry
	// reconciliation uses the authenticated broker result instead.
	now := time.Now().Unix()
	g := authproto.EnrollmentGrant{Origin: "https://broker.example", ID: authproto.Random(), Receipt: authproto.Random(),
		Expires: now, ProtocolKey: authproto.Random()}
	if !g.Valid() {
		t.Fatal("well-formed record rejected before applying time policy")
	}
	g.Expires = -1
	if g.Valid() {
		t.Fatal("malformed expiry accepted")
	}
}
