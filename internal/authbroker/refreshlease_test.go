package authbroker

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
)

type leaseTestSigner struct{ key *ecdsa.PrivateKey }

func (s leaseTestSigner) PublicKey(context.Context) (*ecdsa.PublicKey, error) {
	return &s.key.PublicKey, nil
}
func (s leaseTestSigner) SignDigest(_ context.Context, data []byte) ([]byte, error) {
	return ecdsa.SignASN1(rand.Reader, s.key, data)
}

func TestSignedRefreshLeaseAndTerminalDisposition(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Unix()
	origin := "https://broker.example"
	store, err := refreshstore.CreateLocal(ctx, filepath.Join(t.TempDir(), "store.db"), filepath.Join(t.TempDir(), "authority.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	client, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientPublic, err := authproto.NewPublicKey(&client.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewRefreshLeases(store, origin, private)
	if err != nil {
		t.Fatal(err)
	}
	id := refreshstore.ConnectionID{ClientID: "test-app", ID: authproto.Random()}
	enrollment, operation := authproto.Random(), authproto.Random()
	receipt, fingerprint := sha256.Sum256([]byte("receipt")), sha256.Sum256([]byte("fake token fingerprint"))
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
		return RefreshRequestScope{ClientID: id.ClientID, ConnectionID: id.ID, OperationID: operation,
			ExpectedGeneration: "0", SigningKeyID: clientPublic.ID(), Nonce: proof.Nonce.Value}
	}
	signed := func(path string, proof refreshstore.Proof, in any) (*http.Request, []byte) {
		t.Helper()
		data, err := json.Marshal(in)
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
		AccountID: "42", RecipientPublicKey: recipient})
	res, err := service.Issue(req, body)
	if err != nil || !authproto.VerifyLeaseResponse(public, http.StatusOK, res.Header, res.Body, body, origin+RefreshLeasePath, authproto.LeaseSignatureTag, time.Now().Unix()) {
		t.Fatalf("invalid signed lease: %v", err)
	}
	lease, err := authproto.ParseRefreshLease(res.Body)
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
		RecipientPublicKey: recipient, SenderKeyID: authproto.Random()}
	rotateReq, rotateBody := signed(RefreshRotatePath, rotateProof, rotate)
	alteredDigest := digest
	alteredDigest[0] ^= 1
	rotate.LeaseDigest = base64.RawURLEncoding.EncodeToString(alteredDigest[:])
	alteredBody, err := json.Marshal(rotate)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := service.Claim(rotateReq, alteredBody, fingerprint); err == nil || result.Permit != nil {
		t.Fatal("signature allowed rotate lease substitution")
	}
	closeProof := challenge(refreshstore.TerminalAction, operation)
	in := RefreshTerminalInput{RefreshRequestScope: requestScope(closeProof), LeaseID: lease.LeaseID,
		LeaseDigest: base64.RawURLEncoding.EncodeToString(digest[:])}
	req, body = signed(RefreshTerminalPath, closeProof, in)
	res, err = service.Terminal(req, body)
	if err != nil || !authproto.VerifyLeaseResponse(public, http.StatusOK, res.Header, res.Body, body, origin+RefreshTerminalPath, authproto.TerminalSignatureTag, time.Now().Unix()) {
		t.Fatalf("invalid signed terminal disposition: %v", err)
	}
	var disposition authproto.TerminalDisposition
	if err := authproto.Decode(res.Body, &disposition); err != nil || disposition.Reason != authproto.UnusedClosed || disposition.Lease != lease {
		t.Fatalf("wrong signed disposition: %v", err)
	}
	if replay, err := service.Terminal(req, body); !errors.Is(err, refreshstore.ErrReplay) || len(replay.Body) != 0 {
		t.Fatalf("signed a second disposition for a consumed nonce: %v", err)
	}
	if result, err := service.Claim(rotateReq, rotateBody, fingerprint); !errors.Is(err, refreshstore.ErrConflict) || result.Permit != nil {
		t.Fatalf("signed rotate acquired a closed lease: %v", err)
	}
	fresh := challenge(refreshstore.TerminalAction, operation)
	in.RefreshRequestScope = requestScope(fresh)
	req2, body2 := signed(RefreshTerminalPath, fresh, in)
	if authproto.VerifyLeaseResponse(public, http.StatusOK, res.Header, res.Body, body2, origin+RefreshTerminalPath, authproto.TerminalSignatureTag, time.Now().Unix()) ||
		authproto.VerifyLeaseResponse(public, http.StatusOK, res.Header, res.Body, body, origin+RefreshLeasePath, authproto.TerminalSignatureTag, time.Now().Unix()) {
		t.Fatal("signed disposition was accepted for a different request")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if unavailable, err := service.Terminal(req2, body2); err == nil || len(unavailable.Body) != 0 || len(unavailable.Header) != 0 {
		t.Fatal("unavailable store produced cleanup authorization")
	}
}
