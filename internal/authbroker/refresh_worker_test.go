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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

const workerFixtureToken = "ghr_old-refresh-token"

type workerIssuerFunc func(context.Context, string) ([]byte, error)

func (f workerIssuerFunc) Refresh(ctx context.Context, token string) ([]byte, error) {
	return f(ctx, token)
}

type workerSender struct {
	trust  *recovery.Trust
	key    recovery.PrivateKey
	mu     sync.Mutex
	called int
}

func (s *workerSender) Pin(_ context.Context, op recovery.Operation, now time.Time) (recovery.Pin, recovery.PrivateKey, error) {
	s.mu.Lock()
	s.called++
	s.mu.Unlock()
	pin, err := s.trust.Pin(op, now)
	return pin, s.key, err
}

type commitFailureStore struct{ refreshstore.Store }

func (s commitFailureStore) Commit(context.Context, refreshstore.Permit, refreshstore.SealedResult) error {
	return errors.New("injected durable commit failure")
}

type workerFixture struct {
	t            *testing.T
	ctx          context.Context
	store        *refreshstore.Local
	broker       *Broker
	client       *ecdsa.PrivateKey
	clientPublic authproto.PublicKey
	protocolPriv ed25519.PrivateKey
	protocolPub  ed25519.PublicKey
	fingerprint  [32]byte
	connection   refreshstore.ConnectionID
	operation    string
	recipient    recovery.PrivateKey
	recipientPub [32]byte
	senderKey    recovery.PrivateKey
	senderID     string
	sender       *workerSender
	lease        authproto.RefreshLease
	leaseRef     refreshstore.LeaseRef
	issuer       RefreshIssuer
	database     string
	authority    string
}

func newWorkerFixture(t *testing.T, issuer RefreshIssuer, failCommit bool, liveTransport ...http.RoundTripper) *workerFixture {
	t.Helper()
	ctx := context.Background()
	db, authority := filepath.Join(t.TempDir(), "refresh.db"), filepath.Join(t.TempDir(), "authority.db")
	store, err := refreshstore.CreateLocal(ctx, db, authority)
	if err != nil {
		t.Fatalf("create fixture store: %v", err)
	}
	client, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate signing key: %v", err)
	}
	clientPublic, err := authproto.NewPublicKey(&client.PublicKey)
	if err != nil {
		t.Fatalf("make signing public key: %v", err)
	}
	protocolPub, protocolPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate protocol key: %v", err)
	}
	fingerprintKey := sha256.Sum256([]byte("fixture-only shared fingerprint key"))
	id := refreshstore.ConnectionID{ClientID: "boba-test-app", ID: authproto.Random()}
	operation := authproto.Random()
	const accountID, origin, receipt = "4242", "https://broker.example", "enrollment-receipt-fixture"
	oldFingerprint := fingerprintRefreshToken(fingerprintKey, id.ClientID, workerFixtureToken)
	if err := store.Register(ctx, refreshstore.Registration{ConnectionID: id, Origin: origin, AccountID: accountID,
		EnrollmentID: authproto.Random(), Key: clientPublic, Receipt: sha256.Sum256([]byte(receipt)),
		Fingerprint: oldFingerprint, RefreshExpires: time.Now().Add(time.Hour).Unix()}); err != nil {
		t.Fatalf("register fixture connection: %v", err)
	}
	challenge := func(scope refreshstore.Scope) refreshstore.Proof {
		t.Helper()
		input := refreshstore.ChallengeRequest{Scope: scope, ClientNonce: authproto.Random(),
			Created: time.Now().Unix(), Expires: time.Now().Add(45 * time.Second).Unix()}
		if scope.Action != refreshstore.ActivateAction {
			input.Origin, input.AccountID = origin, accountID
		}
		got, err := store.IssueChallenge(ctx, input)
		if err != nil {
			t.Fatalf("issue %s challenge: %v", scope.Action, err)
		}
		return refreshstore.Proof{Scope: scope, Nonce: got.Nonce}
	}
	enrollment, err := store.Connection(ctx, id)
	if err != nil {
		t.Fatalf("load registered fixture connection: %v", err)
	}
	activateScope := refreshstore.Scope{ConnectionID: id, KeyID: clientPublic.ID(), OperationID: enrollment.EnrollmentID, Action: refreshstore.ActivateAction}
	if err := store.Activate(ctx, challenge(activateScope), sha256.Sum256([]byte(receipt))); err != nil {
		t.Fatalf("activate fixture connection: %v", err)
	}
	recipient, err := recovery.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("generate recipient key: %v", err)
	}
	recipientPub, err := recipient.PublicKey()
	if err != nil {
		t.Fatalf("read recipient public key: %v", err)
	}
	senderKey, err := recovery.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("generate sender key: %v", err)
	}
	senderPublic, err := senderKey.PublicKey()
	if err != nil {
		t.Fatalf("read sender public key: %v", err)
	}
	senderID, err := recovery.SenderKeyID(senderPublic[:])
	if err != nil {
		t.Fatalf("derive sender key ID: %v", err)
	}
	rootPub, rootPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("construct sender trust manifest: %v", err)
	}
	manifest := recovery.Manifest{ClientID: id.ClientID, ExpiresAt: time.Now().Add(48 * time.Hour).Unix(),
		Keys: []recovery.SenderKey{{KeyID: senderID, NotAfter: time.Now().Add(48 * time.Hour).Unix(),
			NotBefore: time.Now().Add(-time.Minute).Unix(), PublicKey: base64.RawURLEncoding.EncodeToString(senderPublic[:])}},
		NotBefore: time.Now().Add(-time.Minute).Unix(), Origin: origin, Protocol: recovery.ManifestProtocol, Version: "1"}
	manifestBytes, err := manifest.Canonical()
	if err != nil {
		t.Fatalf("pin sender trust: %v", err)
	}
	trust, err := recovery.NewTrust(recovery.Connection{Origin: origin, ClientID: id.ClientID, AccountID: accountID,
		ConnectionID: id.ID, SigningKeyID: clientPublic.ID()}, rootPub, manifestBytes,
		ed25519.Sign(rootPriv, manifestBytes), time.Now())
	if err != nil {
		t.Fatalf("issue fixture lease: %v", err)
	}
	manifestDigest := sha256.Sum256(manifestBytes)
	rootID := authproto.Ed25519KeyID(rootPub)
	snapshot := refreshstore.ManifestSnapshot{Origin: origin, ClientID: id.ClientID, RootKeyID: rootID,
		RootEpoch: 1, Version: 1, RootPublicKey: append([]byte(nil), rootPub...), Body: manifestBytes,
		Signature: ed25519.Sign(rootPriv, manifestBytes)}
	copy(snapshot.Digest[:], manifestDigest[:])
	if err := store.InstallManifest(ctx, snapshot); err != nil {
		t.Fatalf("persist authorized sender manifest: %v", err)
	}
	sender := &workerSender{trust: trust, key: senderKey}
	leaseScope := refreshstore.Scope{ConnectionID: id, KeyID: clientPublic.ID(), OperationID: operation, Action: refreshstore.LeaseAction}
	lease, err := store.IssueLease(ctx, refreshstore.LeaseRequest{Proof: challenge(leaseScope), Origin: origin,
		AccountID: accountID, Recipient: recipientPub, Protocol: authproto.LeaseProtocolV2, SenderKeyID: senderID,
		ManifestRootEpoch: 1, ManifestRootKeyID: rootID, ManifestVersion: 1, ManifestDigest: refreshstore.Digest(manifestDigest)})
	if err != nil {
		t.Fatalf("issue fixture lease: %v", err)
	}
	leaseDigest, err := lease.Digest()
	if err != nil {
		t.Fatalf("digest fixture lease: %v", err)
	}
	var transport http.RoundTripper
	if len(liveTransport) != 0 {
		transport = liveTransport[0]
	}
	broker, err := NewGitHub(origin, id.ClientID, "test-only-never-used-client-secret", false, transport)
	if err != nil {
		t.Fatalf("construct GitHub broker fixture: %v", err)
	}
	if len(liveTransport) != 0 {
		root := authproto.ManifestTrust{Algorithm: "Ed25519", ClientID: id.ClientID, Origin: origin,
			NotBefore: manifest.NotBefore, Protocol: authproto.ManifestTrustProtocol, RootEpoch: "1",
			RootKeyID: rootID, RootPublicKey: base64.RawURLEncoding.EncodeToString(rootPub)}
		if err := broker.EnableRefreshWithManifestHTTP(store, protocolPriv, fingerprintKey, ManifestBootstrap{
			Trust: root, Snapshots: []refreshstore.ManifestSnapshot{snapshot}}); err != nil {
			t.Fatal(err)
		}
		wrong, err := recovery.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		if err := broker.EnableGitHubRefresh(ctx, senderID, wrong); err == nil {
			t.Fatal("mismatched sender was accepted")
		}
		manifest.Keys[0].Revoked = true
		revokedBody, err := manifest.Canonical()
		if err != nil {
			t.Fatal(err)
		}
		revoked := snapshot
		revoked.Body, revoked.Signature = revokedBody, ed25519.Sign(rootPriv, revokedBody)
		revoked.Digest = sha256.Sum256(revokedBody)
		broker.manifest.store = refreshManifestOverride{manifestStore: store, current: revoked}
		if err := broker.EnableGitHubRefresh(ctx, senderID, senderKey); err == nil {
			t.Fatal("revoked sender was accepted")
		}
		broker.manifest.store = store
		if err := broker.EnableGitHubRefresh(ctx, senderID, senderKey); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := broker.EnableRefreshHTTP(store, protocolPriv, fingerprintKey); err != nil {
			t.Fatalf("enable fixture broker refresh routes: %v", err)
		}
		if failCommit {
			broker.refresh.store = commitFailureStore{Store: store}
		}
		if err := broker.EnableRefreshWorkerForTesting(issuer, sender); err != nil {
			t.Fatalf("enable fixture worker: %v", err)
		}
	}
	f := &workerFixture{t: t, ctx: ctx, store: store, broker: broker, client: client, clientPublic: clientPublic,
		protocolPriv: protocolPriv, protocolPub: protocolPub, fingerprint: fingerprintKey, connection: id,
		operation: operation, recipient: recipient, recipientPub: recipientPub, senderKey: senderKey,
		senderID: senderID, sender: sender, lease: lease,
		leaseRef: refreshstore.LeaseRef{LeaseID: lease.LeaseID, LeaseDigest: leaseDigest}, issuer: issuer,
		database: db, authority: authority}
	t.Cleanup(func() { _ = store.Close() })
	return f
}

func (f *workerFixture) proof(action refreshstore.Action) refreshstore.Proof {
	f.t.Helper()
	scope := refreshstore.Scope{ConnectionID: f.connection, KeyID: f.clientPublic.ID(),
		OperationID: f.operation, Action: action}
	connection, err := f.store.Connection(f.ctx, f.connection)
	if err != nil {
		f.t.Fatal(err)
	}
	got, err := f.store.IssueChallenge(f.ctx, refreshstore.ChallengeRequest{Scope: scope, ClientNonce: authproto.Random(),
		Created: time.Now().Unix(), Expires: time.Now().Add(45 * time.Second).Unix(), Origin: connection.Origin,
		AccountID: connection.AccountID})
	if err != nil {
		f.t.Fatal(err)
	}
	return refreshstore.Proof{Scope: scope, Nonce: got.Nonce}
}

func (f *workerFixture) rotateRequest(proof refreshstore.Proof) (*http.Request, []byte) {
	f.t.Helper()
	rotate := RefreshRotateInput{RefreshTerminalInput: RefreshTerminalInput{RefreshRequestScope: RefreshRequestScope{
		RefreshScope: RefreshScope{ClientID: f.connection.ClientID, ConnectionID: f.connection.ID,
			OperationID: f.operation, ExpectedGeneration: "0", SigningKeyID: f.clientPublic.ID()}, Nonce: proof.Nonce.Value},
		LeaseID: f.leaseRef.LeaseID, LeaseDigest: base64.RawURLEncoding.EncodeToString(f.leaseRef.LeaseDigest[:])},
		RecipientPublicKey: base64.RawURLEncoding.EncodeToString(f.recipientPub[:]), SenderKeyID: f.senderID,
		LeaseProtocol: f.lease.Protocol, ManifestRootEpoch: f.lease.ManifestRootEpoch,
		ManifestRootKeyID: f.lease.ManifestRootKeyID, ManifestVersion: f.lease.ManifestVersion,
		ManifestDigest: f.lease.ManifestDigest, RefreshToken: workerFixtureToken}
	body, err := authproto.CanonicalProtocolJSON(rotate)
	if err != nil {
		f.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(f.ctx, http.MethodPost, "https://broker.example"+RefreshRotatePath, bytes.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	if err := authproto.Sign(req, body, leaseTestSigner{key: f.client}, f.clientPublic, proof.Nonce); err != nil {
		f.t.Fatal(err)
	}
	return req, body
}

func (f *workerFixture) postRotate(proof refreshstore.Proof) *httptest.ResponseRecorder {
	f.t.Helper()
	req, body := f.rotateRequest(proof)
	return f.post(req, body)
}

func (f *workerFixture) post(req *http.Request, body []byte) *httptest.ResponseRecorder {
	f.t.Helper()
	serverReq := httptest.NewRequest(http.MethodPost, RefreshRotatePath, bytes.NewReader(body))
	serverReq.TLS = &tls.ConnectionState{}
	serverReq.Host = "broker.example"
	serverReq.ContentLength = int64(len(body))
	serverReq.Header = req.Header.Clone()
	w := httptest.NewRecorder()
	f.broker.ServeHTTP(w, serverReq)
	return w
}

func (f *workerFixture) recovery(proof refreshstore.Proof) (recovery.Result, error) {
	f.t.Helper()
	got, err := f.store.Recover(f.ctx, proof, f.leaseRef)
	if err != nil || got.Payload == nil {
		return recovery.Result{}, err
	}
	connection, err := f.store.Connection(f.ctx, f.connection)
	if err != nil {
		return recovery.Result{}, err
	}
	operation := recovery.Operation{Connection: recovery.Connection{Origin: connection.Origin, ClientID: connection.ClientID,
		AccountID: connection.AccountID, ConnectionID: connection.ID, SigningKeyID: f.clientPublic.ID()},
		OperationID: f.operation, ExpectedGeneration: proof.Generation, SenderKeyID: got.Payload.SenderKeyID}
	context := recovery.Context{Operation: operation, RecoveryExpires: got.RecoveryExpires}
	pin, err := f.trustPin(operation)
	if err != nil {
		return recovery.Result{}, err
	}
	return recovery.Open(pin, context, f.recipient, recovery.Envelope{SenderKeyID: got.Payload.SenderKeyID,
		RecoveryExpires: got.RecoveryExpires, EncapsulatedKey: got.Payload.EncapsulatedKey,
		Ciphertext: got.Payload.Ciphertext}, time.Now())
}

func (f *workerFixture) trustPin(operation recovery.Operation) (recovery.Pin, error) {
	return f.sender.trust.Pin(operation, time.Now())
}

func TestRefreshWorkerSealsAndCommitsFakeRotation(t *testing.T) {
	access, refresh := "ghu_fake-access-token", "ghr_fake-rotated-token"
	issuer := workerIssuerFunc(func(_ context.Context, token string) ([]byte, error) {
		if token != workerFixtureToken {
			return nil, errors.New("unexpected issuer credential")
		}
		return json.Marshal(refreshIssuerResponse{AccessToken: access, RefreshToken: refresh,
			AccessExpires: time.Now().Add(time.Hour).Unix(), RefreshExpires: time.Now().Add(24 * time.Hour).Unix(), AccountID: "4242"})
	})
	f := newWorkerFixture(t, issuer, false)
	proof := f.proof(refreshstore.RotateAction)
	req, body := f.rotateRequest(proof)
	w := f.post(req, body)
	if w.Code != http.StatusOK || !authproto.VerifyLeaseResponse(f.protocolPub, w.Code, w.Header(), w.Body.Bytes(), body,
		"https://broker.example"+RefreshRotatePath, authproto.RefreshRotateSignatureTag, time.Now().Unix()) {
		t.Fatalf("rotate failed or returned an invalid signature: HTTP %d: %s", w.Code, w.Body.String())
	}
	if bytes.Contains(w.Body.Bytes(), []byte(access)) || bytes.Contains(w.Body.Bytes(), []byte(refresh)) {
		t.Fatal("rotate response exposed replacement tokens")
	}
	proof = f.proof(refreshstore.RecoverAction)
	result, err := f.recovery(proof)
	if err != nil || result.AccessToken != access || result.RefreshToken != refresh || result.AccountID != "4242" {
		t.Fatalf("recovered replacement credentials failed to decrypt: result=%v err=%v", result, err)
	}
	if result.CommitReceipt == "" {
		t.Fatal("worker omitted random commit receipt")
	}
	for _, path := range []string{f.database, f.database + "-wal", f.database + "-shm"} {
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || bytes.Contains(raw, []byte(access)) || bytes.Contains(raw, []byte(refresh)) ||
			bytes.Contains(raw, []byte(workerFixtureToken)) {
			t.Fatalf("plaintext credentials persisted in database files: read error=%v", err)
		}
	}
}

func TestRefreshWorkerClassifiesFailuresWithoutRetry(t *testing.T) {
	tests := []struct {
		name  string
		issue func(context.Context, string) ([]byte, error)
		state refreshstore.State
	}{
		{"invalid token", func(context.Context, string) ([]byte, error) { return nil, ErrInvalidRefreshToken }, refreshstore.Rejected},
		{"connection failure", func(context.Context, string) ([]byte, error) {
			return nil, errors.New("socket failed for token " + workerFixtureToken)
		}, refreshstore.Uncertain},
		{"malformed success", func(context.Context, string) ([]byte, error) { return []byte(`{"access_token":`), nil }, refreshstore.Uncertain},
		{"oversized success", func(context.Context, string) ([]byte, error) {
			return bytes.Repeat([]byte{'x'}, refreshIssuerMaxBody+1), nil
		}, refreshstore.Uncertain},
		{"wrong account", func(context.Context, string) ([]byte, error) {
			return json.Marshal(refreshIssuerResponse{AccessToken: "ghu_access", RefreshToken: "ghr_refresh",
				AccessExpires: time.Now().Add(time.Hour).Unix(), RefreshExpires: time.Now().Add(2 * time.Hour).Unix(), AccountID: "4243"})
		}, refreshstore.Uncertain},
		{"inconsistent expiry", func(context.Context, string) ([]byte, error) {
			return json.Marshal(refreshIssuerResponse{AccessToken: "ghu_access", RefreshToken: "ghr_refresh",
				AccessExpires: time.Now().Add(3 * time.Hour).Unix(), RefreshExpires: time.Now().Add(2 * time.Hour).Unix(), AccountID: "4242"})
		}, refreshstore.Uncertain},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			f := newWorkerFixture(t, workerIssuerFunc(func(ctx context.Context, token string) ([]byte, error) {
				calls++
				return tt.issue(ctx, token)
			}), false)
			w := f.postRotate(f.proof(refreshstore.RotateAction))
			if w.Code != http.StatusOK || calls != 1 || !bytes.Contains(w.Body.Bytes(), []byte(`"state":"`+string(tt.state)+`"`)) {
				t.Fatalf("failure classification mismatch: status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
			}
			if bytes.Contains(w.Body.Bytes(), []byte(workerFixtureToken)) || strings.Contains(w.Body.String(), "socket failed") {
				t.Fatal("worker leaked credential material or issuer error")
			}
		})
	}
}

func TestRefreshWorkerTimeoutBeforeAndAfterIssuerProcessing(t *testing.T) {
	for _, afterProcessing := range []bool{false, true} {
		t.Run(map[bool]string{false: "before", true: "after"}[afterProcessing], func(t *testing.T) {
			calls := 0
			processed := false
			f := newWorkerFixture(t, workerIssuerFunc(func(ctx context.Context, _ string) ([]byte, error) {
				calls++
				if afterProcessing {
					processed = true // Model GitHub rotating before the response is lost.
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}), false)
			if afterProcessing {
				f.broker.refresh.worker.timeout = 10 * time.Millisecond
			} else {
				f.broker.refresh.worker.timeout = 0
			}
			w := f.postRotate(f.proof(refreshstore.RotateAction))
			wantCalls := 0
			if afterProcessing {
				wantCalls = 1
			}
			if w.Code != http.StatusOK || calls != wantCalls || processed != afterProcessing ||
				!bytes.Contains(w.Body.Bytes(), []byte(`"state":"uncertain"`)) {
				t.Fatalf("timeout was not terminal uncertainty: status=%d calls=%d processed=%t body=%s", w.Code, calls, processed, w.Body.String())
			}
		})
	}
}

func TestRefreshWorkerCommitFailureAndRestartNeverRedispatch(t *testing.T) {
	calls := 0
	issuer := workerIssuerFunc(func(context.Context, string) ([]byte, error) {
		calls++
		return json.Marshal(refreshIssuerResponse{AccessToken: "ghu_access", RefreshToken: "ghr_rotated",
			AccessExpires: time.Now().Add(time.Hour).Unix(), RefreshExpires: time.Now().Add(24 * time.Hour).Unix(), AccountID: "4242"})
	})
	f := newWorkerFixture(t, issuer, true)
	rotateProof := f.proof(refreshstore.RotateAction)
	req, body := f.rotateRequest(rotateProof)
	rotate, err := f.broker.refresh.rotateProof(req, body)
	if err != nil {
		t.Fatal(err)
	}
	w := f.post(req, body)
	if w.Code != http.StatusOK || calls != 1 || !bytes.Contains(w.Body.Bytes(), []byte(`"state":"uncertain"`)) {
		t.Fatalf("commit failure was not fenced as uncertain: HTTP %d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := refreshstore.OpenLocal(f.ctx, f.database, f.authority)
	if err != nil {
		t.Fatal(err)
	}
	f.store = reopened
	defer reopened.Close()
	worker, err := NewRefreshWorker(reopened, issuer, f.sender, "https://broker.example", f.fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.run(f.ctx, rotate, workerFixtureToken); err == nil || calls != 1 {
		t.Fatalf("restarted worker retried uncertain refresh: err=%v issuer calls=%d", err, calls)
	}
}

func TestRefreshWorkerConcurrentRequestsDispatchOnce(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	calls := 0
	var mu sync.Mutex
	issuer := workerIssuerFunc(func(ctx context.Context, _ string) ([]byte, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return json.Marshal(refreshIssuerResponse{AccessToken: "ghu_access", RefreshToken: "ghr_rotated",
			AccessExpires: time.Now().Add(time.Hour).Unix(), RefreshExpires: time.Now().Add(24 * time.Hour).Unix(), AccountID: "4242"})
	})
	f := newWorkerFixture(t, issuer, false)
	firstProof, secondProof := f.proof(refreshstore.RotateAction), f.proof(refreshstore.RotateAction)
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- f.postRotate(firstProof) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("fake issuer was not called")
	}
	second := make(chan *httptest.ResponseRecorder, 1)
	go func() { second <- f.postRotate(secondProof) }()
	time.Sleep(20 * time.Millisecond)
	close(release)
	w1, w2 := <-first, <-second
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 || (w1.Code != http.StatusOK && w2.Code != http.StatusOK) {
		t.Fatalf("concurrent requests caused duplicate dispatch: calls=%d statuses=%d,%d", calls, w1.Code, w2.Code)
	}
}

func TestRefreshWorkerIssuerValuesRedactSecrets(t *testing.T) {
	value := refreshIssuerResponse{AccessToken: "access-secret-fixture", RefreshToken: "refresh-secret-fixture"}
	rendered := fmt.Sprintf("%+v", value)
	if strings.Contains(rendered, value.AccessToken) || strings.Contains(rendered, value.RefreshToken) {
		t.Fatalf("refresh response formatting exposed credentials: %s", rendered)
	}
	var logOutput bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logOutput, nil))
	logger.Info("fake issuer result", "response", value)
	if strings.Contains(logOutput.String(), value.AccessToken) || strings.Contains(logOutput.String(), value.RefreshToken) {
		t.Fatalf("refresh response logging exposed credentials: %s", logOutput.String())
	}
}
