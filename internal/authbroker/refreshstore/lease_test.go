package refreshstore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"boba/internal/authproto"
)

func terminalRequest(t *testing.T, s Store, rotate Rotate, now int64) TerminalRequest {
	t.Helper()
	scope := rotate.Scope
	scope.Action = TerminalAction
	return TerminalRequest{Proof: proof(t, s, scope, now), LeaseRef: rotate.LeaseRef}
}

func TestLeaseImmutableAcrossRestartAndExclusiveClaim(t *testing.T) {
	ctx := context.Background()
	now := testTime
	path := filepath.Join(t.TempDir(), "broker.db")
	a := openTest(t, path, &now)
	defer a.Close()
	c := fixture(t, "account")
	activate(t, a, c, now)
	req := rotation(t, a, c, authproto.Random(), 0, now)
	b := openTest(t, path, &now)
	defer b.Close()
	manifest := installTestManifest(t, b, c.ClientID, c.Origin)
	leaseScope := req.Scope
	leaseScope.Action = LeaseAction
	issue := LeaseRequest{Proof: proof(t, b, leaseScope, now), Origin: c.Origin, AccountID: c.AccountID,
		Recipient: req.Recipient, Protocol: authproto.LeaseProtocolV2, SenderKeyID: manifest.senderID,
		ManifestRootEpoch: 1, ManifestRootKeyID: manifest.rootID, ManifestVersion: 1, ManifestDigest: manifest.digest}
	now += 15
	retry, err := b.IssueLease(ctx, issue)
	digest, digestErr := retry.Digest()
	if err != nil || digestErr != nil || retry.LeaseID != req.LeaseID || digest != req.LeaseDigest {
		t.Fatalf("lease changed on retry: %v / %v", err, digestErr)
	}
	issue.Proof = proof(t, b, leaseScope, now)
	for _, mutation := range []func(*LeaseRequest){
		func(r *LeaseRequest) { r.AccountID = "12345" },
		func(r *LeaseRequest) { r.Recipient = [32]byte{12} },
		func(r *LeaseRequest) { r.Origin = "https://elsewhere.example" },
	} {
		conflict := issue
		mutation(&conflict)
		if _, err := b.IssueLease(ctx, conflict); !errors.Is(err, ErrConflict) {
			t.Fatalf("accepted conflicting tuple: %v", err)
		}
	}
	req.Proof = proof(t, b, req.Scope, now)
	bad := req
	bad.LeaseDigest[0] ^= 1
	if _, err := b.Claim(ctx, bad); !errors.Is(err, ErrConflict) {
		t.Fatalf("substituted digest was admitted: %v", err)
	}
	now = testTime + authproto.LeaseClaimSeconds
	req.Proof = proof(t, b, req.Scope, now)
	if err := b.CheckRotate(ctx, req); !errors.Is(err, ErrConflict) {
		t.Fatalf("rotate validation admitted an expired lease: %v", err)
	}
	if out, err := b.Claim(ctx, req); !errors.Is(err, ErrConflict) || out.Permit != nil {
		t.Fatalf("claim admitted at the exclusive deadline: %v", err)
	}
	now--
	req.Proof = proof(t, b, req.Scope, now)
	if out, err := b.Claim(ctx, req); !errors.Is(err, ErrConflict) || out.Permit != nil {
		t.Fatalf("clock correction reopened expired lease: %v", err)
	}
}

func TestLeaseClaimVersusCloseAcrossInstances(t *testing.T) {
	ctx := context.Background()
	now := testTime
	path := filepath.Join(t.TempDir(), "broker.db")
	a, b := openTest(t, path, &now), openTest(t, path, &now)
	defer a.Close()
	defer b.Close()
	c := fixture(t, "account")
	activate(t, a, c, now)
	for range 6 {
		req := rotation(t, a, c, authproto.Random(), 0, now)
		closeReq := terminalRequest(t, b, req, now)
		start, claimErr, terminalErr := make(chan struct{}), make(chan error, 1), make(chan error, 1)
		go func() {
			<-start
			_, err := a.Claim(ctx, req)
			claimErr <- err
		}()
		go func() {
			<-start
			_, err := b.Terminal(ctx, closeReq)
			terminalErr <- err
		}()
		close(start)
		claim, terminal := <-claimErr, <-terminalErr
		switch {
		case claim == nil && errors.Is(terminal, ErrConflict):
			return
		case terminal == nil && errors.Is(claim, ErrConflict):
			if _, err := a.Terminal(ctx, closeReq); !errors.Is(err, ErrReplay) {
				t.Fatalf("accepted terminal nonce replay: %v", err)
			}
		default:
			t.Fatalf("race admitted inconsistent outcomes: claim=%v close=%v", claim, terminal)
		}
	}
}

func TestLeaseBoundsAndTerminalResults(t *testing.T) {
	ctx := context.Background()
	now := testTime
	s := openTest(t, filepath.Join(t.TempDir(), "broker.db"), &now)
	defer s.Close()
	c := fixture(t, "account")
	activate(t, s, c, now)
	rotate := rotation(t, s, c, authproto.Random(), 0, now)
	p := claimPermit(t, s, rotate)
	if err := s.Dispatch(ctx, p, func(context.Context) {}); err != nil {
		t.Fatal(err)
	}
	now = testTime + dispatchLifetime
	if _, err := s.PrepareSeal(ctx, p); !errors.Is(err, ErrConflict) {
		t.Fatalf("seal at dispatch deadline: %v", err)
	}
	got, err := s.Terminal(ctx, terminalRequest(t, s, rotate, now))
	if err != nil || got.Reason != authproto.DispatchTerminal {
		t.Fatalf("missing durable uncertainty disposition: %v", err)
	}
	now = testTime
	if err := s.Commit(ctx, p, sealedFixture("stale", now)); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal worker was restored by clock correction: %v", err)
	}

	other := fixture(t, "other")
	activate(t, s, other, now)
	request := rotation(t, s, other, authproto.Random(), 0, now)
	permit := claimPermit(t, s, request)
	sealed := prepareResult(t, s, permit, sealedFixture("valid", now))
	beyond := sealed
	beyond.RecoveryExpires = now + authproto.LeaseClaimSeconds + dispatchLifetime + recoveryLifetime + 1
	if err := s.Commit(ctx, permit, beyond); !errors.Is(err, ErrConflict) {
		t.Fatalf("overlong recovery result was committed: %v", err)
	}
	if err := s.Commit(ctx, permit, sealed); err != nil {
		t.Fatal(err)
	}
	ack := permit.Scope
	ack.Action = AckAction
	if err := s.Acknowledge(ctx, proof(t, s, ack, now), request.LeaseRef, sealed.Receipt); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Terminal(ctx, terminalRequest(t, s, request, now)); !errors.Is(err, ErrConflict) || got.Reason != "" {
		t.Fatalf("ACK authorized early deletion: %v", err)
	}
	now = sealed.RecoveryExpires
	if got, err := s.Terminal(ctx, terminalRequest(t, s, request, now)); err != nil || got.Reason != authproto.PayloadIneligible {
		t.Fatalf("expiration at exact deadline was not final: %v", err)
	}
	now--
	if got, err := s.Terminal(ctx, terminalRequest(t, s, request, now)); err != nil || got.Reason != authproto.PayloadIneligible {
		t.Fatalf("clock correction prevented proof of durable payload retirement: %v", err)
	}
	recoverScope := permit.Scope
	recoverScope.Action = RecoverAction
	if got, err := s.Recover(ctx, proof(t, s, recoverScope, now), request.LeaseRef); err != nil || got.Payload != nil {
		t.Fatalf("clock correction revived the payload: %v", err)
	}
}

func TestTerminalPermanentlyRetiresSupersededPayload(t *testing.T) {
	ctx := context.Background()
	now := testTime
	s := openTest(t, filepath.Join(t.TempDir(), "broker.db"), &now)
	defer s.Close()
	c := fixture(t, "account")
	activate(t, s, c, now)
	first := rotation(t, s, c, authproto.Random(), 0, now)
	permit := claimPermit(t, s, first)
	result := prepareResult(t, s, permit, sealedFixture("first", now))
	if err := s.Commit(ctx, permit, result); err != nil {
		t.Fatal(err)
	}
	ack := permit.Scope
	ack.Action = AckAction
	if err := s.Acknowledge(ctx, proof(t, s, ack, now), first.LeaseRef, result.Receipt); err != nil {
		t.Fatal(err)
	}
	c.Fingerprint = result.Fingerprint
	claimPermit(t, s, rotation(t, s, c, authproto.Random(), 1, now))
	if got, err := s.Terminal(ctx, terminalRequest(t, s, first, now)); err != nil || got.Reason != authproto.PayloadIneligible {
		t.Fatalf("supersession did not yield terminal proof: %v", err)
	}
	var retained bool
	if err := s.db.QueryRowContext(ctx, `SELECT ciphertext IS NOT NULL FROM operations WHERE id=?`, first.OperationID).
		Scan(&retained); err != nil || retained {
		t.Fatalf("terminal proof left a recoverable payload: %v", err)
	}
}
