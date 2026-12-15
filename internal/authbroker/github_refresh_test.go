package authbroker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/authbroker/refreshstore"
)

const githubRefreshFixture = `{"access_token":"ghu_replacement","refresh_token":"ghr_replacement","expires_in":28800,"refresh_token_expires_in":15897600,"scope":"","token_type":"bearer"}`

type refreshManifestOverride struct {
	manifestStore
	current refreshstore.ManifestSnapshot
}

func (s refreshManifestOverride) CurrentManifest(context.Context, string, string) (refreshstore.ManifestSnapshot, error) {
	return s.current, nil
}

func refreshTestTransport(t *testing.T, handle http.HandlerFunc) http.RoundTripper {
	t.Helper()
	server := httptest.NewTLSServer(handle)
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return upstream(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != githubToken && req.URL.String() != githubUser {
			t.Error("unexpected GitHub target")
			return nil, errors.New("unexpected test request")
		}
		if req.Method == http.MethodPost && (req.GetBody != nil || req.Header.Get("Idempotency-Key") != "") {
			t.Error("refresh POST is eligible for replay")
		}
		copy := req.Clone(req.Context())
		copy.URL.Scheme, copy.URL.Host = target.Scheme, target.Host
		copy.Host = target.Host
		return server.Client().Transport.RoundTrip(copy)
	})
}

func TestGitHubRefreshAdapterThroughWorker(t *testing.T) {
	for _, account := range []string{"4242", "4243"} {
		t.Run(account, func(t *testing.T) {
			var rotations, accounts atomic.Int32
			transport := refreshTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/login/oauth/access_token":
					rotations.Add(1)
					if r.Method != http.MethodPost || r.URL.RawQuery != "" ||
						r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
						r.Header.Get("Accept") != "application/json" || r.Header.Get("Authorization") != "" ||
						r.ParseForm() != nil || len(r.PostForm) != 4 || r.PostForm.Get("grant_type") != "refresh_token" ||
						r.PostForm.Get("client_id") != "boba-test-app" || r.PostForm.Get("client_secret") != "test-only-never-used-client-secret" ||
						r.PostForm.Get("refresh_token") != workerFixtureToken {
						t.Error("incorrect GitHub OAuth request")
						w.WriteHeader(400)
						return
					}
					_, _ = io.WriteString(w, githubRefreshFixture)
				case "/user":
					accounts.Add(1)
					if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer ghu_replacement" {
						t.Error("incorrect account verification request")
					}
					_, _ = io.WriteString(w, `{"id":`+account+`,"login":"octocat"}`)
				default:
					t.Error("unexpected mock path")
					w.WriteHeader(404)
				}
			})
			f := newWorkerFixture(t, nil, false, transport)
			start := time.Now().Unix()
			proof := f.proof(refreshstore.RotateAction)
			rotate := f.postRotate(proof)
			end := time.Now().Unix()
			want := `"state":"committed"`
			if account != "4242" {
				want = `"state":"uncertain"`
			}
			if rotate.Code != 200 || !strings.Contains(rotate.Body.String(), want) ||
				strings.Contains(rotate.Body.String(), "replacement") || strings.Contains(rotate.Body.String(), workerFixtureToken) {
				t.Fatalf("unexpected sanitized worker status: HTTP %d", rotate.Code)
			}
			if account == "4242" {
				result, err := f.recovery(f.proof(refreshstore.RecoverAction))
				if err != nil || result.AccessToken != "ghu_replacement" || result.RefreshToken != "ghr_replacement" ||
					result.AccountID != "4242" || result.CommitReceipt == "" || result.AccessExpires < start+28800 ||
					result.AccessExpires > end+28800 || result.RefreshExpires-result.AccessExpires != 15897600-28800 {
					t.Fatal("incorrect decrypted credential result", err)
				}
			}
			// A replay of the actual signed request cannot send another POST.
			f.postRotate(proof)
			if rotations.Load() != 1 || accounts.Load() != 1 {
				t.Fatal("unexpected upstream calls")
			}
		})
	}
}

func TestGitHubRefreshAdapterRejectsAmbiguousResponses(t *testing.T) {
	for _, tt := range []struct {
		name     string
		status   int
		body     string
		expected error
	}{
		{"invalid token", 200, `{"error":"bad_refresh_token","error_description":"fixture-secret"}`, ErrInvalidRefreshToken},
		{"invalid token 400", 400, `{"error":"bad_refresh_token"}`, ErrInvalidRefreshToken},
		{"mixed response", 200, `{"error":"bad_refresh_token","access_token":"ghu_secret"}`, errGitHubRefreshOutcome},
		{"oauth error", 200, `{"error":"incorrect_client_credentials","error_description":"fixture-secret"}`, errGitHubRefreshOutcome},
		{"unexpected status", 503, `{"error":"bad_refresh_token"}`, errGitHubRefreshOutcome},
		{"redirect", 307, "", errGitHubRefreshOutcome},
		{"malformed", 200, `{"refresh_token":"fixture-secret"`, errGitHubRefreshOutcome},
		{"duplicate", 200, `{"error":"bad_refresh_token","ERROR":"fixture-secret"}`, errGitHubRefreshOutcome},
		{"oversized", 200, strings.Repeat("x", refreshIssuerMaxBody+1), errGitHubRefreshOutcome},
		{"unchanged refresh token", 200, strings.ReplaceAll(githubRefreshFixture, "ghr_replacement", workerFixtureToken), errGitHubRefreshOutcome},
		{"invalid expiry", 200, strings.ReplaceAll(githubRefreshFixture, "28800", "-1"), errGitHubRefreshOutcome},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			transport := refreshTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != "/login/oauth/access_token" {
					t.Error("unexpected extra upstream request")
				}
				w.Header().Set("Location", githubUser)
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			b, err := NewGitHub("https://broker.example", "fixture-app", "fixture-secret-only-in-test", false, transport)
			if err != nil {
				t.Fatal(err)
			}
			data, err := b.github.Refresh(context.Background(), workerFixtureToken)
			if !errors.Is(err, tt.expected) || len(data) != 0 || requests.Load() != 1 ||
				strings.Contains(err.Error(), "fixture-secret") || strings.Contains(err.Error(), workerFixtureToken) {
				t.Fatal("refresh did not fail safely")
			}
		})
	}
}

func TestGitHubRefreshAdapterDoesNotReplayOnTimeout(t *testing.T) {
	for _, processed := range []bool{false, true} {
		var requests, rotations atomic.Int32
		transport := refreshTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/login/oauth/access_token" {
				requests.Add(1)
				if !processed {
					select {
					case <-r.Context().Done():
					case <-time.After(time.Second):
					}
					return
				}
				rotations.Add(1)
				_, _ = io.WriteString(w, githubRefreshFixture)
				return
			}
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
		})
		b, err := NewGitHub("https://broker.example", "fixture-app", "fixture-secret-only-in-test", false, transport)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
		data, err := b.github.Refresh(ctx, workerFixtureToken)
		cancel()
		if len(data) != 0 || !errors.Is(err, errGitHubRefreshOutcome) || requests.Load() != 1 || (rotations.Load() == 1) != processed {
			t.Fatalf("timeout did not preserve uncertainty, processing=%v", processed)
		}
	}
}
