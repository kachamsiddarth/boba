package authflow

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
	"boba/internal/credentials"
)

func TestManifestTrustTransportAndLeaseBindings(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	root, rootKey, _ := ed25519.GenerateKey(rand.Reader)
	protocol, protocolKey, _ := ed25519.GenerateKey(rand.Reader)
	defer clear(rootKey)
	defer clear(protocolKey)
	signingKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	signer := testSigner{signingKey}
	signing, _ := authproto.NewPublicKey(&signingKey.PublicKey)
	sender, _ := recovery.GeneratePrivateKey()
	senderPublic, _ := sender.PublicKey()
	senderID, _ := recovery.SenderKeyID(senderPublic[:])
	server := httptest.NewUnstartedServer(nil)
	origin := "https://" + server.Listener.Addr().String()
	const app = "fixture-app"
	trust, err := DevelopmentReleaseTrust(origin, app, base64.RawURLEncoding.EncodeToString(protocol),
		base64.RawURLEncoding.EncodeToString(root), "1", now.Add(-time.Minute).Unix())
	if err != nil {
		t.Fatal(err)
	}
	manifest := recovery.Manifest{ClientID: app, Origin: origin, Protocol: recovery.ManifestProtocol,
		Version: "1", NotBefore: now.Add(-time.Minute).Unix(), ExpiresAt: now.Add(48 * time.Hour).Unix(),
		Keys: []recovery.SenderKey{{KeyID: senderID, PublicKey: base64.RawURLEncoding.EncodeToString(senderPublic[:]),
			NotBefore: now.Add(-time.Minute).Unix(), NotAfter: now.Add(48 * time.Hour).Unix()}}}
	body, err := manifest.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body)
	head := authproto.ManifestHead{ClientID: app, Origin: origin, RootEpoch: "1",
		RootKeyID: trust.ManifestRoot.RootKeyID, ManifestVersion: "1", ManifestDigest: base64.RawURLEncoding.EncodeToString(digest[:])}
	id := credentials.ProfileID{Service: "github", Registration: authproto.GitHubRegistration(app), Name: "default"}
	p := credentials.Profile{AccountID: "42", AccountLogin: "octocat", ConnectionID: authproto.Random(),
		Enrollment: &credentials.Enrollment{AppID: app, KeyID: signing.ID(), Active: true,
			EnrollmentGrant: authproto.EnrollmentGrant{Origin: origin, ProtocolKey: trust.ProtocolKey}},
		Trust: &credentials.ManifestTrustState{Profile: id, AccountID: "42", ProtocolKeyID: authproto.Ed25519KeyID(protocol),
			SigningKeyID: signing.ID(), Root: trust.ManifestRoot, Head: head, AcceptedAt: now.Unix()}}
	p.Trust.ConnectionID = p.ConnectionID
	var mode atomic.Value
	mode.Store("")
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case authproto.ManifestHeadPath:
			raw, _ := io.ReadAll(r.Body)
			var request authproto.ManifestHeadRequest
			if authproto.DecodeCanonicalProtocol(raw, &request) != nil {
				w.WriteHeader(400)
				return
			}
			nonce := authproto.Nonce{Value: request.RequestNonce, Issued: request.Issued, Expires: request.Expires}
			if !authproto.VerifyChallengeRequest(r, raw, origin+authproto.ManifestHeadPath, signing, nonce, time.Now()) {
				w.WriteHeader(403)
				return
			}
			response := authproto.ManifestHeadResponse{ManifestHead: head, IssuedAt: time.Now().Unix(),
				Protocol: authproto.ManifestHeadProtocol, RequestNonce: request.RequestNonce}
			if mode.Load() == "rollback" {
				response.ManifestVersion = "2"
			}
			if mode.Load() == "fork" {
				response.ManifestDigest = authproto.Random()
			}
			data, _ := authproto.CanonicalProtocolJSON(response)
			headers, _ := authproto.SignLeaseResponse(protocolKey, data, raw, origin+authproto.ManifestHeadPath,
				authproto.ManifestHeadSignatureTag, time.Now().Unix())
			if mode.Load() == "bad-protocol" {
				headers.Set("Signature", "invalid")
			}
			for k, v := range headers {
				w.Header()[k] = v
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(data)
		case authproto.ManifestVersionPath + "1":
			if mode.Load() == "redirect" {
				http.Redirect(w, r, origin+"/other", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(authproto.ManifestRootKeyIDHeader, head.RootKeyID)
			sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(rootKey, body))
			if mode.Load() == "bad-root" {
				sig = base64.RawURLEncoding.EncodeToString(make([]byte, 64))
			}
			w.Header().Set(authproto.ManifestSignatureHeader, sig)
			if mode.Load() == "duplicate" {
				w.Header().Add(authproto.ManifestSignatureHeader, sig)
			}
			if mode.Load() == "content-type" {
				w.Header().Set("Content-Type", "text/plain")
			}
			if mode.Load() == "oversize" {
				_, _ = io.WriteString(w, strings.Repeat("x", authproto.ManifestMaxBytes+1))
				return
			}
			_, _ = w.Write(body)
		default:
			w.WriteHeader(404)
		}
	})
	server.StartTLS()
	defer server.Close()
	client, _ := NewClient(origin, server.Client().Transport)
	client, err = client.WithReleaseTrust(trust)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.checkState(p, id); err != nil {
		t.Fatal("fixture state", err)
	}
	if _, err := client.manifestVersion(ctx, trust.ManifestRoot, head, manifestConnection(p), now); err != nil {
		t.Fatal("fixture manifest", err)
	}
	got, verified, err := client.fetchManifest(ctx, p, signer)
	if err != nil || got != head || !hasActiveSender(verified, now.Unix()) {
		t.Fatal("valid manifest rejected", err)
	}
	for _, bad := range []string{"bad-root", "duplicate", "redirect", "content-type", "oversize", "bad-protocol", "fork", "rollback"} {
		t.Run(bad, func(t *testing.T) {
			mode.Store(bad)
			if bad == "rollback" {
				copy := p
				trustCopy := *p.Trust
				trustCopy.Head.ManifestVersion = "3"
				copy.Trust = &trustCopy
				if _, _, err := client.fetchManifest(ctx, copy, signer); !errors.Is(err, ErrManifestTrust) {
					t.Fatal(err)
				}
			} else if _, _, err := client.fetchManifest(ctx, p, signer); !errors.Is(err, ErrManifestTrust) {
				t.Fatal(err)
			}
		})
	}
	mode.Store("")
	wrong := *p.Trust
	wrong.Root.RootPublicKey = base64.RawURLEncoding.EncodeToString(protocol)
	wrong.Root.RootKeyID = authproto.Ed25519KeyID(protocol)
	wrong.Head.RootKeyID = wrong.Root.RootKeyID
	copy := p
	copy.Trust = &wrong
	if client.checkState(copy, id) == nil {
		t.Fatal("root substitution accepted")
	}
	otherOrigin, _ := NewClient("https://other.example", nil)
	if _, err := otherOrigin.WithReleaseTrust(trust); err == nil {
		t.Fatal("origin substitution accepted")
	}
	view := ManifestView{client: client, trust: *p.Trust, manifest: verified}
	recipient, _ := recovery.GeneratePrivateKey()
	recipientPublic, _ := recipient.PublicKey()
	recipientID, _ := recovery.SenderKeyID(recipientPublic[:])
	op := authproto.Random()
	tuple := authproto.LeaseTuple{AccountID: p.AccountID, ClientID: app, ConnectionID: p.ConnectionID,
		ExpectedGeneration: "0", OperationID: op, Origin: origin, RecipientKeyID: recipientID, SigningKeyID: signing.ID(),
		SenderKeyID: senderID, ManifestRootEpoch: "1", ManifestRootKeyID: head.RootKeyID,
		ManifestVersion: "1", ManifestDigest: head.ManifestDigest}
	lease := authproto.NewRefreshLeaseV2(tuple, time.Now().Unix())
	raw, _ := lease.Canonical()
	request := []byte(`{"test":"request"}`)
	headers, _ := authproto.SignLeaseResponse(protocolKey, raw, request, origin+"/v1/github/refresh/lease", authproto.LeaseV2SignatureTag, time.Now().Unix())
	pin, err := client.VerifyLeasePin(view, raw, request, headers, 200, op, 0, recipientPublic)
	if err != nil || !pin.Valid(true) || pin.SenderKeyID != senderID {
		t.Fatal("valid lease rejected", err)
	}
	for _, test := range []struct {
		op      string
		gen     uint64
		key     [32]byte
		request []byte
	}{
		{authproto.Random(), 0, recipientPublic, request}, {op, 1, recipientPublic, request},
		{op, 0, [32]byte{}, request}, {op, 0, recipientPublic, bytes.Repeat([]byte("x"), len(request))},
	} {
		if _, err := client.VerifyLeasePin(view, raw, test.request, headers, 200, test.op, test.gen, test.key); err == nil {
			t.Fatal("substituted lease accepted")
		}
	}
	revoked := view
	revoked.manifest.Keys = append([]recovery.SenderKey(nil), view.manifest.Keys...)
	revoked.manifest.Keys[0].Revoked = true
	if _, err := client.VerifyLeasePin(revoked, raw, request, headers, 200, op, 0, recipientPublic); err == nil {
		t.Fatal("revoked sender accepted")
	}
}
