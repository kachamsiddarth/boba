package refreshstore

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

const testTime int64 = 1_800_000_000

func openTest(t *testing.T, path string, now *int64) *Local {
	t.Helper()
	authority := testAuthority(t, path)
	open := OpenLocal
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		open = CreateLocal
	}
	s, err := open(context.Background(), path, authority)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() int64 { return *now }
	return s
}

func testAuthority(t *testing.T, path string) string {
	t.Helper()
	dir := filepath.Join(filepath.Dir(path), "authority")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "fence.db")
}

func fixture(t *testing.T, name string) Registration {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := authproto.NewPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return Registration{ConnectionID: ConnectionID{ClientID: "fixture-app", ID: authproto.Random()},
		Origin: "https://broker.example", AccountID: "123", EnrollmentID: authproto.Random(), Key: pub,
		Receipt: sha256.Sum256([]byte(name + "-enrollment")), Fingerprint: sha256.Sum256([]byte(name + "-fingerprint")),
		RefreshExpires: testTime + 7*enrollmentLifetime}
}

func scope(c Registration, id string, gen uint64, action Action) Scope {
	return Scope{ConnectionID: c.ConnectionID, KeyID: c.Key.ID(), OperationID: id, Generation: gen, Action: action}
}

func challengeRequest(scope Scope, now int64) ChallengeRequest {
	return ChallengeRequest{Scope: scope, ClientNonce: authproto.Random(), Created: now, Expires: now + 60}
}

func proof(t *testing.T, s Store, scope Scope, now int64) Proof {
	t.Helper()
	c, err := s.IssueChallenge(context.Background(), challengeRequest(scope, now))
	if err != nil {
		t.Fatal(err)
	}
	return Proof{Scope: c.Scope, Nonce: c.Nonce}
}

func activate(t *testing.T, s Store, c Registration, now int64) {
	t.Helper()
	ctx := context.Background()
	_ = installTestManifest(t, s, c.ClientID, c.Origin)
	if err := s.Register(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, proof(t, s, scope(c, c.EnrollmentID, 0, ActivateAction), now), c.Receipt); err != nil {
		t.Fatal(err)
	}
}

type testManifestInfo struct {
	rootID, senderID string
	digest           Digest
}

func installTestManifest(t *testing.T, s Store, app, origin string) testManifestInfo {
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
	senderPublic, err := sender.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	senderID, err := recovery.SenderKeyID(senderPublic[:])
	if err != nil {
		t.Fatal(err)
	}
	manifest := recovery.Manifest{ClientID: app, ExpiresAt: testTime + 8*24*60*60,
		Keys: []recovery.SenderKey{{KeyID: senderID, NotAfter: testTime + 8*24*60*60,
			NotBefore: testTime - 60, PublicKey: base64.RawURLEncoding.EncodeToString(senderPublic[:])}},
		NotBefore: testTime - 60, Origin: origin, Protocol: recovery.ManifestProtocol, Version: "1"}
	body, err := manifest.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body)
	rootPublic := rootPrivate.Public().(ed25519.PublicKey)
	rootID := authproto.Ed25519KeyID(rootPublic)
	snapshot := ManifestSnapshot{Origin: origin, ClientID: app, RootKeyID: rootID, RootEpoch: 1, Version: 1,
		RootPublicKey: append([]byte(nil), rootPublic...), Body: body, Signature: ed25519.Sign(rootPrivate, body)}
	copy(snapshot.Digest[:], digest[:])
	if _, err := validateManifestSnapshot(snapshot); err != nil {
		var parsed recovery.Manifest
		decodeErr := authproto.Decode(snapshot.Body, &parsed)
		canonical, canonicalErr := parsed.Canonical()
		t.Fatalf("invalid generated manifest fixture: %v; app=%v epoch=%d version=%d rootid=%v rootlen=%d siglen=%d bodylen=%d digest=%v decode=%v canonical=%v equal=%v signature=%v",
			err, authproto.ValidGitHubClientID(snapshot.ClientID), snapshot.RootEpoch, snapshot.Version,
			authproto.Valid(snapshot.RootKeyID), len(snapshot.RootPublicKey), len(snapshot.Signature), len(snapshot.Body),
			sha256.Sum256(snapshot.Body) == [32]byte(snapshot.Digest), decodeErr, canonicalErr, bytes.Equal(canonical, snapshot.Body),
			ed25519.Verify(ed25519.PublicKey(snapshot.RootPublicKey), snapshot.Body, snapshot.Signature))
	}
	if err := s.InstallManifest(context.Background(), snapshot); err != nil {
		t.Fatalf("install trusted test manifest: %v", err)
	}
	return testManifestInfo{rootID: rootID, senderID: senderID, digest: Digest(digest)}
}

func rotation(t *testing.T, s Store, c Registration, id string, gen uint64, now int64) Rotate {
	t.Helper()
	recipient := [32]byte{9}
	manifest := installTestManifest(t, s, c.ClientID, c.Origin)
	lease, err := s.IssueLease(context.Background(), LeaseRequest{
		Proof: proof(t, s, scope(c, id, gen, LeaseAction), now), AccountID: c.AccountID, Origin: c.Origin, Recipient: recipient,
		Protocol: authproto.LeaseProtocolV2, SenderKeyID: manifest.senderID, ManifestRootEpoch: 1,
		ManifestRootKeyID: manifest.rootID, ManifestVersion: 1, ManifestDigest: manifest.digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	digest, err := lease.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return Rotate{Proof: proof(t, s, scope(c, id, gen, RotateAction), now), Fingerprint: c.Fingerprint,
		LeaseRef: LeaseRef{LeaseID: lease.LeaseID, LeaseDigest: digest}, LeaseProtocol: authproto.LeaseProtocolV2,
		SenderKeyID: manifest.senderID, Recipient: recipient, ManifestRootEpoch: 1, ManifestRootKeyID: manifest.rootID,
		ManifestVersion: 1, ManifestDigest: manifest.digest}
}

func savedLeaseRef(t *testing.T, s *Local, operation string) LeaseRef {
	t.Helper()
	var id string
	var body []byte
	if err := s.db.QueryRow(`SELECT lease_id, body FROM leases WHERE operation=?`, operation).Scan(&id, &body); err != nil {
		t.Fatal(err)
	}
	return LeaseRef{LeaseID: id, LeaseDigest: sha256.Sum256(body)}
}

func TestConcurrentClaimsAcrossLocalInstances(t *testing.T) {
	ctx := context.Background()
	now := testTime
	path := filepath.Join(t.TempDir(), "broker.db")
	a, b := openTest(t, path, &now), openTest(t, path, &now)
	defer a.Close()
	defer b.Close()
	c := fixture(t, "account")
	activate(t, a, c, now)
	first, second := rotation(t, a, c, authproto.Random(), 0, now), rotation(t, b, c, authproto.Random(), 0, now)
	type outcome struct {
		request Rotate
		claim   Claim
		err     error
	}
	start, results := make(chan struct{}), make(chan outcome, 2)
	run := func(s Store, req Rotate) {
		<-start
		claim, err := s.Claim(ctx, req)
		results <- outcome{req, claim, err}
	}
	go run(a, first)
	go run(b, second)
	close(start)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || winner.claim.Permit == nil || winner.claim.State != DispatchRecorded ||
		!errors.Is(loser.err, ErrConflict) || loser.claim.Permit != nil {
		t.Fatalf("claim race did not produce exactly one dispatch permit: winner=%v loser=%v", winner.err, loser.err)
	}
	if _, err := b.Claim(ctx, winner.request); !errors.Is(err, ErrReplay) {
		t.Fatalf("claim nonce replay: %v", err)
	}
	retry := winner.request
	retry.Proof = proof(t, b, winner.request.Scope, now)
	if claim, err := b.Claim(ctx, retry); err != nil || claim.Permit != nil || claim.State != DispatchRecorded {
		t.Fatalf("same operation gained a second permit: %v", err)
	}
	other := fixture(t, "other")
	activate(t, b, other, now)
	for _, altered := range []Scope{
		scope(other, winner.request.OperationID, 0, RotateAction),
		scope(c, winner.request.OperationID, 1, RotateAction),
	} {
		duplicate := winner.request
		duplicate.Proof = proof(t, b, altered, now)
		if result, err := b.Claim(ctx, duplicate); !errors.Is(err, ErrConflict) || result.Permit != nil {
			t.Fatalf("duplicate operation ID was admitted: %v", err)
		}
		altered.Action = LeaseAction
		registration := c
		if altered.ConnectionID == other.ConnectionID {
			registration = other
		}
		if _, err := b.IssueLease(ctx, LeaseRequest{Proof: proof(t, b, altered, now),
			Origin: registration.Origin, AccountID: registration.AccountID, Recipient: duplicate.Recipient}); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate lease tuple was admitted: %v", err)
		}
	}
}

func TestOpenLocalMigratesVersionOneManifestSchemaSafely(t *testing.T) {
	ctx := context.Background()
	now := testTime
	path := filepath.Join(t.TempDir(), "v1.db")
	store := openTest(t, path, &now)
	c := fixture(t, "migration")
	if err := store.Register(ctx, c); err != nil {
		t.Fatal(err)
	}
	// Recreate the prior v1 schema inside the same restore-fenced transaction.
	if err := store.transaction(ctx, func(tx *sql.Tx, _ int64) error {
		for _, statement := range []string{
			`DROP TABLE manifest_heads`, `DROP TABLE manifest_versions`,
			`ALTER TABLE operations DROP COLUMN manifest_digest`,
			`ALTER TABLE operations DROP COLUMN manifest_version`,
			`ALTER TABLE operations DROP COLUMN manifest_root_id`,
			`ALTER TABLE operations DROP COLUMN manifest_root_epoch`,
			`PRAGMA user_version=1`,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	migrated, err := OpenLocal(ctx, path, testAuthority(t, path))
	if err != nil {
		t.Fatalf("migrate supported v1 store: %v", err)
	}
	defer migrated.Close()
	migrated.now = func() int64 { return now }
	var version int
	if err := migrated.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil || version != 2 {
		t.Fatalf("migrated schema version = %d, err=%v", version, err)
	}
	if _, err := migrated.Connection(ctx, c.ConnectionID); err != nil {
		t.Fatalf("migration lost the existing connection: %v", err)
	}
}

func TestEnrollmentAndChallengeReplayAcrossRestart(t *testing.T) {
	ctx := context.Background()
	now := testTime
	path := filepath.Join(t.TempDir(), "broker.db")
	s := openTest(t, path, &now)
	c := fixture(t, "first")
	if err := s.Register(ctx, c); err != nil {
		t.Fatal(err)
	}
	if row, err := s.Connection(ctx, c.ConnectionID); err != nil || row.Status != EnrollmentPending || row.Generation != 0 || row.Key != c.Key {
		t.Fatalf("bad provisional enrollment: %v", err)
	}
	if _, err := s.IssueChallenge(ctx, challengeRequest(scope(c, authproto.Random(), 0, RotateAction), now)); !errors.Is(err, ErrConflict) {
		t.Fatalf("provisional enrollment obtained a rotate nonce: %v", err)
	}
	duplicate := fixture(t, "duplicate")
	duplicate.Fingerprint = c.Fingerprint
	if err := s.Register(ctx, duplicate); !errors.Is(err, ErrConflict) {
		t.Fatalf("fingerprint reused across profiles: %v", err)
	}
	if _, err := s.Connection(ctx, duplicate.ConnectionID); !errors.Is(err, ErrConflict) {
		t.Fatal("fingerprint failure left a partial connection")
	}
	sel := scope(c, c.EnrollmentID, 0, ActivateAction)
	req := challengeRequest(sel, now)
	challenge, err := s.IssueChallenge(ctx, req)
	if err != nil || challenge.ClientNonce != req.ClientNonce || challenge.Scope != req.Scope {
		t.Fatalf("enrollment challenge was not correlated: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path, &now)
	defer s.Close()
	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IssueChallenge(ctx, req); !errors.Is(err, ErrReplay) {
		t.Fatalf("client nonce replay survived restart and cleanup: %v", err)
	}
	if got, err := s.Challenge(ctx, sel, challenge.Nonce.Value); err != nil || got != challenge {
		t.Fatalf("challenge not durable: %v", err)
	}
	const wrongReceipt = "wrong"
	p := Proof{Scope: sel, Nonce: challenge.Nonce}
	if err := s.Activate(ctx, p, sha256.Sum256([]byte(wrongReceipt))); !errors.Is(err, ErrConflict) {
		t.Fatalf("incorrect receipt activated account: %v", err)
	}
	if err := s.Activate(ctx, p, c.Receipt); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, p, c.Receipt); !errors.Is(err, ErrReplay) {
		t.Fatalf("enrollment nonce reused: %v", err)
	}
	if err := s.Activate(ctx, proof(t, s, sel, now), c.Receipt); err != nil {
		t.Fatalf("activation was not idempotent with a new nonce: %v", err)
	}
	other := fixture(t, "unactivated")
	if err := s.Register(ctx, other); err != nil {
		t.Fatal(err)
	}
	now += enrollmentLifetime - 10
	otherScope := scope(other, other.EnrollmentID, 0, ActivateAction)
	pending := proof(t, s, otherScope, now)
	now += 10
	if _, err := s.Challenge(ctx, otherScope, pending.Nonce.Value); !errors.Is(err, ErrReplay) {
		t.Fatalf("activation challenge outlived provisional enrollment: %v", err)
	}
	if err := s.Activate(ctx, pending, other.Receipt); !errors.Is(err, ErrConflict) {
		t.Fatalf("expired enrollment activated: %v", err)
	}
	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if row, err := s.Connection(ctx, c.ConnectionID); err != nil || row.Status != Active {
		t.Fatalf("cleanup affected an active enrollment: %v", err)
	}
	if row, err := s.Connection(ctx, other.ConnectionID); err != nil || row.Status != Inactive {
		t.Fatalf("expired provisional enrollment not retired: %v", err)
	}
}

func TestNonceScopeAndExpiry(t *testing.T) {
	ctx := context.Background()
	now := testTime
	s := openTest(t, filepath.Join(t.TempDir(), "broker.db"), &now)
	defer s.Close()
	c, other := fixture(t, "first"), fixture(t, "second")
	activate(t, s, c, now)
	activate(t, s, other, now)
	req := rotation(t, s, c, authproto.Random(), 0, now)
	issued := challengeRequest(req.Scope, now)
	if _, err := s.IssueChallenge(ctx, issued); err != nil {
		t.Fatal(err)
	}
	issued.OperationID = authproto.Random()
	if _, err := s.IssueChallenge(ctx, issued); !errors.Is(err, ErrReplay) {
		t.Fatalf("client nonce reused across operations: %v", err)
	}
	for _, wrong := range []Scope{
		scope(other, req.OperationID, 0, RotateAction), scope(c, req.OperationID, 1, RotateAction),
		scope(c, authproto.Random(), 0, RotateAction), scope(c, req.OperationID, 0, RecoverAction),
	} {
		if _, err := s.Challenge(ctx, wrong, req.Nonce.Value); !errors.Is(err, ErrReplay) {
			t.Fatalf("cross-scope challenge lookup: %v", err)
		}
		if wrong.Action == RotateAction {
			attack := req
			attack.Scope = wrong
			if got, err := s.Claim(ctx, attack); err == nil || got.Permit != nil {
				t.Fatal("cross-scope request obtained a dispatch permit")
			}
		}
	}
	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Challenge(ctx, req.Scope, req.Nonce.Value); err != nil {
		t.Fatalf("cleanup removed a live nonce: %v", err)
	}
	now += challengeLifetime
	if got, err := s.Claim(ctx, req); !errors.Is(err, ErrReplay) || got.Permit != nil {
		t.Fatalf("expired nonce was accepted: %v", err)
	}
	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recover(ctx, proof(t, s, scope(c, req.OperationID, 0, RecoverAction), now), req.LeaseRef); err != nil {
		t.Fatalf("expired challenge blocked a fresh recovery: %v", err)
	}
}

func sealedFixture(name string, now int64) SealedResult {
	return SealedResult{Fingerprint: sha256.Sum256([]byte(name + "-rotated")), Receipt: sha256.Sum256([]byte(name + "-commit")),
		RefreshExpires: now + 7*enrollmentLifetime, RecoveryExpires: now + recoveryLifetime,
		EncapsulatedKey: sha256.Sum256([]byte("fixture-encapsulation")),
		Ciphertext:      bytes.Repeat([]byte{0x9d}, 32)}
}

func prepareResult(t *testing.T, s Store, permit Permit, result SealedResult) SealedResult {
	t.Helper()
	ctx := context.Background()
	if err := s.Dispatch(ctx, permit, func(context.Context) {}); err != nil {
		t.Fatal(err)
	}
	deadline, err := s.PrepareSeal(ctx, permit)
	if err != nil {
		t.Fatal(err)
	}
	result.RecoveryExpires = deadline
	return result
}

func TestCommittedAndUncertainStatesSurviveRestart(t *testing.T) {
	ctx := context.Background()
	now := testTime
	path := filepath.Join(t.TempDir(), "broker.db")
	s := openTest(t, path, &now)
	c, lost, rejected, unacked := fixture(t, "committed"), fixture(t, "lost"), fixture(t, "rejected"), fixture(t, "unacked")
	for _, account := range []Registration{c, lost, rejected, unacked} {
		activate(t, s, account, now)
	}
	claim := func(c Registration) Permit {
		t.Helper()
		out, err := s.Claim(ctx, rotation(t, s, c, authproto.Random(), 0, now))
		if err != nil || out.Permit == nil {
			t.Fatalf("could not claim fixture: %v", err)
		}
		return *out.Permit
	}
	good, abandoned, denied := claim(c), claim(lost), claim(rejected)
	sealed := prepareResult(t, s, good, sealedFixture("committed", now))
	wrongOwner := good
	wrongOwner.Owner = authproto.Random()
	if err := s.Commit(ctx, wrongOwner, sealed); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong owner committed: %v", err)
	}
	duplicate := sealed
	duplicate.Fingerprint = lost.Fingerprint
	if err := s.Commit(ctx, good, duplicate); !errors.Is(err, ErrConflict) {
		t.Fatalf("rotation reused another connection fingerprint: %v", err)
	}
	if err := s.Commit(ctx, good, sealed); err != nil {
		t.Fatal(err)
	}
	if err := s.CloseDispatch(ctx, denied, Rejected); err != nil {
		t.Fatal(err)
	}
	unackedPermit := claim(unacked)
	unackedResult := prepareResult(t, s, unackedPermit, sealedFixture("unacked", now))
	if err := s.Commit(ctx, unackedPermit, unackedResult); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	now += dispatchLifetime
	s = openTest(t, path, &now)
	defer s.Close()
	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		permit Permit
		state  State
	}{{good, Committed}, {abandoned, Uncertain}, {denied, Rejected}} {
		sel := check.permit.Scope
		sel.Action = RecoverAction
		if op, err := s.Recover(ctx, proof(t, s, sel, now), savedLeaseRef(t, s, sel.OperationID)); err != nil || op.State != check.state {
			t.Fatalf("restart state = %q, want %q: %v", op.State, check.state, err)
		}
	}
	if err := s.Commit(ctx, abandoned, sealedFixture("late", now)); !errors.Is(err, ErrConflict) {
		t.Fatalf("abandoned permit committed after deadline: %v", err)
	}
	if _, err := s.IssueChallenge(ctx, challengeRequest(scope(lost, authproto.Random(), 0, RotateAction), now)); !errors.Is(err, ErrConflict) {
		t.Fatalf("uncertain connection could start a new rotation: %v", err)
	}
	c.Fingerprint = sealed.Fingerprint
	if next, err := s.Claim(ctx, rotation(t, s, c, authproto.Random(), 1, now)); !errors.Is(err, ErrConflict) || next.Permit != nil {
		t.Fatalf("next generation started before ACK: %v", err)
	}
	ack := scope(c, good.OperationID, 0, AckAction)
	for range 2 {
		if err := s.Acknowledge(ctx, proof(t, s, ack, now), savedLeaseRef(t, s, ack.OperationID), sealed.Receipt); err != nil {
			t.Fatal(err)
		}
	}
	var stored []byte
	if err := s.db.QueryRowContext(ctx, `SELECT ciphertext FROM operations WHERE id=?`, good.OperationID).Scan(&stored); err != nil || !bytes.Equal(stored, sealed.Ciphertext) {
		t.Fatalf("ACK removed result before its deadline: %v", err)
	}
	now = testTime + recoveryLifetime
	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT ciphertext FROM operations WHERE id=?`, good.OperationID).Scan(&stored); err != nil || stored != nil {
		t.Fatalf("cleanup did not expire acknowledged ciphertext: %v", err)
	}
	if err := s.Acknowledge(ctx, proof(t, s, ack, now), savedLeaseRef(t, s, ack.OperationID), sealed.Receipt); err != nil {
		t.Fatalf("cleanup removed acknowledgment proof: %v", err)
	}
	if got, err := s.Recover(ctx, proof(t, s, scope(unacked, unackedPermit.OperationID, 0, RecoverAction), now),
		savedLeaseRef(t, s, unackedPermit.OperationID)); err != nil || got.State != PayloadExpired {
		t.Fatalf("unacknowledged result did not expire safely: %v", err)
	}
	if err := s.Acknowledge(ctx, proof(t, s, scope(unacked, unackedPermit.OperationID, 0, AckAction), now),
		savedLeaseRef(t, s, unackedPermit.OperationID), unackedResult.Receipt); err != nil {
		t.Fatalf("cleanup removed expired result's acknowledgment proof: %v", err)
	}
	if next, err := s.Claim(ctx, rotation(t, s, c, authproto.Random(), 1, now)); err != nil || next.Permit == nil {
		t.Fatalf("ACK did not open the next generation: %v", err)
	}
	if _, err := s.Recover(ctx, proof(t, s, scope(c, good.OperationID, 0, RecoverAction), now),
		savedLeaseRef(t, s, good.OperationID)); !errors.Is(err, ErrConflict) {
		t.Fatalf("older result was exposed after a later dispatch: %v", err)
	}
}

func TestObservedUncertaintySurvivesClockCorrectionWithoutCleanup(t *testing.T) {
	ctx := context.Background()
	now := testTime
	s := openTest(t, filepath.Join(t.TempDir(), "broker.db"), &now)
	defer s.Close()
	c := fixture(t, "account")
	activate(t, s, c, now)
	id := authproto.Random()
	first, err := s.Claim(ctx, rotation(t, s, c, id, 0, now))
	if err != nil || first.Permit == nil {
		t.Fatalf("claim failed: %v", err)
	}
	now += dispatchLifetime
	if seen, err := s.Recover(ctx, proof(t, s, scope(c, id, 0, RecoverAction), now), savedLeaseRef(t, s, id)); err != nil || seen.State != Uncertain {
		t.Fatalf("expired dispatch not reported as uncertain: %v", err)
	}
	now = testTime
	if err := s.Commit(ctx, *first.Permit, sealedFixture("late", now)); !errors.Is(err, ErrConflict) {
		t.Fatalf("clock correction reopened the dispatch: %v", err)
	}
}
