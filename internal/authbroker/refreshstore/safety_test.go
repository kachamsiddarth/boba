package refreshstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"

	"boba/internal/authproto"
)

func claimPermit(t *testing.T, s Store, req Rotate) Permit {
	t.Helper()
	claim, err := s.Claim(context.Background(), req)
	if err != nil || claim.Permit == nil {
		t.Fatalf("claim failed: %v", err)
	}
	return *claim.Permit
}

func TestRestorePermanentlyFencesBothBranches(t *testing.T) {
	ctx := context.Background()
	now := testTime
	dir := t.TempDir()
	path, snapshot := filepath.Join(dir, "broker.db"), filepath.Join(dir, "restored.db")
	s := openTest(t, path, &now)
	defer s.Close()
	c, other := fixture(t, "first"), fixture(t, "second")
	activate(t, s, c, now)
	activate(t, s, other, now)
	request := rotation(t, s, c, authproto.Random(), 0, now)
	closeRequest := terminalRequest(t, s, request, now)
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, snapshot); err != nil {
		t.Fatal(err)
	}
	waiting := claimPermit(t, s, request)
	inFlight := claimPermit(t, s, rotation(t, s, other, authproto.Random(), 0, now))
	sealed := prepareResult(t, s, inFlight, sealedFixture("already sent", now))
	pathToAuthority := testAuthority(t, path)
	if restored, err := OpenLocal(ctx, snapshot, pathToAuthority); !errors.Is(err, ErrFenced) || restored != nil {
		t.Fatalf("pre-claim restore was admitted: %v", err)
	}
	// Even an existing process with the other branch and a valid permit is
	// blocked. The mismatched branch cannot reuse its pre-claim nonce either.
	if err := s.Dispatch(ctx, waiting, func(context.Context) { t.Error("fenced worker reached egress") }); !errors.Is(err, ErrFenced) {
		t.Fatalf("existing worker was not fenced from egress: %v", err)
	}
	if err := s.Commit(ctx, inFlight, sealed); !errors.Is(err, ErrFenced) {
		t.Fatalf("existing worker was not fenced from commit: %v", err)
	}
	if got, err := s.Terminal(ctx, closeRequest); !errors.Is(err, ErrFenced) || got.Reason != "" {
		t.Fatalf("fenced store produced terminal proof: %v", err)
	}
	if reopened, err := OpenLocal(ctx, path, pathToAuthority); !errors.Is(err, ErrFenced) || reopened != nil {
		t.Fatalf("matching branch cleared the fence after restart: %v", err)
	}
	restored, err := openPair(snapshot, pathToAuthority)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if claim, err := restored.Claim(ctx, request); !errors.Is(err, ErrFenced) || claim.Permit != nil {
		t.Fatalf("restored nonce obtained dispatch authority: %v", err)
	}
}

func TestCommitChecksDeadlineAtFinalUpdate(t *testing.T) {
	ctx := context.Background()
	now := testTime
	s := openTest(t, filepath.Join(t.TempDir(), "broker.db"), &now)
	defer s.Close()
	c := fixture(t, "account")
	activate(t, s, c, now)
	p := claimPermit(t, s, rotation(t, s, c, authproto.Random(), 0, now))
	sealed := prepareResult(t, s, p, sealedFixture("late", now))
	samples := 0
	s.now = func() int64 {
		samples++
		if samples == 1 {
			return testTime + dispatchLifetime - 1
		}
		return testTime + dispatchLifetime
	}
	if err := s.Commit(ctx, p, sealed); !errors.Is(err, ErrConflict) || samples < 2 {
		t.Fatalf("final update did not reject an elapsed deadline: samples=%d error=%v", samples, err)
	}
	if c, err := s.Connection(ctx, c.ConnectionID); err != nil || c.Generation != 0 {
		t.Fatalf("failed commit advanced the generation: %v", err)
	}
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM fingerprints WHERE fingerprint=?)`, sealed.Fingerprint[:]).Scan(&exists); err != nil || exists {
		t.Fatalf("failed commit reserved the replacement fingerprint: %v", err)
	}
}

func TestRecoveryReturnsExactSealedDeadlineOncePerNonce(t *testing.T) {
	ctx := context.Background()
	now := testTime
	path := filepath.Join(t.TempDir(), "broker.db")
	a, b := openTest(t, path, &now), openTest(t, path, &now)
	defer a.Close()
	defer b.Close()
	c := fixture(t, "account")
	activate(t, a, c, now)
	req := rotation(t, a, c, authproto.Random(), 0, now)
	p := claimPermit(t, a, req)
	sealed := prepareResult(t, a, p, sealedFixture("recovery", now))
	if err := b.Dispatch(ctx, p, func(context.Context) { t.Error("spent permit entered egress twice") }); !errors.Is(err, ErrConflict) {
		t.Fatalf("dispatch permit replay was not refused: %v", err)
	}
	now++
	if again, err := b.PrepareSeal(ctx, p); err != nil || again != sealed.RecoveryExpires {
		t.Fatalf("prepare changed the reserved expiry: %d, %v", again, err)
	}
	wrong := sealed
	wrong.RecoveryExpires++
	if err := a.Commit(ctx, p, wrong); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong authenticated expiry was accepted: %v", err)
	}
	// Model the expiry authenticated by the sealer without introducing HPKE.
	sealed.Ciphertext = binary.BigEndian.AppendUint64(sealed.Ciphertext, uint64(sealed.RecoveryExpires))
	if err := a.Commit(ctx, p, sealed); err != nil {
		t.Fatal(err)
	}
	recoverScope := scope(c, req.OperationID, 0, RecoverAction)
	single := proof(t, a, recoverScope, now)
	type outcome struct {
		result Recovery
		err    error
	}
	results := make(chan outcome, 2)
	for _, store := range []*Local{a, b} {
		go func() {
			got, err := store.Recover(ctx, single, req.LeaseRef)
			results <- outcome{got, err}
		}()
	}
	win, replay := <-results, <-results
	if win.err != nil {
		win, replay = replay, win
	}
	payload := win.result.Payload
	if win.err != nil || payload == nil || !errors.Is(replay.err, ErrReplay) || replay.result.Payload != nil {
		t.Fatalf("recovery race did not produce exactly one payload: %v, %v", win.err, replay.err)
	}
	if !bytes.Equal(payload.Ciphertext, sealed.Ciphertext) || payload.EncapsulatedKey != sealed.EncapsulatedKey ||
		payload.SenderKeyID != req.SenderKeyID || win.result.RecoveryExpires != int64(binary.BigEndian.Uint64(payload.Ciphertext[len(payload.Ciphertext)-8:])) {
		t.Fatal("recovery did not preserve the sealed bytes, sender pin, and exact expiry")
	}
	// A duplicate claim is metadata-only, regardless of payload eligibility.
	req.Proof = proof(t, b, req.Scope, now)
	if got, err := b.Claim(ctx, req); err != nil || got.Permit != nil || got.State != Committed {
		t.Fatalf("duplicate claim did not return metadata only: %v", err)
	}
	if err := a.Acknowledge(ctx, proof(t, a, scope(c, req.OperationID, 0, AckAction), now), req.LeaseRef, sealed.Receipt); err != nil {
		t.Fatal(err)
	}
	if got, err := b.Recover(ctx, proof(t, a, recoverScope, now), req.LeaseRef); err != nil || got.State != Acknowledged || got.Payload == nil {
		t.Fatalf("ACK prematurely removed the payload: %v", err)
	}
	c.Fingerprint = sealed.Fingerprint
	_ = claimPermit(t, b, rotation(t, a, c, authproto.Random(), 1, now))
	if got, err := a.Recover(ctx, proof(t, b, recoverScope, now), req.LeaseRef); !errors.Is(err, ErrConflict) || got.Payload != nil {
		t.Fatalf("superseded operation returned a payload: %v", err)
	}
}
