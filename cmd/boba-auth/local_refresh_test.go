package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

func developmentManifestFixture(t *testing.T, origin, clientID string) localRefreshConfig {
	t.Helper()
	rootPublic, rootPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(rootPrivate)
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
	now := time.Now()
	manifest := recovery.Manifest{ClientID: clientID, ExpiresAt: now.Add(48 * time.Hour).Unix(),
		Keys: []recovery.SenderKey{{KeyID: senderID, NotAfter: now.Add(48 * time.Hour).Unix(),
			NotBefore: now.Add(-time.Minute).Unix(), PublicKey: base64.RawURLEncoding.EncodeToString(senderPublic[:])}},
		NotBefore: now.Add(-time.Minute).Unix(), Origin: origin, Protocol: recovery.ManifestProtocol, Version: "1"}
	body, err := manifest.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	manifestPath, signaturePath := filepath.Join(directory, "manifest.json"), filepath.Join(directory, "manifest.sig")
	if err := os.WriteFile(manifestPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(signaturePath, []byte(base64.RawURLEncoding.EncodeToString(ed25519.Sign(rootPrivate, body))), 0600); err != nil {
		t.Fatal(err)
	}
	return localRefreshConfig{origin: origin, clientID: clientID,
		rootPublic: base64.RawURLEncoding.EncodeToString(rootPublic), rootEpoch: "1",
		rootNotBefore: now.Add(-5 * time.Minute).Unix(), manifestFile: manifestPath,
		manifestSignatureFile: signaturePath}
}

func TestLoadDevelopmentManifestValidatesPublicTrustAndSignature(t *testing.T) {
	rootPublic, rootPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(rootPrivate)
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
	now := time.Now()
	manifest := recovery.Manifest{ClientID: "fixture-app", ExpiresAt: now.Add(48 * time.Hour).Unix(),
		Keys: []recovery.SenderKey{{KeyID: senderID, NotAfter: now.Add(48 * time.Hour).Unix(),
			NotBefore: now.Add(-time.Minute).Unix(), PublicKey: base64.RawURLEncoding.EncodeToString(senderPublic[:])}},
		NotBefore: now.Add(-time.Minute).Unix(), Origin: "https://broker.example", Protocol: recovery.ManifestProtocol, Version: "1"}
	body, err := manifest.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(rootPrivate, body)
	directory := t.TempDir()
	manifestPath, signaturePath := filepath.Join(directory, "manifest.json"), filepath.Join(directory, "manifest.sig")
	if err := os.WriteFile(manifestPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(signaturePath, []byte(base64.RawURLEncoding.EncodeToString(signature)), 0600); err != nil {
		t.Fatal(err)
	}
	config := localRefreshConfig{origin: manifest.Origin, clientID: manifest.ClientID,
		rootPublic: base64.RawURLEncoding.EncodeToString(rootPublic), rootEpoch: "1",
		rootNotBefore: now.Add(-5 * time.Minute).Unix(), manifestFile: manifestPath,
		manifestSignatureFile: signaturePath}
	bootstrap, err := loadDevelopmentManifest(config)
	if err != nil || len(bootstrap.Snapshots) != 1 || !bootstrap.Trust.Valid() ||
		bootstrap.Snapshots[0].RootKeyID != authproto.Ed25519KeyID(rootPublic) {
		t.Fatalf("valid development trust rejected: %v", err)
	}
	if err := os.WriteFile(signaturePath, []byte("not-a-signature"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDevelopmentManifest(config); err == nil || err.Error() == "" {
		t.Fatal("invalid signature accepted")
	}
}

func TestLoadDevelopmentManifestRequiresExplicitInputs(t *testing.T) {
	if _, err := loadDevelopmentManifest(localRefreshConfig{}); err == nil || err.Error() !=
		"development refresh requires manifest root, epoch, not-before time, manifest, and signature configuration" {
		t.Fatalf("missing development trust did not fail safely: %v", err)
	}
}
