package credentials

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"reflect"
	"testing"
	"time"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

func trustFixture(t *testing.T, key SigningKey, id ProfileID) Profile {
	t.Helper()
	pub, err := key.PublicKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	signing, err := authproto.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	root, _, _ := ed25519.GenerateKey(rand.Reader)
	protocol, _, _ := ed25519.GenerateKey(rand.Reader)
	now := time.Now().Unix()
	r := authproto.ManifestTrust{Algorithm: "Ed25519", ClientID: "fixture-app", Origin: "https://broker.example",
		NotBefore: now - 60, Protocol: authproto.ManifestTrustProtocol, RootEpoch: "1",
		RootKeyID: authproto.Ed25519KeyID(root), RootPublicKey: base64.RawURLEncoding.EncodeToString(root)}
	head := authproto.ManifestHead{ClientID: r.ClientID, Origin: r.Origin, RootEpoch: "1",
		RootKeyID: r.RootKeyID, ManifestVersion: "1", ManifestDigest: authproto.Random()}
	p := Profile{AccountID: "123", AccountLogin: "octocat", ConnectionID: authproto.Random(),
		SigningKey: key.Reference(), AccessToken: "ghu_fixture", RefreshToken: "ghr_fixture",
		AccessExpires: time.Now().Add(time.Hour), RefreshExpires: time.Now().Add(48 * time.Hour),
		Enrollment: &Enrollment{AppID: r.ClientID, KeyID: signing.ID(),
			EnrollmentGrant: authproto.EnrollmentGrant{Origin: r.Origin, ID: authproto.Random(),
				Receipt: authproto.Random(), Expires: now + 300, ProtocolKey: base64.RawURLEncoding.EncodeToString(protocol)}}}
	p.Trust = &ManifestTrustState{Profile: canonicalProfileID(id), AccountID: p.AccountID, ConnectionID: p.ConnectionID,
		SigningKeyID: signing.ID(), ProtocolKeyID: authproto.Ed25519KeyID(protocol), Root: r, Head: head, AcceptedAt: now}
	return p
}

func TestStagedTrustEnrollmentAndMonotonicUpdates(t *testing.T) {
	ctx := context.Background()
	s, vault, _ := testStore()
	id := ProfileID{"github", "github.com/fixture-app", "default"}
	legacy := setupProfile(t, s, id)
	if err := s.StageEnrollment(ctx, id, false, func(SigningKey) (Profile, error) {
		t.Fatal("replacement without consent")
		return Profile{}, nil
	}); !errors.Is(err, ErrConnectionMismatch) {
		t.Fatal(err)
	}
	err := s.StageEnrollment(ctx, id, true, func(key SigningKey) (Profile, error) {
		return trustFixture(t, key, id), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stage, err := s.ReadStagedEnrollment(ctx, id)
	if err != nil || stage.Verified {
		t.Fatal("invalid stage", err)
	}
	old, err := s.Read(ctx, id)
	if err != nil || !reflect.DeepEqual(old, legacy) {
		t.Fatal("staging changed the working profile", err)
	}
	if err := s.CommitStagedEnrollment(ctx, id, stage.Profile.ConnectionID); !errors.Is(err, ErrConnectionMismatch) {
		t.Fatal(err)
	}
	if err := s.MarkEnrollmentVerified(ctx, id, stage.Profile.ConnectionID, stage.Profile.Trust.Head, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	vault.writeErr = errors.New("fixture vault failure")
	if err := s.CommitStagedEnrollment(ctx, id, stage.Profile.ConnectionID); !errors.Is(err, ErrVaultUnavailable) {
		t.Fatal(err)
	}
	vault.writeErr = nil
	if err := s.CommitStagedEnrollment(ctx, id, stage.Profile.ConnectionID); err != nil {
		t.Fatal(err)
	}
	p, err := s.Read(ctx, id)
	if err != nil || !p.Enrollment.Active || p.Trust == nil {
		t.Fatal("missing committed trust", err)
	}
	if _, err := s.ReadStagedEnrollment(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	head := p.Trust.Head
	head.ManifestVersion, head.ManifestDigest = "2", authproto.Random()
	if err := s.AdvanceManifestTrust(ctx, id, *p.Trust, head, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceManifestTrust(ctx, id, *p.Trust, p.Trust.Head, time.Now().Unix()); !errors.Is(err, ErrConnectionMismatch) {
		t.Fatal("rollback accepted", err)
	}
	latest, _ := s.Read(ctx, id)
	fork := head
	fork.ManifestDigest = authproto.Random()
	if err := s.AdvanceManifestTrust(ctx, id, *latest.Trust, fork, time.Now().Unix()); !errors.Is(err, ErrConnectionMismatch) {
		t.Fatal("fork accepted", err)
	}
}

func TestStagedEnrollmentRejectsChangedProfileAndReconcilesWrites(t *testing.T) {
	ctx := context.Background()
	s, vault, _ := testStore()
	id := ProfileID{"github", "github.com/fixture-app", "work"}
	vault.writeErr, vault.commitOnFailure = errors.New("ambiguous"), true
	if err := s.StageEnrollment(ctx, id, false, func(key SigningKey) (Profile, error) {
		return trustFixture(t, key, id), nil
	}); err != nil {
		t.Fatal(err)
	}
	vault.writeErr = nil
	stage, _ := s.ReadStagedEnrollment(ctx, id)
	if err := s.MarkEnrollmentVerified(ctx, id, stage.Profile.ConnectionID, stage.Profile.Trust.Head, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	setupProfile(t, s, id)
	if err := s.CommitStagedEnrollment(ctx, id, stage.Profile.ConnectionID); !errors.Is(err, ErrConnectionMismatch) {
		t.Fatal("concurrent profile replacement accepted", err)
	}
}

func TestConcurrentManifestForkAndDisconnectStage(t *testing.T) {
	ctx := context.Background()
	s, _, _ := testStore()
	id := ProfileID{"github", "github.com/fixture-app", "work"}
	if err := s.StageEnrollment(ctx, id, false, func(key SigningKey) (Profile, error) { return trustFixture(t, key, id), nil }); err != nil {
		t.Fatal(err)
	}
	stage, _ := s.ReadStagedEnrollment(ctx, id)
	if err := s.MarkEnrollmentVerified(ctx, id, stage.Profile.ConnectionID, stage.Profile.Trust.Head, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitStagedEnrollment(ctx, id, stage.Profile.ConnectionID); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Read(ctx, id)
	results := make(chan error, 2)
	for range 2 {
		head := p.Trust.Head
		head.ManifestVersion, head.ManifestDigest = "2", authproto.Random()
		go func() { results <- s.AdvanceManifestTrust(ctx, id, *p.Trust, head, time.Now().Unix()) }()
	}
	a, b := <-results, <-results
	if !((a == nil && errors.Is(b, ErrConnectionMismatch)) || (b == nil && errors.Is(a, ErrConnectionMismatch))) {
		t.Fatal("concurrent fork was not rejected", a, b)
	}
	if err := s.StageEnrollment(ctx, id, true, func(key SigningKey) (Profile, error) { return trustFixture(t, key, id), nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadStagedEnrollment(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatal("stage survived disconnect", err)
	}
}

func TestTrustedOperationKeyAndJournal(t *testing.T) {
	ctx := context.Background()
	s, _, _ := testStore()
	s.protector = &fakeOperationProtection{}
	id := ProfileID{"github", "github.com/fixture-app", "default"}
	if err := s.StageEnrollment(ctx, id, false, func(key SigningKey) (Profile, error) { return trustFixture(t, key, id), nil }); err != nil {
		t.Fatal(err)
	}
	stage, _ := s.ReadStagedEnrollment(ctx, id)
	if err := s.MarkEnrollmentVerified(ctx, id, stage.Profile.ConnectionID, stage.Profile.Trust.Head, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitStagedEnrollment(ctx, id, stage.Profile.ConnectionID); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Read(ctx, id)
	candidate, err := s.NewOperationKey()
	if err != nil {
		t.Fatal(err)
	}
	defer candidate.Discard()
	op, recipient := candidate.Identity()
	recipientID, _ := recovery.SenderKeyID(recipient[:])
	sender, _ := recovery.GeneratePrivateKey()
	pub, _ := sender.PublicKey()
	senderID, _ := recovery.SenderKeyID(pub[:])
	now := time.Now().Unix()
	tuple := authproto.LeaseTuple{AccountID: p.AccountID, ClientID: id.Registration[len("github.com/"):],
		ConnectionID: p.ConnectionID, ExpectedGeneration: "0", OperationID: op, Origin: p.Trust.Root.Origin,
		RecipientKeyID: recipientID, SigningKeyID: p.Trust.SigningKeyID, SenderKeyID: senderID,
		ManifestRootEpoch: "1", ManifestRootKeyID: p.Trust.Root.RootKeyID,
		ManifestVersion: "1", ManifestDigest: p.Trust.Head.ManifestDigest}
	lease := authproto.NewRefreshLeaseV2(tuple, now)
	unbound := OperationPin{Trust: *p.Trust, SenderKeyID: senderID, SenderPublicKey: base64.RawURLEncoding.EncodeToString(pub[:]),
		OperationID: op, RecipientKeyID: recipientID}
	b := OperationKeyBinding{Profile: id, AppID: tuple.ClientID, ConnectionID: p.ConnectionID, OperationID: op,
		RecipientPublic: recipient, RetainUntil: now + authproto.LeaseClaimSeconds + authproto.RefreshDispatchSeconds + authproto.RefreshRecoverySeconds, Pin: unbound}
	if err := s.CreateOperationKey(ctx, b, candidate); err != nil {
		t.Fatal(err)
	}
	bound, err := s.BindOperationLease(ctx, b, lease)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := s.BindOperationLease(ctx, b, lease); err != nil || again != bound {
		t.Fatal("non-idempotent binding", err)
	}
	if _, err := s.LoadOperationKey(ctx, bound); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadOperationKey(ctx, b); !errors.Is(err, ErrOperationKeyCorrupt) {
		t.Fatal("old unbound key accepted", err)
	}
	changed := bound
	changed.Pin.SenderKeyID = authproto.Random()
	if _, err := s.LoadOperationKey(ctx, changed); err == nil {
		t.Fatal("substituted pin accepted")
	}
	if err := s.RecordOperationPin(ctx, bound, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordOperationPin(ctx, bound, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Read(ctx, id); err != nil || got.Pending == nil || got.Pending.Pin != bound.Pin {
		t.Fatal("journal did not round trip", err)
	}
}
