package authproto

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestEnrollmentManifestTrustIsSeparateAndValidated(t *testing.T) {
	rootSeed := sha256.Sum256([]byte("manifest-root-test"))
	protocolSeed := sha256.Sum256([]byte("protocol-key-test"))
	root := ed25519.NewKeyFromSeed(rootSeed[:])
	protocol := ed25519.NewKeyFromSeed(protocolSeed[:])
	trust := ManifestTrust{Algorithm: "Ed25519", ClientID: "test-app", NotBefore: 100,
		Origin: "https://broker.example", Protocol: ManifestTrustProtocol, RootEpoch: "1",
		RootKeyID:     Ed25519KeyID(root.Public().(ed25519.PublicKey)),
		RootPublicKey: base64.RawURLEncoding.EncodeToString(root.Public().(ed25519.PublicKey))}
	head := ManifestHead{ClientID: trust.ClientID, ManifestDigest: base64.RawURLEncoding.EncodeToString(make([]byte, 32)),
		ManifestVersion: "1", Origin: trust.Origin, RootEpoch: trust.RootEpoch, RootKeyID: trust.RootKeyID}
	grant := EnrollmentGrant{Origin: trust.Origin, ID: Random(), Receipt: Random(), Expires: 300,
		ProtocolKey:   base64.RawURLEncoding.EncodeToString(protocol.Public().(ed25519.PublicKey)),
		ManifestTrust: &trust, ManifestHead: &head}
	if !grant.Valid() {
		t.Fatal("valid manifest bootstrap rejected")
	}
	for name, mutate := range map[string]func(*EnrollmentGrant){
		"origin":    func(g *EnrollmentGrant) { g.ManifestHead.Origin = "https://other.example" },
		"app":       func(g *EnrollmentGrant) { g.ManifestHead.ClientID = "other-app" },
		"algorithm": func(g *EnrollmentGrant) { g.ManifestTrust.Algorithm = "EdDSA" },
		"epoch":     func(g *EnrollmentGrant) { g.ManifestTrust.RootEpoch = "0" },
		"root id":   func(g *EnrollmentGrant) { g.ManifestTrust.RootKeyID = Random() },
		"key bytes": func(g *EnrollmentGrant) { g.ManifestTrust.RootPublicKey = "bad" },
	} {
		t.Run(name, func(t *testing.T) {
			copy := grant
			trustCopy, headCopy := trust, head
			copy.ManifestTrust, copy.ManifestHead = &trustCopy, &headCopy
			mutate(&copy)
			if copy.Valid() {
				t.Fatal("invalid manifest bootstrap accepted")
			}
		})
	}
	rootAsProtocol := grant
	rootAsProtocol.ProtocolKey = trust.RootPublicKey
	if rootAsProtocol.Valid() {
		t.Fatal("manifest root was accepted as the broker protocol key")
	}
	legacy := grant
	legacy.ManifestTrust, legacy.ManifestHead = nil, nil
	if !legacy.Valid() {
		t.Fatal("legacy enrollment without manifest fields was rejected")
	}
}

func TestManifestHeadCanonicalAndRequestBinding(t *testing.T) {
	head := ManifestHead{ClientID: "test-app", ManifestDigest: base64.RawURLEncoding.EncodeToString(make([]byte, 32)),
		ManifestVersion: "2", Origin: "https://broker.example", RootEpoch: "1", RootKeyID: Random()}
	request := ManifestHeadRequest{AccountID: "42", ClientID: "test-app", ConnectionID: Random(),
		ExpectedGeneration: "3", Expires: 160, Issued: 100, Origin: head.Origin, RequestNonce: Random(), SigningKeyID: Random()}
	response := ManifestHeadResponse{ManifestHead: head, IssuedAt: 120, Protocol: ManifestHeadProtocol, RequestNonce: request.RequestNonce}
	if !response.ValidFor(request, 130) || response.ValidFor(request, 181) {
		t.Fatal("manifest head time or request binding was not enforced")
	}
	canonical, err := CanonicalProtocolJSON(response)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ManifestHeadResponse
	if err := DecodeCanonicalProtocol(canonical, &decoded); err != nil || decoded != response {
		t.Fatalf("canonical head did not round-trip: %v", err)
	}
	signingSeed := sha256.Sum256([]byte("head-response-signature-test"))
	private := ed25519.NewKeyFromSeed(signingSeed[:])
	requestBody, err := CanonicalProtocolJSON(request)
	if err != nil {
		t.Fatal(err)
	}
	responseBody, err := CanonicalProtocolJSON(response)
	if err != nil {
		t.Fatal(err)
	}
	target := request.Origin + ManifestHeadPath
	header, err := SignLeaseResponse(private, responseBody, requestBody, target, ManifestHeadSignatureTag, 120)
	if err != nil || !VerifyLeaseResponse(private.Public().(ed25519.PublicKey), http.StatusOK, header, responseBody,
		requestBody, target, ManifestHeadSignatureTag, 130) {
		t.Fatalf("head response signature did not verify: %v", err)
	}
	changed := request
	changed.ConnectionID = Random()
	changedBody, _ := CanonicalProtocolJSON(changed)
	if VerifyLeaseResponse(private.Public().(ed25519.PublicKey), http.StatusOK, header, responseBody,
		changedBody, target, ManifestHeadSignatureTag, 130) {
		t.Fatal("head response signature accepted a different connection request")
	}
}

func TestLeaseV2CanonicalBindingAndSignature(t *testing.T) {
	lease := RefreshLease{AccountID: "42", ClaimBefore: "1060", ClientID: "test-app", ConnectionID: Random(),
		ExpectedGeneration: "3", IssuedAt: "1000", LeaseID: Random(), ManifestDigest: base64.RawURLEncoding.EncodeToString(make([]byte, 32)),
		ManifestRootEpoch: "1", ManifestRootKeyID: Random(), ManifestVersion: "7", MaxRecoveryExpires: "87490",
		OperationID: Random(), Origin: "https://broker.example", Protocol: LeaseProtocolV2,
		RecipientKeyID: Random(), SenderKeyID: Random(), SigningKeyID: Random()}
	body, err := lease.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := `"manifest_digest":"`
	if !containsInOrder(string(body), `"expected_generation":`, wantOrder, `"operation_id":`, `"sender_key_id":`, `"signing_key_id":`) {
		t.Fatalf("v2 fields are not canonically ordered: %s", body)
	}
	parsed, err := ParseRefreshLease(body)
	if err != nil || parsed != lease {
		t.Fatalf("v2 lease round-trip failed: %v", err)
	}
	v1 := lease
	v1.Protocol = LeaseProtocol
	v1.SenderKeyID, v1.ManifestRootEpoch, v1.ManifestRootKeyID = "", "", ""
	v1.ManifestVersion, v1.ManifestDigest = "", ""
	v1Body, err := v1.Canonical()
	wantV1 := fmt.Sprintf(`{"account_id":"%s","claim_before":"%s","client_id":"%s","connection_id":"%s","expected_generation":"%s","issued_at":"%s","lease_id":"%s","max_recovery_expires_at":"%s","operation_id":"%s","origin":"%s","protocol":"%s","recipient_key_id":"%s","signing_key_id":"%s"}`,
		v1.AccountID, v1.ClaimBefore, v1.ClientID, v1.ConnectionID, v1.ExpectedGeneration, v1.IssuedAt,
		v1.LeaseID, v1.MaxRecoveryExpires, v1.OperationID, v1.Origin, LeaseProtocol, v1.RecipientKeyID, v1.SigningKeyID)
	if err != nil || string(v1Body) != wantV1 {
		t.Fatalf("lease v1 canonical bytes changed: %s", v1Body)
	}
	digest, err := lease.Digest()
	if err != nil || digest != sha256.Sum256(body) {
		t.Fatal("lease digest does not bind canonical v2 bytes")
	}
	signingSeed := sha256.Sum256([]byte("lease-v2-signing-test"))
	private := ed25519.NewKeyFromSeed(signingSeed[:])
	request := []byte(`{"nonce":"one"}`)
	header, err := SignLeaseResponse(private, body, request, lease.Origin+"/v1/github/refresh/lease", LeaseV2SignatureTag, 1000)
	if err != nil || !VerifyLeaseResponse(private.Public().(ed25519.PublicKey), http.StatusOK, header, body, request,
		lease.Origin+"/v1/github/refresh/lease", LeaseV2SignatureTag, 1001) {
		t.Fatalf("v2 lease signature did not verify: %v", err)
	}
	lease.SenderKeyID = Random()
	changed, err := lease.Canonical()
	if err != nil || string(changed) == string(body) {
		t.Fatal("sender-key substitution did not change canonical bytes")
	}
	if _, err := ParseRefreshLease(append(append([]byte(nil), body...), ' ')); err == nil {
		t.Fatal("noncanonical v2 lease accepted")
	}
}

func containsInOrder(value string, parts ...string) bool {
	position := 0
	for _, part := range parts {
		next := strings.Index(value[position:], part)
		if next < 0 {
			return false
		}
		position += next + len(part)
	}
	return true
}
