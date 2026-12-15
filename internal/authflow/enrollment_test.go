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

type coordinatorIssuer func(context.Context, string) ([]byte, error)

func (f coordinatorIssuer) Refresh(ctx context.Context, token string) ([]byte, error) {
	return f(ctx, token)
}

type coordinatorSender struct {
	key             recovery.PrivateKey
	root            ed25519.PublicKey
	body, signature []byte
}

func (s coordinatorSender) Pin(_ context.Context, op recovery.Operation, now time.Time) (recovery.Pin, recovery.PrivateKey, error) {
	trust, err := recovery.NewTrust(op.Connection, s.root, s.body, s.signature, now)
	if err != nil {
		return recovery.Pin{}, recovery.PrivateKey{}, err
	}
	pin, err := trust.Pin(op, now)
	return pin, s.key, err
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
	registryPath := filepath.Join(t.TempDir(), "enrollment.db")
	registry, err := refreshstore.CreateLocal(ctx, registryPath, filepath.Join(t.TempDir(), "authority.db"))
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
	var rotations atomic.Int32
	var uncertain atomic.Bool
	if err := broker.EnableRefreshWorkerForTesting(coordinatorIssuer(func(_ context.Context, _ string) ([]byte, error) {
		count := rotations.Add(1)
		if uncertain.Load() {
			return nil, errors.New("fixture issuer transport failure")
		}
		return []byte(fmt.Sprintf(`{"access_token":"ghu_rotated_%d","refresh_token":"ghr_rotated_%d","access_expires":%d,"refresh_expires":%d,"account_id":"42"}`,
			count, count, time.Now().Add(time.Hour).Unix(), time.Now().Add(60*time.Hour).Unix())), nil
	}), coordinatorSender{key: sender, root: root, body: manifestBody, signature: snapshot.Signature}); err != nil {
		t.Fatal(err)
	}
	var processProbe atomic.Pointer[processRefreshProbe]
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probe := processProbe.Load(); probe != nil {
			probe.serve(broker, w, r)
			return
		}
		broker.ServeHTTP(w, r)
	})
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
	for _, mode := range []string{"valid", "near-expiry", "lost-response", "restart-after-dispatch", "ack-failure", "uncertain"} {
		t.Run("refresh-"+mode, func(t *testing.T) {
			id := credentials.ProfileID{Service: "github", Registration: authproto.GitHubRegistration(app), Name: authproto.Random()}
			defer local.Delete(ctx, id)
			defer func() {
				p, err := local.Read(ctx, id)
				if err != nil {
					return
				}
				for _, journal := range []*credentials.PendingRefresh{p.Pending, p.Acknowledged} {
					if journal != nil {
						if err := local.DeleteOperationKey(ctx, journal.Binding(), func(credentials.Profile, error) bool { return true }); err != nil {
							t.Error(err)
						}
					}
				}
			}()
			if _, err := base.ConnectGitHub(ctx, local, id.Name, app, func(ctx context.Context, target string) error {
				return simulateBrowser(ctx, browser, target, "mock-github")
			}); err != nil {
				t.Fatal(err)
			}
			p, err := local.Read(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			start := rotations.Load()
			uncertain.Store(mode == "uncertain")
			defer uncertain.Store(false)
			margin := time.Minute
			if mode != "valid" {
				margin = 6 * time.Minute
			}
			client := base
			attemptCtx, cancelAttempt := context.WithCancel(ctx)
			defer cancelAttempt()
			if mode == "lost-response" || mode == "ack-failure" || mode == "restart-after-dispatch" {
				copyClient := *base
				httpCopy := *base.http
				httpCopy.Transport = mockGitHubTransport(func(req *http.Request) (*http.Response, error) {
					if mode == "ack-failure" && req.URL.Path == authbroker.RefreshAckPath {
						return nil, errors.New("fixture ACK connection failure")
					}
					res, err := base.http.Transport.RoundTrip(req)
					if (mode == "lost-response" || mode == "restart-after-dispatch") && err == nil && req.URL.Path == authbroker.RefreshRotatePath {
						res.Body.Close()
						if mode == "restart-after-dispatch" {
							cancelAttempt()
						}
						return nil, errors.New("simulated lost response")
					}
					return res, err
				})
				copyClient.http = &httpCopy
				client = &copyClient
				if err := local.WithProfile(ctx, id, func(edit *credentials.Edit) error {
					current, err := edit.Current()
					if err != nil {
						return err
					}
					current.AccessExpires = time.Now().Add(-time.Second)
					edit.Replace(current)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			coordinator, err := NewRefreshCoordinator(client, local, margin)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "near-expiry" {
				if err := coordinator.prepare(ctx, id, p); err != nil {
					t.Fatal(err)
				}
				prepared, err := local.Read(ctx, id)
				if err != nil || prepared.Pending == nil || prepared.Pending.Pin.LeaseDigest != "" || rotations.Load() != start {
					t.Fatal("preparation did not survive without a lease", err)
				}
				reopened, err := credentials.OpenLocal()
				if err != nil {
					t.Fatal(err)
				}
				coordinator, err = NewRefreshCoordinator(base, reopened, margin)
				if err != nil {
					t.Fatal(err)
				}
			}
			token, err := coordinator.AccessToken(attemptCtx, id, p.AccountID, p.ConnectionID)
			if mode == "restart-after-dispatch" {
				if !errors.Is(err, context.Canceled) || token != "" {
					t.Fatal("interrupted dispatch unexpectedly returned a token", err)
				}
				saved, readErr := local.Read(ctx, id)
				if readErr != nil || saved.Pending == nil || saved.Pending.Stage != credentials.RefreshDispatched || saved.Generation != 0 {
					t.Fatal("interrupted dispatch lost its journal", readErr)
				}
				reopened, openErr := credentials.OpenLocal()
				if openErr != nil {
					t.Fatal(openErr)
				}
				restarted, initErr := NewRefreshCoordinator(base, reopened, margin)
				if initErr != nil {
					t.Fatal(initErr)
				}
				token, err = restarted.AccessToken(ctx, id, p.AccountID, p.ConnectionID)
				if err != nil {
					t.Fatal(err)
				}
			}
			if mode == "uncertain" {
				if !errors.Is(err, ErrRefresh) || token != "" {
					t.Fatal("uncertain refresh did not fail closed", err)
				}
				saved, err := local.Read(ctx, id)
				if err != nil || saved.Generation != 0 || saved.Pending == nil || saved.Pending.Stage != credentials.RefreshDispatched ||
					saved.AccessToken != p.AccessToken || rotations.Load() != start+1 {
					t.Fatal("uncertain refresh lost durable state", err)
				}
				reopened, err := credentials.OpenLocal()
				if err != nil {
					t.Fatal(err)
				}
				restarted, err := NewRefreshCoordinator(base, reopened, margin)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := restarted.AccessToken(ctx, id, p.AccountID, p.ConnectionID); !errors.Is(err, ErrRefresh) || rotations.Load() != start+1 {
					t.Fatal("uncertain refresh dispatched again", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			saved, err := local.Read(ctx, id)
			if err != nil || token != saved.AccessToken {
				t.Fatal("returned token was not durable", err)
			}
			if mode == "valid" {
				if saved.Generation != 0 || rotations.Load() != start {
					t.Fatal("valid token initiated refresh")
				}
				return
			}
			if saved.Generation != 1 || rotations.Load() != start+1 {
				t.Fatal("rotation or retention state mismatch")
			}
			if mode == "ack-failure" {
				if saved.Pending == nil || saved.Pending.Stage != credentials.RefreshAwaitingAcknowledgment || saved.Acknowledged != nil {
					t.Fatal("failed ACK lost its committed journal")
				}
			} else if saved.Pending != nil || saved.Acknowledged == nil {
				t.Fatal("ACK did not preserve the recovery key reference")
			}
			reopened, err := credentials.OpenLocal()
			if err != nil {
				t.Fatal(err)
			}
			restarted, err := NewRefreshCoordinator(base, reopened, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := restarted.AccessToken(ctx, id, p.AccountID, p.ConnectionID); err != nil || got != token || rotations.Load() != start+1 {
				t.Fatal("restart did not reuse committed token", err)
			}
			if mode == "near-expiry" {
				if err := local.WithProfile(ctx, id, func(edit *credentials.Edit) error {
					row, err := edit.Current()
					if err != nil {
						return err
					}
					row.AccessExpires = time.Now().Add(-time.Second)
					edit.Replace(row)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				results := make(chan error, 2)
				for _, caller := range []*RefreshCoordinator{coordinator, restarted} {
					go func() { _, err := caller.AccessToken(ctx, id, p.AccountID, p.ConnectionID); results <- err }()
				}
				for range 2 {
					if err := <-results; err != nil {
						t.Fatal(err)
					}
				}
				latest, err := local.Read(ctx, id)
				if err != nil || latest.Generation != 2 || rotations.Load() != start+2 || latest.Acknowledged == nil ||
					latest.Acknowledged.ExpectedGeneration != 1 {
					t.Fatal("next generation was not coordinated", err)
				}
				if exists, err := local.OperationKeyExists(ctx, saved.Acknowledged.Binding()); err != nil || exists {
					t.Fatal("superseded recovery key was not retired", err)
				}
			}
		})
	}
	t.Run("refresh-separate-processes", func(t *testing.T) {
		verifySeparateRefreshProcesses(t, base, browser, server, local, registryPath, app, &rotations, &processProbe)
	})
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
