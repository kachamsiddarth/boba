package credentials

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"boba/internal/authproto"
)

type fakeOperationProtection struct {
	opens int
	fail  bool
	big   bool
}

func (p *fakeOperationProtection) protect(plain, entropy []byte) ([]byte, error) {
	if p.big {
		return make([]byte, maxBlob+1), nil
	}
	data := append([]byte(nil), entropy...)
	for _, b := range plain {
		data = append(data, b^0xa5)
	}
	return data, nil
}

func (p *fakeOperationProtection) unprotect(sealed, entropy []byte) ([]byte, error) {
	p.opens++
	if p.fail || !bytes.HasPrefix(sealed, entropy) {
		return nil, errors.New("untrusted provider diagnostic")
	}
	plain := append([]byte(nil), sealed[len(entropy):]...)
	for i := range plain {
		plain[i] ^= 0xa5
	}
	return plain, nil
}

func operationFixture(t *testing.T, s *Store, id ProfileID) (OperationKeyBinding, OperationKeyCandidate) {
	t.Helper()
	p := setupProfile(t, s, id)
	p.ConnectionID = authproto.Random()
	if err := s.WithProfile(context.Background(), id, func(edit *Edit) error {
		edit.Replace(p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	candidate, err := s.NewOperationKey()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(candidate.Discard)
	op, public := candidate.Identity()
	return OperationKeyBinding{Profile: id, AppID: "project-app", ConnectionID: p.ConnectionID,
		OperationID: op, ExpectedGeneration: p.Generation, RecipientPublic: public,
		RetainUntil: time.Now().Add(25 * time.Hour).Unix()}, candidate
}

func TestOperationKeyRecordAndTarget(t *testing.T) {
	s, _, _ := testStore()
	s.protector = &fakeOperationProtection{}
	b, candidate := operationFixture(t, s, fixtureID)
	plain := encodeOperationKey(b, candidate.material.raw[:])
	defer clear(plain)
	if key, err := decodeOperationKey(plain, b); err != nil {
		t.Fatal(err)
	} else if pub, err := key.PublicKey(); err != nil || pub != b.RecipientPublic {
		t.Fatal("record did not round-trip")
	}
	corrupt := map[string]func([]byte) []byte{
		"version":          func(data []byte) []byte { data[4]++; return data },
		"truncation":       func(data []byte) []byte { return data[:len(data)-1] },
		"oversize":         func([]byte) []byte { return make([]byte, maxOperationRecord+1) },
		"field length":     func(data []byte) []byte { data[len(operationKeyVersion)] = 255; return data },
		"trailing data":    func(data []byte) []byte { return append(data, 0) },
		"private mismatch": func(data []byte) []byte { data[len(data)-16] ^= 1; return data },
	}
	for name, mutate := range corrupt {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeOperationKey(mutate(bytes.Clone(plain)), b); !errors.Is(err, ErrOperationKeyCorrupt) {
				t.Fatalf("accepted invalid record: %v", err)
			}
		})
	}
	for _, modify := range []func(*OperationKeyBinding){
		func(a *OperationKeyBinding) { a.Profile.Name = "another" },
		func(a *OperationKeyBinding) { a.AppID = "custom-app" },
		func(a *OperationKeyBinding) { a.ConnectionID = authproto.Random() },
		func(a *OperationKeyBinding) { a.OperationID = authproto.Random() },
		func(a *OperationKeyBinding) { a.ExpectedGeneration++ },
		func(a *OperationKeyBinding) { a.RecipientPublic[0] ^= 1 },
		func(a *OperationKeyBinding) { a.RetainUntil++ },
	} {
		other := b
		modify(&other)
		if _, err := decodeOperationKey(plain, other); !errors.Is(err, ErrOperationKeyCorrupt) {
			t.Fatal("accepted mismatched binding")
		}
	}
	a := b
	a.Profile.Name, a.Profile.Service = "", "GITHUB"
	c, err := a.canonical()
	name, targetErr := target(b.Profile)
	if err != nil || targetErr != nil || c.target() != b.target() || c.target() == name {
		t.Fatal("incorrect target normalization or namespace")
	}
	for _, modify := range []func(*OperationKeyBinding){
		func(a *OperationKeyBinding) { a.Profile.Name = "second" },
		func(a *OperationKeyBinding) {
			a.AppID, a.Profile.Registration = "another-app", "github.com/another-app"
		},
		func(a *OperationKeyBinding) { a.ConnectionID = authproto.Random() },
		func(a *OperationKeyBinding) { a.OperationID = authproto.Random() },
		func(a *OperationKeyBinding) { a.ExpectedGeneration++ },
	} {
		other := b
		modify(&other)
		if other.target() == b.target() {
			t.Fatal("identity field not bound to target")
		}
	}
	for _, modify := range []func(*OperationKeyBinding){
		func(a *OperationKeyBinding) { a.ConnectionID = "invalid" },
		func(a *OperationKeyBinding) { a.ExpectedGeneration = ^uint64(0) },
		func(a *OperationKeyBinding) { a.RetainUntil = 0 },
	} {
		other := b
		modify(&other)
		if _, err := other.canonical(); !errors.Is(err, ErrOperationKeyInvalid) {
			t.Fatal("accepted invalid binding")
		}
	}
	if got := fmt.Sprintf("%+v", candidate); got != "[operation key redacted]" {
		t.Fatal("candidate did not redact output")
	}
}

func TestOperationKeyStorageLifecycle(t *testing.T) {
	ctx := context.Background()
	s, vault, _ := testStore()
	protection := &fakeOperationProtection{}
	s.protector = protection
	b, candidate := operationFixture(t, s, fixtureID)
	other := *s
	results := make(chan error, 2)
	for _, instance := range []*Store{s, &other} {
		go func() { results <- instance.CreateOperationKey(ctx, b, candidate) }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrOperationKeyInvalid) {
		t.Fatalf("candidate was not consumed exactly once: %v, %v", first, second)
	}
	if exists, err := other.OperationKeyExists(ctx, b); err != nil || !exists || protection.opens != 0 {
		t.Fatal("existence check unprotected the entry or failed to find it")
	}
	if key, err := other.LoadOperationKey(ctx, b); err != nil {
		t.Fatal(err)
	} else if pub, err := key.PublicKey(); err != nil || pub != b.RecipientPublic {
		t.Fatal("incorrect persisted key")
	}
	wrong := b
	wrong.RetainUntil++
	if _, err := other.LoadOperationKey(ctx, wrong); !errors.Is(err, ErrOperationKeyCorrupt) {
		t.Fatal("accepted mismatched retention metadata")
	}
	if err := other.DeleteOperationKey(ctx, b, nil); !errors.Is(err, ErrUpdateAborted) {
		t.Fatalf("deleted without authorization: %v", err)
	}
	protection.fail = true
	if _, err := other.LoadOperationKey(ctx, b); !errors.Is(err, ErrOperationProtection) {
		t.Fatal("unprotect failure was not sanitized")
	}
	protection.fail = false
	if err := s.WithProfile(ctx, b.Profile, func(edit *Edit) error {
		p, err := edit.Current()
		if err != nil {
			return err
		}
		p.Generation++
		edit.Replace(p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stale := func(p Profile, err error) bool { return err == nil && p.Generation == b.ExpectedGeneration }
	if err := other.DeleteOperationKey(ctx, b, stale); !errors.Is(err, ErrUpdateAborted) {
		t.Fatalf("stale profile authorized deletion: %v", err)
	}
	authorize := func(p Profile, err error) bool { return err == nil && p.Generation == b.ExpectedGeneration+1 }
	for range 2 {
		if err := other.DeleteOperationKey(ctx, b, authorize); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := other.LoadOperationKey(ctx, b); !errors.Is(err, ErrOperationKeyMissing) {
		t.Fatal("missing key was regenerated")
	}
	name, _ := target(b.Profile)
	if _, err := vault.read(name); err != nil {
		t.Fatal("operation-key deletion damaged token profile")
	}
}

type unreadableOperationVault struct{ vault }

func (v unreadableOperationVault) read(name string) ([]byte, error) {
	return nil, errors.New("unexpected vault diagnostic")
}

func TestOperationKeyBlobLimitsAndUnsupportedBackend(t *testing.T) {
	ctx := context.Background()
	s, vault, _ := testStore()
	s.protector = &fakeOperationProtection{big: true}
	b, candidate := operationFixture(t, s, fixtureID)
	if err := s.CreateOperationKey(ctx, b, candidate); !errors.Is(err, ErrOperationKeySize) {
		t.Fatalf("wrong size error: %v", err)
	}
	if _, err := vault.read(b.target()); !errors.Is(err, ErrNotFound) {
		t.Fatal("oversized blob reached credential vault")
	}
	if err := vault.replace(b.target(), make([]byte, maxBlob+1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadOperationKey(ctx, b); !errors.Is(err, ErrOperationKeyCorrupt) {
		t.Fatalf("accepted oversized vault entry: %v", err)
	}
	s.vault = unreadableOperationVault{vault}
	if _, err := s.OperationKeyExists(ctx, b); !errors.Is(err, ErrVaultUnavailable) {
		t.Fatalf("vault failure was not sanitized: %v", err)
	}
	var unsupported *Store
	if _, err := unsupported.NewOperationKey(); !errors.Is(err, ErrUnsupported) {
		t.Fatal("unsupported key generation succeeded")
	}
	if _, err := unsupported.LoadOperationKey(ctx, b); !errors.Is(err, ErrUnsupported) {
		t.Fatal("unsupported key retrieval succeeded")
	}
}

func TestOperationKeyCreationPreservesExistingVaultRecord(t *testing.T) {
	ctx := context.Background()
	s, vault, _ := testStore()
	protection := &fakeOperationProtection{}
	s.protector = protection
	b, candidate := operationFixture(t, s, fixtureID)
	plain := encodeOperationKey(b, candidate.material.raw[:])
	defer clear(plain)
	name := b.target()
	protected, err := protection.protect(plain, []byte(name))
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.replace(name, protected); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateOperationKey(ctx, b, candidate); !errors.Is(err, ErrOperationKeyExists) {
		t.Fatalf("creation did not refuse an existing entry: %v", err)
	}
	if got, err := vault.read(name); err != nil || !bytes.Equal(got, protected) {
		t.Fatalf("existing entry changed: %v", err)
	}
}
