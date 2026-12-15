package authbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

func TestManifestBootstrapHeadAndExactVersionHTTP(t *testing.T) {
	ctx := context.Background()
	const origin, app, account = "https://broker.example", "fixture-app", "4242"
	now := time.Now()
	db := filepath.Join(t.TempDir(), "refresh.db")
	authorityDir := filepath.Join(t.TempDir(), "authority")
	if err := os.MkdirAll(authorityDir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := refreshstore.CreateLocal(ctx, db, filepath.Join(authorityDir, "fence.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rootPub, rootPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(rootPriv)
	sender, err := recovery.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	senderPublic, err := sender.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	senderID, err := recovery.SenderKeyID(senderPublic[:])
	if err != nil {
		t.Fatal(err)
	}
	manifest := recovery.Manifest{ClientID: app, ExpiresAt: now.Add(48 * time.Hour).Unix(),
		Keys: []recovery.SenderKey{{KeyID: senderID, NotAfter: now.Add(48 * time.Hour).Unix(),
			NotBefore: now.Add(-time.Minute).Unix(), PublicKey: base64.RawURLEncoding.EncodeToString(senderPublic[:])}},
		NotBefore: now.Add(-time.Minute).Unix(), Origin: origin, Protocol: recovery.ManifestProtocol, Version: "1"}
	body, err := manifest.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body)
	rootID := authproto.Ed25519KeyID(rootPub)
	snapshot := refreshstore.ManifestSnapshot{Origin: origin, ClientID: app, RootKeyID: rootID, RootEpoch: 1, Version: 1,
		Digest: refreshstore.Digest(digest), RootPublicKey: append([]byte(nil), rootPub...), Body: body,
		Signature: ed25519.Sign(rootPriv, body)}
	trust := authproto.ManifestTrust{Algorithm: "Ed25519", ClientID: app, NotBefore: now.Add(-time.Minute).Unix(),
		Origin: origin, Protocol: authproto.ManifestTrustProtocol, RootEpoch: "1", RootKeyID: rootID,
		RootPublicKey: base64.RawURLEncoding.EncodeToString(rootPub)}
	protocolPub, protocolPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(protocolPrivate)
	fingerprint := sha256.Sum256([]byte("test-only-token-fingerprint-key"))
	broker, err := NewGitHub(origin, app, "fixture-secret-only-in-test", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	broker.now = func() time.Time { return now }
	if err := broker.EnableRefreshWithManifestHTTP(store, protocolPrivate, fingerprint,
		ManifestBootstrap{Trust: trust, Snapshots: []refreshstore.ManifestSnapshot{snapshot}}); err != nil {
		t.Fatalf("enable trust routes: %v", err)
	}
	clientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientPublic, err := authproto.NewPublicKey(&clientKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	grant := &authproto.GitHubGrant{ClientID: app, ConnectionID: authproto.Random(), AccountID: account,
		RefreshToken: "ghr_fixture_refresh_token", RefreshExpires: now.Add(24 * time.Hour).Unix()}
	if err := broker.enrollment.register(ctx, grant, clientPublic); err != nil {
		t.Fatalf("register with manifest bootstrap: %v", err)
	}
	if grant.Enrollment == nil || !grant.Enrollment.Valid() || grant.Enrollment.ManifestTrust == nil ||
		grant.Enrollment.ManifestHead == nil || grant.Enrollment.ManifestTrust.RootKeyID == authproto.Ed25519KeyID(grant.Enrollment.PublicKey()) {
		t.Fatal("enrollment grant omitted or conflated independent manifest trust")
	}
	request := authproto.ManifestHeadRequest{AccountID: account, ClientID: app, ConnectionID: grant.ConnectionID,
		ExpectedGeneration: "0", Expires: now.Add(time.Minute).Unix(), Issued: now.Unix(), Origin: origin,
		RequestNonce: authproto.Random(), SigningKeyID: clientPublic.ID()}
	requestBody, err := authproto.CanonicalProtocolJSON(request)
	if err != nil {
		t.Fatal(err)
	}
	headReq, err := http.NewRequest(http.MethodPost, origin+authproto.ManifestHeadPath, bytes.NewReader(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	requestNonce := authproto.Nonce{Value: request.RequestNonce, Issued: request.Issued, Expires: request.Expires}
	if err := authproto.Sign(headReq, requestBody, leaseTestSigner{clientKey}, clientPublic, requestNonce); err != nil {
		t.Fatal(err)
	}
	headResponse := serveManifestRequest(t, broker, headReq, requestBody)
	if headResponse.Code != http.StatusOK || !authproto.VerifyLeaseResponse(protocolPub, headResponse.Code,
		headResponse.Header(), headResponse.Body.Bytes(), requestBody, origin+authproto.ManifestHeadPath,
		authproto.ManifestHeadSignatureTag, now.Unix()) {
		t.Fatalf("head response missing request-bound protocol signature: HTTP %d", headResponse.Code)
	}
	var response authproto.ManifestHeadResponse
	if err := authproto.DecodeCanonicalProtocol(headResponse.Body.Bytes(), &response); err != nil || !response.ValidFor(request, now.Unix()) || response.ManifestHead != *grant.Enrollment.ManifestHead {
		t.Fatalf("head response did not match enrollment bootstrap: %v", err)
	}
	// The pending connection can read its authenticated head before activation.
	// This does not grant refresh authority.
	connectionID := refreshstore.ConnectionID{ClientID: app, ID: grant.ConnectionID}
	scope := refreshstore.Scope{ConnectionID: connectionID, KeyID: clientPublic.ID(),
		OperationID: grant.Enrollment.ID, Action: refreshstore.ActivateAction}
	challenge, err := store.IssueChallenge(ctx, refreshstore.ChallengeRequest{Scope: scope, ClientNonce: authproto.Random(),
		Created: now.Unix(), Expires: now.Add(time.Minute).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Activate(ctx, refreshstore.Proof{Scope: scope, Nonce: challenge.Nonce}, sha256.Sum256([]byte(grant.Enrollment.Receipt))); err != nil {
		t.Fatalf("activate fixture connection: %v", err)
	}
	if got := serveManifestRequest(t, broker, headReq, requestBody); got.Code != http.StatusOK {
		t.Fatalf("active connection head rejected: %d", got.Code)
	}
	changedRequest := request
	changedRequest.RequestNonce = authproto.Random()
	changedBody, err := authproto.CanonicalProtocolJSON(changedRequest)
	if err != nil {
		t.Fatal(err)
	}
	tampered := serveManifestRequest(t, broker, headReq, changedBody)
	if tampered.Code != http.StatusForbidden || tampered.Header().Get("Signature") != "" {
		t.Fatalf("substituted head request was accepted: HTTP %d", tampered.Code)
	}
	duplicateHeader := headReq.Clone(ctx)
	duplicateHeader.Header.Add("Signature", headReq.Header.Get("Signature"))
	if got := serveManifestRequest(t, broker, duplicateHeader, requestBody); got.Code != http.StatusForbidden {
		t.Fatalf("duplicated request signature accepted: HTTP %d", got.Code)
	}
	getHead := httptest.NewRequest(http.MethodGet, authproto.ManifestHeadPath, nil)
	getHead.Host, getHead.TLS = "broker.example", &tls.ConnectionState{}
	getHeadResponse := httptest.NewRecorder()
	broker.ServeHTTP(getHeadResponse, getHead)
	if getHeadResponse.Code != http.StatusMethodNotAllowed || getHeadResponse.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("manifest head accepted wrong method: HTTP %d", getHeadResponse.Code)
	}

	get := httptest.NewRequest(http.MethodGet, authproto.ManifestVersionPath+"1", nil)
	get.Host, get.TLS = "broker.example", &tls.ConnectionState{}
	getResponse := httptest.NewRecorder()
	broker.ServeHTTP(getResponse, get)
	gotSignature, sigErr := base64.RawURLEncoding.Strict().DecodeString(getResponse.Header().Get(authproto.ManifestSignatureHeader))
	if getResponse.Code != http.StatusOK || getResponse.Header().Get("Content-Type") != "application/json" ||
		getResponse.Header().Get(authproto.ManifestRootKeyIDHeader) != rootID || sigErr != nil ||
		!ed25519.Verify(rootPub, getResponse.Body.Bytes(), gotSignature) || !bytes.Equal(getResponse.Body.Bytes(), body) {
		t.Fatalf("exact manifest response invalid: HTTP %d", getResponse.Code)
	}
	badVersion := httptest.NewRequest(http.MethodGet, authproto.ManifestVersionPath+"01", nil)
	badVersion.Host, badVersion.TLS = "broker.example", &tls.ConnectionState{}
	badResponse := httptest.NewRecorder()
	broker.ServeHTTP(badResponse, badVersion)
	if badResponse.Code != http.StatusBadRequest {
		t.Fatalf("noncanonical manifest version returned HTTP %d", badResponse.Code)
	}
	query := httptest.NewRequest(http.MethodGet, authproto.ManifestVersionPath+"1?format=json", nil)
	query.Host, query.TLS = "broker.example", &tls.ConnectionState{}
	queryResponse := httptest.NewRecorder()
	broker.ServeHTTP(queryResponse, query)
	if queryResponse.Code != http.StatusBadRequest {
		t.Fatalf("manifest query string was accepted: HTTP %d", queryResponse.Code)
	}
}

func serveManifestRequest(t *testing.T, broker *Broker, req *http.Request, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	serverReq := httptest.NewRequest(http.MethodPost, req.URL.RequestURI(), bytes.NewReader(body))
	serverReq.Host, serverReq.TLS = req.URL.Host, &tls.ConnectionState{}
	serverReq.Header = req.Header.Clone()
	w := httptest.NewRecorder()
	broker.ServeHTTP(w, serverReq)
	return w
}
