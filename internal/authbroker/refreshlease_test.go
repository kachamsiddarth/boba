package authbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

type leaseTestSigner struct{ key *ecdsa.PrivateKey }

func (s leaseTestSigner) PublicKey(context.Context) (*ecdsa.PublicKey, error) {
	return &s.key.PublicKey, nil
}
func (s leaseTestSigner) SignDigest(_ context.Context, data []byte) ([]byte, error) {
	return ecdsa.SignASN1(rand.Reader, s.key, data)
}

func TestRefreshCanonicalFixtures(t *testing.T) {
	scope := RefreshScope{ClientID: "app", ConnectionID: "conn", ExpectedGeneration: "0", OperationID: "op", SigningKeyID: "key"}
	challenge := RefreshChallengeScope{RefreshScope: scope, AccountID: "42", Origin: "https://broker.example",
		Action: refreshstore.RecoverAction, ClientNonce: "client"}
	action := RefreshTerminalInput{RefreshRequestScope: RefreshRequestScope{RefreshScope: scope, Nonce: "server"}, LeaseID: "l", LeaseDigest: "d"}
	bound := action.bound(refreshstore.Connection{AccountID: "42", Origin: "https://broker.example"})
	for _, fixture := range []struct {
		value any
		want  string
	}{
		{RefreshChallengeInput{RefreshChallengeScope: challenge, Issued: 100, Expires: 160},
			`{"account_id":"42","action":"recover","client_id":"app","client_nonce":"client","connection_id":"conn","expected_generation":"0","expires":160,"issued":100,"operation_id":"op","origin":"https://broker.example","signing_key_id":"key"}`},
		{RefreshChallengeResponse{RefreshChallengeScope: challenge, Nonce: authproto.Nonce{Value: "server", Issued: 101, Expires: 161}},
			`{"account_id":"42","action":"recover","client_id":"app","client_nonce":"client","connection_id":"conn","expected_generation":"0","expires":161,"issued":101,"nonce":"server","operation_id":"op","origin":"https://broker.example","signing_key_id":"key"}`},
		{action, `{"client_id":"app","connection_id":"conn","expected_generation":"0","lease_digest":"d","lease_id":"l","nonce":"server","operation_id":"op","signing_key_id":"key"}`},
		{RefreshAckInput{RefreshTerminalInput: action, Receipt: "receipt"},
			`{"client_id":"app","connection_id":"conn","expected_generation":"0","lease_digest":"d","lease_id":"l","nonce":"server","operation_id":"op","receipt":"receipt","signing_key_id":"key"}`},
		{RefreshRotateInput{RefreshTerminalInput: action, RecipientPublicKey: "recipient", SenderKeyID: "sender", RefreshToken: "token"},
			`{"client_id":"app","connection_id":"conn","expected_generation":"0","lease_digest":"d","lease_id":"l","nonce":"server","operation_id":"op","recipient_public_key":"recipient","refresh_token":"token","sender_key_id":"sender","signing_key_id":"key"}`},
		{RefreshRecoveryResponse{RefreshOperationStatus: RefreshOperationStatus{RefreshBoundResponse: bound, State: refreshstore.Open}},
			`{"account_id":"42","client_id":"app","connection_id":"conn","dispatch_until":null,"expected_generation":"0","lease_digest":"d","lease_id":"l","operation_id":"op","origin":"https://broker.example","result":null,"signing_key_id":"key","state":"open"}`},
		{RefreshAckResponse{RefreshBoundResponse: bound, State: refreshstore.Acknowledged},
			`{"account_id":"42","client_id":"app","connection_id":"conn","expected_generation":"0","lease_digest":"d","lease_id":"l","operation_id":"op","origin":"https://broker.example","signing_key_id":"key","state":"acknowledged"}`},
	} {
		got, err := authproto.CanonicalProtocolJSON(fixture.value)
		if err != nil || string(got) != fixture.want {
			t.Errorf("%T: unexpected canonical JSON %s (%v)", fixture.value, got, err)
		}
	}
}

func TestSignedRefreshLeaseAndTerminalDisposition(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Unix()
	origin := "https://broker.example"
	db, authority := filepath.Join(t.TempDir(), "store.db"), filepath.Join(t.TempDir(), "authority.db")
	store, err := refreshstore.CreateLocal(ctx, db, authority)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	client, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientPublic, err := authproto.NewPublicKey(&client.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	// Lease v1 remains parseable but cannot dispatch. The lifecycle assertions
	// below need a manifest-authorized v2 lease with an independently pinned
	// sender identity.
	senderKey, err := recovery.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	senderPublic, err := senderKey.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	senderID, err := recovery.SenderKeyID(senderPublic[:])
	if err != nil {
		t.Fatal(err)
	}
	rootPublic, rootPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(rootPrivate)
	manifestNow := time.Now()
	manifest := recovery.Manifest{ClientID: "test-app", ExpiresAt: manifestNow.Add(48 * time.Hour).Unix(),
		Keys: []recovery.SenderKey{{KeyID: senderID, NotAfter: manifestNow.Add(48 * time.Hour).Unix(),
			NotBefore: manifestNow.Add(-time.Minute).Unix(), PublicKey: base64.RawURLEncoding.EncodeToString(senderPublic[:])}},
		NotBefore: manifestNow.Add(-time.Minute).Unix(), Origin: origin, Protocol: recovery.ManifestProtocol, Version: "1"}
	manifestBody, err := manifest.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	manifestDigest := sha256.Sum256(manifestBody)
	rootID := authproto.Ed25519KeyID(rootPublic)
	if err := store.InstallManifest(ctx, refreshstore.ManifestSnapshot{Origin: origin, ClientID: "test-app", RootKeyID: rootID,
		RootEpoch: 1, Version: 1, Digest: refreshstore.Digest(manifestDigest), RootPublicKey: append([]byte(nil), rootPublic...),
		Body: manifestBody, Signature: ed25519.Sign(rootPrivate, manifestBody)}); err != nil {
		t.Fatalf("install manifest-authorized sender: %v", err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fingerprintKey := sha256.Sum256([]byte("fixture HMAC key"))
	service, err := NewRefreshLeases(store, origin, private, fingerprintKey)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := NewGitHub(origin, "test-app", "fixture-secret-only-in-test", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.EnableRefreshHTTP(store, private, fingerprintKey); err != nil {
		t.Fatal(err)
	}
	runHTTP := func(r *http.Request, data []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(r.Method, r.URL.RequestURI(), bytes.NewReader(data))
		req.Host, req.TLS = r.URL.Host, &tls.ConnectionState{}
		req.Header = r.Header.Clone()
		w := httptest.NewRecorder()
		broker.ServeHTTP(w, req)
		return w
	}
	id := refreshstore.ConnectionID{ClientID: "test-app", ID: authproto.Random()}
	enrollment, operation := authproto.Random(), authproto.Random()
	receipt := sha256.Sum256([]byte("receipt"))
	refreshToken := "ghr_fixture_only"
	fingerprintMAC := hmac.New(sha256.New, fingerprintKey[:])
	_, _ = fingerprintMAC.Write([]byte("boba-github-refresh-fingerprint-v1\x00" + id.ClientID + "\x00" + refreshToken))
	var fingerprint refreshstore.Digest
	copy(fingerprint[:], fingerprintMAC.Sum(nil))
	if err := store.Register(ctx, refreshstore.Registration{ConnectionID: id, Origin: origin, AccountID: "42",
		EnrollmentID: enrollment, Key: clientPublic, Receipt: receipt, Fingerprint: fingerprint, RefreshExpires: now + 3600}); err != nil {
		t.Fatal(err)
	}
	challenge := func(action refreshstore.Action, op string) refreshstore.Proof {
		t.Helper()
		scope := refreshstore.Scope{ConnectionID: id, OperationID: op, KeyID: clientPublic.ID(), Action: action}
		c, err := store.IssueChallenge(ctx, refreshstore.ChallengeRequest{Scope: scope, ClientNonce: authproto.Random(), Created: now, Expires: now + 60})
		if err != nil {
			t.Fatal(err)
		}
		return refreshstore.Proof{Scope: scope, Nonce: c.Nonce}
	}
	if err := store.Activate(ctx, challenge(refreshstore.ActivateAction, enrollment), receipt); err != nil {
		t.Fatal(err)
	}
	requestScope := func(proof refreshstore.Proof) RefreshRequestScope {
		return RefreshRequestScope{RefreshScope: RefreshScope{ClientID: id.ClientID, ConnectionID: id.ID, OperationID: operation,
			ExpectedGeneration: "0", SigningKeyID: clientPublic.ID()}, Nonce: proof.Nonce.Value}
	}
	signed := func(path string, proof refreshstore.Proof, in any) (*http.Request, []byte) {
		t.Helper()
		data, err := authproto.CanonicalProtocolJSON(in)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := authproto.Sign(req, data, leaseTestSigner{client}, clientPublic, proof.Nonce); err != nil {
			t.Fatal(err)
		}
		return req, data
	}
	issue := challenge(refreshstore.LeaseAction, operation)
	recipient := base64.RawURLEncoding.EncodeToString(append([]byte{9}, make([]byte, 31)...))
	req, body := signed(RefreshLeasePath, issue, RefreshLeaseInput{RefreshRequestScope: requestScope(issue),
		AccountID: "42", RecipientPublicKey: recipient, LeaseProtocol: authproto.LeaseProtocolV2,
		SenderKeyID: senderID, ManifestRootEpoch: "1", ManifestRootKeyID: rootID, ManifestVersion: "1",
		ManifestDigest: base64.RawURLEncoding.EncodeToString(manifestDigest[:])})
	unsigned := req.Clone(ctx)
	unsigned.Header.Del("Signature")
	if w := runHTTP(unsigned, body); w.Code != http.StatusForbidden || w.Header().Get("Signature") != "" {
		t.Fatalf("unsigned lease request returned HTTP %d", w.Code)
	}
	if w := runHTTP(req, append([]byte(" "), body...)); w.Code != http.StatusBadRequest {
		t.Fatalf("noncanonical lease request returned HTTP %d", w.Code)
	}
	httpLease := runHTTP(req, body)
	if !authproto.VerifyLeaseResponse(public, httpLease.Code, httpLease.Header(), httpLease.Body.Bytes(), body, origin+RefreshLeasePath, authproto.LeaseV2SignatureTag, time.Now().Unix()) {
		t.Fatalf("invalid signed lease: HTTP %d", httpLease.Code)
	}
	lease, err := authproto.ParseRefreshLease(httpLease.Body.Bytes())
	if err != nil || lease.OperationID != operation || lease.AccountID != "42" || lease.SigningKeyID != clientPublic.ID() {
		t.Fatalf("lease identity mismatch: %v", err)
	}
	digest, err := lease.Digest()
	if err != nil {
		t.Fatal(err)
	}
	rotateProof := challenge(refreshstore.RotateAction, operation)
	rotate := RefreshRotateInput{RefreshTerminalInput: RefreshTerminalInput{RefreshRequestScope: requestScope(rotateProof),
		LeaseID: lease.LeaseID, LeaseDigest: base64.RawURLEncoding.EncodeToString(digest[:])},
		RecipientPublicKey: recipient, LeaseProtocol: lease.Protocol, SenderKeyID: senderID,
		ManifestRootEpoch: lease.ManifestRootEpoch, ManifestRootKeyID: lease.ManifestRootKeyID,
		ManifestVersion: lease.ManifestVersion, ManifestDigest: lease.ManifestDigest, RefreshToken: "ghr_fixture_only"}
	rotateReq, rotateBody := signed(RefreshRotatePath, rotateProof, rotate)
	if w := runHTTP(rotateReq, rotateBody); w.Code != http.StatusServiceUnavailable || w.Header().Get("Signature") != "" {
		t.Fatalf("disabled dispatch did not fail closed: HTTP %d", w.Code)
	}
	if _, err := store.Challenge(ctx, rotateProof.Scope, rotateProof.Nonce.Value); err != nil {
		t.Fatalf("disabled dispatch consumed its nonce: %v", err)
	}
	alteredDigest := digest
	alteredDigest[0] ^= 1
	rotate.LeaseDigest = base64.RawURLEncoding.EncodeToString(alteredDigest[:])
	alteredBody, err := json.Marshal(rotate)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := service.Claim(rotateReq, alteredBody); err == nil || result.Permit != nil {
		t.Fatal("signature allowed rotate lease substitution")
	}
	closeProof := challenge(refreshstore.TerminalAction, operation)
	in := RefreshTerminalInput{RefreshRequestScope: requestScope(closeProof), LeaseID: lease.LeaseID,
		LeaseDigest: base64.RawURLEncoding.EncodeToString(digest[:])}
	req, body = signed(RefreshTerminalPath, closeProof, in)
	httpTerminal := runHTTP(req, body)
	res := SignedRefreshResponse{Header: httpTerminal.Header(), Body: httpTerminal.Body.Bytes()}
	if !authproto.VerifyLeaseResponse(public, httpTerminal.Code, res.Header, res.Body, body, origin+RefreshTerminalPath, authproto.TerminalSignatureTag, time.Now().Unix()) {
		t.Fatalf("invalid signed terminal disposition: HTTP %d", httpTerminal.Code)
	}
	var disposition authproto.TerminalDisposition
	if err := authproto.Decode(res.Body, &disposition); err != nil || disposition.Reason != authproto.UnusedClosed || disposition.Lease != lease {
		t.Fatalf("wrong signed disposition: %v", err)
	}
	if replay, err := service.Terminal(req, body); !errors.Is(err, refreshstore.ErrReplay) || len(replay.Body) != 0 {
		t.Fatalf("signed a second disposition for a consumed nonce: %v", err)
	}
	if w := runHTTP(req, body); w.Code != http.StatusConflict || w.Header().Get("Signature") != "" {
		t.Fatalf("replayed disposition was signed: HTTP %d", w.Code)
	}
	if result, err := service.Claim(rotateReq, rotateBody); !errors.Is(err, refreshstore.ErrConflict) || result.Permit != nil {
		t.Fatalf("signed rotate acquired a closed lease: %v", err)
	}
	fresh := challenge(refreshstore.TerminalAction, operation)
	in.RefreshRequestScope = requestScope(fresh)
	req2, body2 := signed(RefreshTerminalPath, fresh, in)
	if authproto.VerifyLeaseResponse(public, http.StatusOK, res.Header, res.Body, body2, origin+RefreshTerminalPath, authproto.TerminalSignatureTag, time.Now().Unix()) ||
		authproto.VerifyLeaseResponse(public, http.StatusOK, res.Header, res.Body, body, origin+RefreshLeasePath, authproto.TerminalSignatureTag, time.Now().Unix()) {
		t.Fatal("signed disposition was accepted for a different request")
	}

	operation = authproto.Random()
	httpChallenge := func(action refreshstore.Action, clientNonce string) (refreshstore.Proof, int) {
		t.Helper()
		scope := requestScope(refreshstore.Proof{}).RefreshScope
		n := authproto.Nonce{Value: clientNonce, Issued: now, Expires: now + 60}
		r, body := signed(RefreshChallengePath, refreshstore.Proof{Nonce: n}, RefreshChallengeInput{
			RefreshChallengeScope: RefreshChallengeScope{RefreshScope: scope, AccountID: "42", Origin: origin, Action: action, ClientNonce: clientNonce},
			Issued:                n.Issued, Expires: n.Expires})
		w := runHTTP(r, body)
		if w.Code != http.StatusOK {
			return refreshstore.Proof{}, w.Code
		}
		var response RefreshChallengeResponse
		if !authproto.VerifyLeaseResponse(public, w.Code, w.Header(), w.Body.Bytes(), body, origin+RefreshChallengePath,
			authproto.RefreshChallengeSignatureTag, time.Now().Unix()) ||
			json.Unmarshal(w.Body.Bytes(), &response) != nil || response.ClientNonce != clientNonce || response.Action != action ||
			response.RefreshScope != scope || response.AccountID != "42" || response.Origin != origin {
			t.Fatal("incorrect challenge binding")
		}
		return refreshstore.Proof{Scope: refreshstore.Scope{ConnectionID: id, OperationID: operation, KeyID: clientPublic.ID(), Action: action},
			Nonce: response.Nonce}, w.Code
	}
	freshChallenge := func(action refreshstore.Action) refreshstore.Proof {
		t.Helper()
		p, status := httpChallenge(action, authproto.Random())
		if status != http.StatusOK {
			t.Fatalf("challenge for %s returned HTTP %d", action, status)
		}
		return p
	}
	issue = freshChallenge(refreshstore.LeaseAction)
	req, body = signed(RefreshLeasePath, issue, RefreshLeaseInput{RefreshRequestScope: requestScope(issue),
		AccountID: "42", RecipientPublicKey: recipient, LeaseProtocol: authproto.LeaseProtocolV2,
		SenderKeyID: senderID, ManifestRootEpoch: "1", ManifestRootKeyID: rootID, ManifestVersion: "1",
		ManifestDigest: base64.RawURLEncoding.EncodeToString(manifestDigest[:])})
	leased := runHTTP(req, body)
	lease, err = authproto.ParseRefreshLease(leased.Body.Bytes())
	if leased.Code != http.StatusOK || err != nil {
		t.Fatalf("lease issued through HTTP challenge: HTTP %d, %v", leased.Code, err)
	}
	digest, err = lease.Digest()
	if err != nil {
		t.Fatal(err)
	}
	input := func(p refreshstore.Proof) RefreshTerminalInput {
		return RefreshTerminalInput{RefreshRequestScope: requestScope(p), LeaseID: lease.LeaseID,
			LeaseDigest: base64.RawURLEncoding.EncodeToString(digest[:])}
	}
	replayClientNonce := authproto.Random()
	open, status := httpChallenge(refreshstore.RecoverAction, replayClientNonce)
	if status != http.StatusOK {
		t.Fatalf("open recovery challenge: HTTP %d", status)
	}
	if _, status := httpChallenge(refreshstore.AckAction, replayClientNonce); status != http.StatusConflict {
		t.Fatalf("cross-action client nonce replay returned HTTP %d", status)
	}
	for _, alteredScope := range []RefreshScope{
		{ClientID: id.ClientID, ConnectionID: id.ID, OperationID: operation, SigningKeyID: clientPublic.ID(), ExpectedGeneration: "1"},
		{ClientID: id.ClientID, ConnectionID: authproto.Random(), OperationID: operation, SigningKeyID: clientPublic.ID(), ExpectedGeneration: "0"},
	} {
		n := authproto.Nonce{Value: authproto.Random(), Issued: now, Expires: now + 60}
		r, body := signed(RefreshChallengePath, refreshstore.Proof{Nonce: n}, RefreshChallengeInput{
			RefreshChallengeScope: RefreshChallengeScope{RefreshScope: alteredScope, AccountID: "42", Origin: origin,
				Action: refreshstore.RecoverAction, ClientNonce: n.Value}, Issued: n.Issued, Expires: n.Expires})
		if w := runHTTP(r, body); w.Code != http.StatusConflict || w.Header().Get("Signature") != "" {
			t.Fatalf("challenge bound to wrong connection or generation returned HTTP %d", w.Code)
		}
	}
	receiptValue := authproto.Random()
	req, body = signed(RefreshAckPath, open, RefreshAckInput{RefreshTerminalInput: input(open), Receipt: receiptValue})
	if w := runHTTP(req, body); w.Code != http.StatusConflict || w.Header().Get("Signature") != "" {
		t.Fatalf("cross-action server nonce returned HTTP %d", w.Code)
	}
	wrong := input(open)
	wrong.LeaseDigest = authproto.Random()
	req, body = signed(RefreshRecoverPath, open, wrong)
	if w := runHTTP(req, body); w.Code != http.StatusConflict || w.Header().Get("Signature") != "" {
		t.Fatalf("recovery with wrong lease digest returned HTTP %d", w.Code)
	}
	req, body = signed(RefreshRecoverPath, open, input(open))
	w := runHTTP(req, body)
	if !authproto.VerifyLeaseResponse(public, w.Code, w.Header(), w.Body.Bytes(), body, origin+RefreshRecoverPath,
		authproto.RefreshRecoverSignatureTag, time.Now().Unix()) ||
		!strings.Contains(w.Body.String(), `"dispatch_until":null`) || !strings.Contains(w.Body.String(), `"result":null`) {
		t.Fatalf("open status returned the wrong wire response: HTTP %d", w.Code)
	}
	early := freshChallenge(refreshstore.AckAction)
	req, body = signed(RefreshAckPath, early, RefreshAckInput{RefreshTerminalInput: input(early), Receipt: receiptValue})
	if w := runHTTP(req, body); w.Code != http.StatusConflict || w.Header().Get("Signature") != "" {
		t.Fatalf("ACK before commit returned HTTP %d", w.Code)
	}

	// Only the fixture calls the private store operations, using synthetic
	// sealed bytes. The HTTP route remains incapable of claiming dispatch.
	dispatch := freshChallenge(refreshstore.RotateAction)
	rotate = RefreshRotateInput{RefreshTerminalInput: input(dispatch), RecipientPublicKey: recipient,
		LeaseProtocol: lease.Protocol, SenderKeyID: senderID, ManifestRootEpoch: lease.ManifestRootEpoch,
		ManifestRootKeyID: lease.ManifestRootKeyID, ManifestVersion: lease.ManifestVersion,
		ManifestDigest: lease.ManifestDigest, RefreshToken: refreshToken}
	rotateReq, rotateBody = signed(RefreshRotatePath, dispatch, rotate)
	wrongRotate := rotate
	wrongRotate.LeaseID = authproto.Random()
	req, body = signed(RefreshRotatePath, dispatch, wrongRotate)
	if w := runHTTP(req, body); w.Code != http.StatusConflict {
		t.Fatalf("rotate with wrong lease returned HTTP %d", w.Code)
	}
	if w := runHTTP(rotateReq, rotateBody); w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), rotate.RefreshToken) {
		t.Fatalf("disabled rotate did not fail safely: HTTP %d", w.Code)
	}
	claim, err := service.Claim(rotateReq, rotateBody)
	if err != nil || claim.Permit == nil {
		t.Fatalf("disabled rotate consumed the nonce or permit: %v", err)
	}
	if err := store.Dispatch(ctx, *claim.Permit, func(context.Context) {}); err != nil {
		t.Fatal(err)
	}
	expiry, err := store.PrepareSeal(ctx, *claim.Permit)
	if err != nil {
		t.Fatal(err)
	}
	sealed := refreshstore.SealedResult{Fingerprint: sha256.Sum256([]byte("replacement")), Receipt: sha256.Sum256([]byte(receiptValue)),
		RefreshExpires: now + 7200, RecoveryExpires: expiry, EncapsulatedKey: [32]byte{1}, Ciphertext: bytes.Repeat([]byte{42}, 4096)}
	if err := store.Commit(ctx, *claim.Permit, sealed); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = refreshstore.OpenLocal(ctx, db, authority)
	if err != nil {
		t.Fatal(err)
	}
	broker, err = NewGitHub(origin, "test-app", "fixture-secret-only-in-test", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.EnableRefreshHTTP(store, private, fingerprintKey); err != nil {
		t.Fatal(err)
	}
	recoverProof, ack := freshChallenge(refreshstore.RecoverAction), freshChallenge(refreshstore.AckAction)
	wrong = input(ack)
	wrong.LeaseID = authproto.Random()
	req, body = signed(RefreshAckPath, ack, RefreshAckInput{RefreshTerminalInput: wrong, Receipt: receiptValue})
	if w := runHTTP(req, body); w.Code != http.StatusConflict {
		t.Fatalf("ACK rejected wrong lease as HTTP %d", w.Code)
	}
	ackHTTP := func(p refreshstore.Proof) {
		t.Helper()
		req, body := signed(RefreshAckPath, p, RefreshAckInput{RefreshTerminalInput: input(p), Receipt: receiptValue})
		w := runHTTP(req, body)
		if !authproto.VerifyLeaseResponse(public, w.Code, w.Header(), w.Body.Bytes(), body, origin+RefreshAckPath,
			authproto.RefreshAckSignatureTag, time.Now().Unix()) || !strings.Contains(w.Body.String(), `"state":"acknowledged"`) ||
			strings.Contains(w.Body.String(), receiptValue) {
			t.Fatalf("bad ACK response: HTTP %d", w.Code)
		}
	}
	req, body = signed(RefreshRecoverPath, recoverProof, input(recoverProof))
	concurrent := make(chan *httptest.ResponseRecorder, 1)
	go func() { concurrent <- runHTTP(req, body) }()
	ackHTTP(ack)
	w = <-concurrent
	var result RefreshRecoveryResponse
	if !authproto.VerifyLeaseResponse(public, w.Code, w.Header(), w.Body.Bytes(), body, origin+RefreshRecoverPath,
		authproto.RefreshRecoverSignatureTag, time.Now().Unix()) || w.Body.Len() <= authproto.MaxJSON ||
		json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Result == nil || result.Result.Ciphertext != base64.RawURLEncoding.EncodeToString(sealed.Ciphertext) {
		t.Fatalf("recovery after restart and concurrent ACK failed: HTTP %d", w.Code)
	}
	aad, err := recovery.ParseContext(result.Result.Context)
	if err != nil || aad.RecoveryExpires != expiry || aad.SenderKeyID != rotate.SenderKeyID {
		t.Fatalf("recovery changed authenticated expiry or sender identity: %v", err)
	}
	ackHTTP(freshChallenge(refreshstore.AckAction))
	if strings.Contains(fmt.Sprintf("%+v", rotate), rotate.RefreshToken) ||
		strings.Contains(fmt.Sprintf("%+v", RefreshAckInput{Receipt: receiptValue}), receiptValue) {
		t.Fatal("request formatting exposed a secret")
	}
	fresh = freshChallenge(refreshstore.TerminalAction)
	req2, body2 = signed(RefreshTerminalPath, fresh, input(fresh))
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if w := runHTTP(req2, body2); w.Code != http.StatusServiceUnavailable || w.Header().Get("Signature") != "" {
		t.Fatal("unavailable store produced cleanup authorization")
	}
}
