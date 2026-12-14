package credentials

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"testing"

	"boba/internal/authproto"
)

type memoryVault struct {
	mu              sync.Mutex
	records         map[string][]byte
	writeErr        error
	commitOnFailure bool
}

func (v *memoryVault) read(key string) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	record, ok := v.records[key]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), record...), nil
}

func (v *memoryVault) replace(key string, record []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.writeErr == nil || v.commitOnFailure {
		v.records[key] = append([]byte(nil), record...)
	}
	return v.writeErr
}

func (v *memoryVault) delete(key string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.records, key)
	return nil
}

type memoryKeys map[KeyRef]*ecdsa.PrivateKey

func (k memoryKeys) create(ref KeyRef) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err == nil {
		k[ref] = key
	}
	return err
}

func (k memoryKeys) public(ref KeyRef) (*ecdsa.PublicKey, error) {
	if key := k[ref]; key != nil {
		return &key.PublicKey, nil
	}
	return nil, ErrKeyNotFound
}

func (k memoryKeys) sign(ref KeyRef, digest []byte) ([]byte, error) {
	if key := k[ref]; key != nil {
		return ecdsa.SignASN1(rand.Reader, key, digest)
	}
	return nil, ErrKeyNotFound
}

func (k memoryKeys) delete(ref KeyRef) error { delete(k, ref); return nil }

func testStore() (*Store, *memoryVault, memoryKeys) {
	v := &memoryVault{records: make(map[string][]byte)}
	keys := make(memoryKeys)
	var locks sync.Map
	lock := func(ctx context.Context, target string, f func() error) error {
		entry, _ := locks.LoadOrStore(target, make(chan struct{}, 1))
		queue := entry.(chan struct{})
		select {
		case queue <- struct{}{}:
			defer func() { <-queue }()
			return f()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return &Store{vault: v, keys: keys, lock: lock}, v, keys
}

func setupProfile(t *testing.T, store *Store, id ProfileID) Profile {
	t.Helper()
	p := sampleProfile()
	err := store.WithProfile(context.Background(), id, func(edit *Edit) error {
		key, err := edit.CreateSigningKey()
		if err != nil {
			return err
		}
		p.SigningKey = key.Reference()
		edit.Replace(p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

var fixtureID = ProfileID{"github", "github.com/project-app", "default"}

func TestEnrollmentConnectPreservesAnotherConnection(t *testing.T) {
	ctx := context.Background()
	s, _, keys := testStore()
	original := setupProfile(t, s, fixtureID)
	for _, account := range []string{original.AccountID, "789"} {
		err := s.ConnectProfile(ctx, func(key SigningKey) (ProfileID, Profile, error) {
			pub, err := key.PublicKey(ctx)
			if err != nil {
				return ProfileID{}, Profile{}, err
			}
			public, err := authproto.NewPublicKey(pub)
			if err != nil {
				return ProfileID{}, Profile{}, err
			}
			p := original
			p.AccountID, p.ConnectionID, p.Generation = account, authproto.Random(), 0
			p.Enrollment = &Enrollment{AppID: "project-app", KeyID: public.ID(), EnrollmentGrant: authproto.EnrollmentGrant{
				Origin: "https://broker.example", Receipt: authproto.Random(), ID: authproto.Random(),
				ProtocolKey: authproto.Random(), Expires: 2_000_000_000}}
			return fixtureID, p, nil
		})
		want := ErrConnectionMismatch
		if account != original.AccountID {
			want = ErrAccountMismatch
		}
		if !errors.Is(err, want) {
			t.Fatalf("accepted a replacement connection: %v", err)
		}
		if current, err := s.Read(ctx, fixtureID); err != nil || current.ConnectionID != original.ConnectionID ||
			current.SigningKey != original.SigningKey || current.Enrollment != nil || len(keys) != 1 {
			t.Fatal("existing credential profile changed")
		}
	}
}

func TestConnectProfileCommitsBoundKeyOrPreservesExisting(t *testing.T) {
	ctx := context.Background()
	store, vault, keys := testStore()
	connect := func(id string) error {
		return store.ConnectProfile(ctx, func(key SigningKey) (ProfileID, Profile, error) {
			profile := sampleProfile()
			profile.AccountID = id
			if _, err := key.PublicKey(ctx); err != nil {
				return ProfileID{}, Profile{}, err
			}
			return fixtureID, profile, nil
		})
	}
	if err := connect("123"); err != nil {
		t.Fatal(err)
	}
	first, err := store.Read(ctx, fixtureID)
	if err != nil || keys[first.SigningKey] == nil || len(keys) != 1 {
		t.Fatal("connected profile was not committed with its generated key")
	}
	if err := connect("456"); !errors.Is(err, ErrAccountMismatch) || len(keys) != 1 {
		t.Fatal("replacing a different account did not abort and clean up the staged key")
	}
	vault.writeErr = errors.New("private vault fixture")
	if err := connect("123"); !errors.Is(err, ErrVaultUnavailable) || len(keys) != 1 {
		t.Fatal("failed vault replacement did not abort and clean up the staged key")
	}
	final, err := store.Read(ctx, fixtureID)
	if err != nil || final.AccountID != first.AccountID || final.SigningKey != first.SigningKey {
		t.Fatal("failed connection replaced the previous profile")
	}
}

func TestProfileIsolationAndMissingKeys(t *testing.T) {
	ctx := context.Background()
	s, v, keys := testStore()
	if _, err := s.Read(ctx, fixtureID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	saved := setupProfile(t, s, fixtureID)
	for _, id := range []ProfileID{
		{"github", "github.com/project-app", "other"},
		{"github", "github.com/PROJECT-app", "default"},
		{"other", "github.com/project-app", "default"},
	} {
		if _, err := s.Read(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	if p, err := s.Read(ctx, ProfileID{"GitHub", fixtureID.Registration, ""}); err != nil || p.SigningKey != saved.SigningKey {
		t.Fatal("normalized default profile is missing")
	}
	delete(keys, saved.SigningKey)
	if _, err := s.Read(ctx, fixtureID); !errors.Is(err, ErrKeyNotFound) {
		t.Fatal(err)
	}
	if _, err := s.OpenSigningKey(ctx, saved.SigningKey); !errors.Is(err, ErrKeyNotFound) {
		t.Fatal(err)
	}
	if err := s.WithProfile(ctx, fixtureID, func(edit *Edit) error { edit.Delete(); return nil }); err != nil {
		t.Fatal(err)
	}
	name, _ := target(fixtureID)
	if err := v.replace(name, []byte("broken record")); err != nil {
		t.Fatal(err)
	}
	if err := s.WithProfile(ctx, fixtureID, func(edit *Edit) error {
		if _, err := edit.Current(); !errors.Is(err, ErrCorrupt) {
			t.Fatal(err)
		}
		edit.Delete()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(ctx, fixtureID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestConnectAndDeleteSecondProfilePreservesDefault(t *testing.T) {
	ctx := context.Background()
	store, _, _ := testStore()
	original := setupProfile(t, store, fixtureID)
	work := fixtureID
	work.Name = "work"
	if err := store.ConnectProfile(ctx, func(SigningKey) (ProfileID, Profile, error) {
		profile := sampleProfile()
		profile.AccountID, profile.AccountLogin = "79", "second-account"
		profile.AccessToken = "a-different-access-token"
		return work, profile, nil
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Read(ctx, work)
	if err != nil || saved.AccountID != "79" || saved.SigningKey == original.SigningKey {
		t.Fatalf("second account was not stored with an independent key: %v", err)
	}
	assertDefault := func() {
		t.Helper()
		current, err := store.Read(ctx, fixtureID)
		if err != nil || current.AccountID != original.AccountID || current.SigningKey != original.SigningKey || current.AccessToken != original.AccessToken {
			t.Fatal("the default credential changed")
		}
	}
	assertDefault()
	if err := store.Delete(ctx, work); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Read(ctx, work); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the named profile was not removed: %v", err)
	}
	assertDefault()
}

func TestFailedUpdatePreservesPriorProfile(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		abort, writesDespiteError bool
	}{
		{"aborted callback", true, false},
		{"failed write", false, false},
		{"ambiguous write preserves referenced key", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, v, keys := testStore()
			old := setupProfile(t, s, fixtureID)
			var newKey KeyRef
			if !tc.abort {
				v.writeErr = errors.New("fixture-private-error")
			}
			v.commitOnFailure = tc.writesDespiteError
			err := s.WithProfile(ctx, fixtureID, func(edit *Edit) error {
				p, err := edit.Current()
				if err != nil {
					return err
				}
				key, err := edit.CreateSigningKey()
				if err != nil {
					return err
				}
				newKey = key.Reference()
				p.SigningKey = newKey
				p.Generation++
				edit.Replace(p)
				if tc.abort {
					return errors.New("fixture-private-error")
				}
				return nil
			})
			if err == nil || strings.Contains(err.Error(), "fixture-private-error") {
				t.Fatalf("unsafe error: %v", err)
			}
			current, err := s.Read(ctx, fixtureID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.writesDespiteError {
				if current.SigningKey != newKey || keys[newKey] == nil {
					t.Fatal("referenced key deleted after ambiguous write")
				}
			} else if current.SigningKey != old.SigningKey || current.Generation != old.Generation || keys[newKey] != nil {
				t.Fatal("failed update changed the old profile or left an unreferenced staged key")
			}
			if keys[old.SigningKey] == nil {
				t.Fatal("existing key was removed")
			}
		})
	}
}

func TestConcurrentProfileEditsReread(t *testing.T) {
	ctx := context.Background()
	s, _, _ := testStore()
	saved := setupProfile(t, s, fixtureID)
	var pending sync.WaitGroup
	for range 20 {
		pending.Go(func() {
			err := s.WithProfile(ctx, fixtureID, func(edit *Edit) error {
				p, err := edit.Current()
				if err != nil {
					return err
				}
				p.Generation++
				edit.Replace(p)
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	pending.Wait()
	got, err := s.Read(ctx, fixtureID)
	if err != nil || got.Generation != saved.Generation+20 {
		t.Fatal("concurrent update did not see latest committed state")
	}
}
