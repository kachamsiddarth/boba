package refreshstore

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"path/filepath"
	"strconv"
	"testing"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

func signedTestManifest(t *testing.T, app, origin, version string, revoked bool) ManifestSnapshot {
	t.Helper()
	rootSeed := sha256.Sum256([]byte("boba refresh test root\x00" + app + "\x00" + origin))
	rootPrivate := ed25519.NewKeyFromSeed(rootSeed[:])
	defer clear(rootPrivate)
	senderRaw := sha256.Sum256([]byte("boba refresh test sender\x00" + app + "\x00" + origin))
	sender, err := recovery.ImportPrivateKey(senderRaw[:])
	clear(senderRaw[:])
	if err != nil {
		t.Fatal(err)
	}
	public, err := sender.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	keyID, err := recovery.SenderKeyID(public[:])
	if err != nil {
		t.Fatal(err)
	}
	manifest := recovery.Manifest{ClientID: app, ExpiresAt: testTime + 8*24*60*60,
		Keys: []recovery.SenderKey{{KeyID: keyID, NotAfter: testTime + 8*24*60*60, NotBefore: testTime - 60,
			PublicKey: base64.RawURLEncoding.EncodeToString(public[:]), Revoked: revoked}},
		NotBefore: testTime - 60, Origin: origin, Protocol: recovery.ManifestProtocol, Version: version}
	body, err := manifest.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body)
	rootPublic := rootPrivate.Public().(ed25519.PublicKey)
	snapshot := ManifestSnapshot{Origin: origin, ClientID: app, RootKeyID: authproto.Ed25519KeyID(rootPublic),
		RootEpoch: 1, Body: body, RootPublicKey: append([]byte(nil), rootPublic...), Signature: ed25519.Sign(rootPrivate, body)}
	if snapshot.Version, err = parseManifestVersion(version); err != nil {
		t.Fatal(err)
	}
	copy(snapshot.Digest[:], digest[:])
	return snapshot
}

func parseManifestVersion(value string) (uint64, error) {
	return strconv.ParseUint(value, 10, 64)
}

func TestManifestHeadPersistsAndRejectsForksAndRollback(t *testing.T) {
	ctx := context.Background()
	now := testTime
	path := filepath.Join(t.TempDir(), "manifest.db")
	store := openTest(t, path, &now)
	defer store.Close()
	app, origin := "fixture-app", "https://broker.example"
	first := signedTestManifest(t, app, origin, "1", false)
	if err := store.InstallManifest(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := store.InstallManifest(ctx, first); err != nil {
		t.Fatalf("identical retry not idempotent: %v", err)
	}
	fork := signedTestManifest(t, app, origin, "1", true)
	if err := store.InstallManifest(ctx, fork); !errors.Is(err, ErrConflict) {
		t.Fatalf("same-version digest fork accepted: %v", err)
	}
	second := signedTestManifest(t, app, origin, "2", true)
	if err := store.InstallManifest(ctx, second); err != nil {
		t.Fatalf("version bump with retained revocation failed: %v", err)
	}
	third := signedTestManifest(t, app, origin, "3", false)
	if err := store.InstallManifest(ctx, third); !errors.Is(err, ErrConflict) {
		t.Fatalf("later manifest removed an explicit revocation: %v", err)
	}
	if err := store.InstallManifest(ctx, first); !errors.Is(err, ErrConflict) {
		t.Fatalf("manifest rollback accepted: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTest(t, path, &now)
	defer reopened.Close()
	current, err := reopened.CurrentManifest(ctx, app, origin)
	if err != nil || current.Version != 2 || current.Digest != second.Digest {
		t.Fatalf("manifest head changed across restart: version=%d err=%v", current.Version, err)
	}
	historical, err := reopened.ManifestVersion(ctx, app, origin, 1)
	if err != nil || historical.Digest != first.Digest {
		t.Fatalf("exact version lookup failed: %v", err)
	}
}

func TestLeaseV1IsDistinctAndNeverDispatchable(t *testing.T) {
	ctx := context.Background()
	now := testTime
	store := openTest(t, filepath.Join(t.TempDir(), "legacy.db"), &now)
	defer store.Close()
	c := fixture(t, "legacy")
	activate(t, store, c, now)
	id := authproto.Random()
	request := LeaseRequest{Proof: proof(t, store, scope(c, id, 0, LeaseAction), now), Origin: c.Origin,
		AccountID: c.AccountID, Recipient: [32]byte{9}, Protocol: authproto.LeaseProtocol}
	lease, err := store.IssueLease(ctx, request)
	if err != nil || lease.Protocol != authproto.LeaseProtocol {
		t.Fatalf("v1 lease was reinterpreted: %v", err)
	}
	digest, err := lease.Digest()
	if err != nil {
		t.Fatal(err)
	}
	rotate := Rotate{Proof: proof(t, store, scope(c, id, 0, RotateAction), now), LeaseRef: LeaseRef{LeaseID: lease.LeaseID, LeaseDigest: digest},
		Fingerprint: c.Fingerprint, LeaseProtocol: authproto.LeaseProtocol, SenderKeyID: authproto.Random(), Recipient: [32]byte{9}}
	if err := store.CheckRotate(ctx, rotate); err != nil {
		t.Fatalf("read-only v1 validation was not preserved: %v", err)
	}
	if claim, err := store.Claim(ctx, rotate); !errors.Is(err, ErrConflict) || claim.Permit != nil {
		t.Fatalf("v1 lease obtained v2 dispatch authority: %v", err)
	}
}

func TestLeaseV2RequiresActiveManifestSenderAndRejectsRevocation(t *testing.T) {
	ctx := context.Background()
	now := testTime
	store := openTest(t, filepath.Join(t.TempDir(), "sender.db"), &now)
	defer store.Close()
	c := fixture(t, "sender-authorization")
	activate(t, store, c, now)
	manifest := installTestManifest(t, store, c.ClientID, c.Origin)
	operation := authproto.Random()
	recipient := [32]byte{9}
	unauthorized := LeaseRequest{Proof: proof(t, store, scope(c, operation, 0, LeaseAction), now), Origin: c.Origin,
		AccountID: c.AccountID, Recipient: recipient, Protocol: authproto.LeaseProtocolV2,
		SenderKeyID: authproto.Random(), ManifestRootEpoch: 1, ManifestRootKeyID: manifest.rootID,
		ManifestVersion: 1, ManifestDigest: manifest.digest}
	if _, err := store.IssueLease(ctx, unauthorized); !errors.Is(err, ErrConflict) {
		t.Fatalf("sender absent from trusted manifest obtained lease: %v", err)
	}
	rotate := rotation(t, store, c, authproto.Random(), 0, now)
	if err := store.InstallManifest(ctx, signedTestManifest(t, c.ClientID, c.Origin, "2", true)); err != nil {
		t.Fatal(err)
	}
	rotate.Proof = proof(t, store, rotate.Scope, now)
	if err := store.CheckRotate(ctx, rotate); !errors.Is(err, ErrConflict) {
		t.Fatalf("revoked sender remained eligible for rotate: %v", err)
	}
}
