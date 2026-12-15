package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"boba/internal/authbroker"
	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

func developmentManifestFixture(t *testing.T, origin, clientID string, withSender ...bool) localRefreshConfig {
	t.Helper()
	rootPublic, rootPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(rootPrivate)
	var raw [32]byte
	rand.Read(raw[:])
	defer clear(raw[:])
	sender, err := recovery.ImportPrivateKey(raw[:])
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
	config := localRefreshConfig{origin: origin, clientID: clientID,
		rootPublic: base64.RawURLEncoding.EncodeToString(rootPublic), rootEpoch: "1",
		rootNotBefore: now.Add(-5 * time.Minute).Unix(), manifestFile: manifestPath,
		manifestSignatureFile: signaturePath}
	if len(withSender) != 0 && withSender[0] {
		config.senderKeyID = senderID
		config.senderKeyFile = filepath.Join(directory, "private.key")
		var encoded [43]byte
		defer clear(encoded[:])
		base64.RawURLEncoding.Encode(encoded[:], raw[:])
		if err := os.WriteFile(config.senderKeyFile, encoded[:], 0600); err != nil {
			t.Fatal(err)
		}
	}
	return config
}

func TestDevelopmentLiveRefreshConfiguration(t *testing.T) {
	makeBroker := func() *authbroker.Broker {
		b, err := authbroker.NewGitHub("https://broker.example", "fixture-app", "fixture-secret-only-in-test", false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	getenv := func(name string) string {
		var raw [32]byte
		raw[0] = 1
		if name == "BOBA_AUTH_REFRESH_FINGERPRINT_KEY" {
			raw[0] = 2
		}
		return base64.RawURLEncoding.EncodeToString(raw[:])
	}
	config := developmentManifestFixture(t, "https://broker.example", "fixture-app", true)
	config.database, config.authority = filepath.Join(t.TempDir(), "store.db"), filepath.Join(t.TempDir(), "authority.db")
	config.create = true
	for _, variant := range []localRefreshConfig{
		{senderKeyFile: config.senderKeyFile, senderKeyID: config.senderKeyID},
		func() localRefreshConfig { c := config; c.senderKeyID = ""; return c }(),
		func() localRefreshConfig { c := config; c.senderKeyFile = "relative.key"; return c }(),
	} {
		store, err := configureLocalRefresh(context.Background(), makeBroker(), variant, false, getenv)
		if err == nil || store != nil {
			t.Fatal("invalid live refresh startup accepted")
		}
	}
	store, err := configureLocalRefresh(context.Background(), makeBroker(), config, false, getenv)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	config.create = false
	config.senderKeyID = authproto.Random()
	if store, err := configureLocalRefresh(context.Background(), makeBroker(), config, false, getenv); err == nil || store != nil {
		t.Fatal("mismatched sender key ID accepted at startup")
	}
	tree := t.TempDir()
	if err := os.WriteFile(filepath.Join(tree, ".git"), []byte("workspace marker"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile(config.senderKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(fixture)
	if err := os.WriteFile(filepath.Join(tree, "private.key"), fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readDevelopmentSenderKey(filepath.Join(tree, "private.key")); err == nil {
		t.Fatal("repository path accepted")
	}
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
