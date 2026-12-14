package authbroker

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
)

type fencedHTTPStore struct{ refreshstore.Store }

func (fencedHTTPStore) Connection(context.Context, refreshstore.ConnectionID) (refreshstore.Connection, error) {
	return refreshstore.Connection{}, refreshstore.ErrFenced
}

func TestProtocolHTTPRejectsUnsafeRequests(t *testing.T) {
	const origin = "https://broker.example"
	b, err := NewGitHub(origin, "fixture-app", "fixture-secret-only-in-test", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.EnableRefreshHTTP(fencedHTTPStore{}, key, sha256.Sum256([]byte("fixture-key"))); err != nil {
		t.Fatal(err)
	}
	run := func(method, path, body string, alter func(*http.Request), want int) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "broker.example"
		req.TLS = &tls.ConnectionState{}
		req.Header.Set("Content-Type", "application/json")
		if alter != nil {
			alter(req)
		}
		w := httptest.NewRecorder()
		b.ServeHTTP(w, req)
		if w.Code != want || w.Header().Get("Signature") != "" || strings.Contains(w.Body.String(), "sensitive-fixture") {
			t.Fatalf("%s %s: HTTP %d, want %d without signature or request data", method, path, w.Code, want)
		}
		if want == http.StatusMethodNotAllowed && w.Header().Get("Allow") != "POST" {
			t.Fatal("method rejection did not advertise POST")
		}
	}
	for _, path := range []string{authproto.EnrollmentChallengePath, authproto.EnrollmentActivatePath, RefreshLeasePath, RefreshRotatePath,
		RefreshTerminalPath, RefreshChallengePath, RefreshRecoverPath, RefreshAckPath} {
		run("GET", path, "", nil, http.StatusMethodNotAllowed)
		run("POST", path+"/", "{}", nil, http.StatusNotFound)
		run("POST", path+"?next=1", "{}", nil, http.StatusBadRequest)
		run("POST", path, "{}", func(r *http.Request) { r.TLS = nil }, http.StatusBadRequest)
		run("POST", path, "{}", func(r *http.Request) { r.Host = "other.example" }, http.StatusBadRequest)
		run("POST", path, "{}", func(r *http.Request) { r.Header.Set("Origin", "https://other.example") }, http.StatusForbidden)
		run("POST", path, "{}", func(r *http.Request) { r.Header.Set("Forwarded", "host=broker.example") }, http.StatusBadRequest)
		run("POST", path, "{}", func(r *http.Request) { r.Header.Add("Content-Type", "application/json") }, http.StatusUnsupportedMediaType)
		run("POST", path, "{}", func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }, http.StatusUnsupportedMediaType)
		run("POST", path, strings.Repeat("sensitive-fixture", 200), nil, http.StatusRequestEntityTooLarge)
		run("POST", path, strings.Repeat("sensitive-fixture", 200), func(r *http.Request) { r.ContentLength = -1 }, http.StatusRequestEntityTooLarge)
		run("POST", path, `{"nonce":"abc","nonce":"abc"}`, nil, http.StatusBadRequest)
		run("POST", path, `{"unknown":"sensitive-fixture"}`, nil, http.StatusBadRequest)
		run("POST", path, " {}", nil, http.StatusBadRequest)
	}
	n := authproto.Random()
	input := RefreshTerminalInput{RefreshRequestScope: RefreshRequestScope{RefreshScope: RefreshScope{ClientID: "fixture-app", ConnectionID: n, OperationID: n,
		ExpectedGeneration: "0", SigningKeyID: n}, Nonce: n}, LeaseID: n,
		LeaseDigest: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}
	data, err := authproto.CanonicalProtocolJSON(input)
	if err != nil {
		t.Fatal(err)
	}
	run("POST", RefreshTerminalPath, string(data), nil, http.StatusServiceUnavailable)
	run("POST", "/v1/github/refresh/%74erminal", string(data), nil, http.StatusBadRequest)
}
