package credentials

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

const (
	operationKeyNamespace = "Boba/operation-keys/v1/"
	operationKeyVersion   = "BORK\x01"
	operationKeyVersion2  = "BORK\x02"
	maxOperationRecord    = 2048
)

var (
	ErrOperationKeyInvalid = errors.New("invalid recovery key binding")
	ErrOperationKeyCorrupt = errors.New("invalid stored recovery key")
	ErrOperationKeyMissing = errors.New("recovery key was not found")
	ErrOperationKeyExists  = errors.New("recovery key already exists")
	ErrOperationProtection = errors.New("Windows DPAPI could not protect or open the recovery key")
	ErrOperationKeySize    = errors.New("protected recovery key exceeds the credential vault limit")
)

type operationKeyProtector interface {
	protect(plaintext, entropy []byte) ([]byte, error)
	unprotect(ciphertext, entropy []byte) ([]byte, error)
}

// OperationKeyBinding comes from trusted local operation state. RetainUntil is a
// Unix-second retention bound, never a local authorization to delete the key.
type OperationKeyBinding struct {
	Pin                              OperationPin
	Profile                          ProfileID
	AppID, ConnectionID, OperationID string
	ExpectedGeneration               uint64
	RecipientPublic                  [32]byte
	RetainUntil                      int64
}

// OperationKeyCandidate owns a fresh key until creation is attempted or it is
// discarded. Copying a candidate shares its one-shot state.
type OperationKeyCandidate struct{ material *operationKeyMaterial }

func (p PendingRefresh) Binding() OperationKeyBinding {
	t := p.Pin.Trust
	return OperationKeyBinding{Profile: t.Profile, AppID: t.Root.ClientID, ConnectionID: t.ConnectionID,
		OperationID: p.OperationID, ExpectedGeneration: p.ExpectedGeneration, RecipientPublic: p.RecipientPublic,
		RetainUntil: p.RetainUntil, Pin: p.Pin}
}

type operationKeyMaterial struct {
	operation string
	public    [32]byte
	mutex     sync.Mutex
	used      bool
	raw       [32]byte
}

func (OperationKeyCandidate) Format(w fmt.State, _ rune) {
	_, _ = io.WriteString(w, "[operation key redacted]")
}
func (OperationKeyCandidate) LogValue() slog.Value {
	return slog.StringValue("[operation key redacted]")
}
func (OperationKeyCandidate) MarshalJSON() ([]byte, error) { return nil, ErrOperationKeyInvalid }

// NewOperationKey creates material for a new operation, before lease issuance.
// Its randomly chosen operation ID cannot be supplied by a caller on retry.
func (s *Store) NewOperationKey() (OperationKeyCandidate, error) {
	if s == nil || s.protector == nil {
		return OperationKeyCandidate{}, ErrUnsupported
	}
	m := &operationKeyMaterial{operation: authproto.Random()}
	rand.Read(m.raw[:])
	key, err := recovery.ImportPrivateKey(m.raw[:])
	if err != nil {
		clear(m.raw[:])
		return OperationKeyCandidate{}, ErrOperationKeyInvalid
	}
	m.public, err = key.PublicKey()
	if err != nil {
		clear(m.raw[:])
		return OperationKeyCandidate{}, ErrOperationKeyInvalid
	}
	return OperationKeyCandidate{material: m}, nil
}

func (c OperationKeyCandidate) Identity() (string, [32]byte) {
	if c.material == nil {
		return "", [32]byte{}
	}
	return c.material.operation, c.material.public
}

func (c OperationKeyCandidate) Discard() {
	if c.material != nil {
		c.material.mutex.Lock()
		defer c.material.mutex.Unlock()
		clear(c.material.raw[:])
		c.material.used = true
	}
}

func (b OperationKeyBinding) canonical() (OperationKeyBinding, error) {
	if b.Profile.Name == "" {
		b.Profile.Name = "default"
	}
	b.Profile.Name = strings.ToLower(b.Profile.Name)
	b.Profile.Service = strings.ToLower(b.Profile.Service)
	if b.Profile.Service != "github" || b.Profile.Registration != authproto.GitHubRegistration(b.AppID) ||
		!ValidProfileName(b.Profile.Name) || !authproto.ValidGitHubClientID(b.AppID) ||
		!authproto.Valid(b.ConnectionID) || !authproto.Valid(b.OperationID) ||
		b.ExpectedGeneration == ^uint64(0) || b.RetainUntil <= 0 || b.RetainUntil > 253402300799 {
		return OperationKeyBinding{}, ErrOperationKeyInvalid
	}
	if _, err := recovery.SenderKeyID(b.RecipientPublic[:]); err != nil {
		return OperationKeyBinding{}, ErrOperationKeyInvalid
	}
	if b.Pin != (OperationPin{}) {
		recipient, _ := recovery.SenderKeyID(b.RecipientPublic[:])
		bound := b.Pin.LeaseDigest != ""
		maxRecovery, _ := strconv.ParseInt(b.Pin.Lease.MaxRecoveryExpires, 10, 64)
		if !b.Pin.valid(bound) || b.Pin.Trust.Profile != b.Profile || b.Pin.Trust.Root.ClientID != b.AppID ||
			b.Pin.Trust.ConnectionID != b.ConnectionID || b.Pin.OperationID != b.OperationID ||
			b.Pin.Generation != b.ExpectedGeneration || b.Pin.RecipientKeyID != recipient ||
			(bound && b.RetainUntil < maxRecovery) {
			return OperationKeyBinding{}, ErrOperationKeyInvalid
		}
	}
	return b, nil
}

func (b OperationKeyBinding) identityBytes(data []byte) []byte {
	for _, field := range []string{b.Profile.Service, b.Profile.Registration, b.Profile.Name, b.AppID, b.ConnectionID, b.OperationID} {
		data = appendField(data, field)
	}
	return binary.BigEndian.AppendUint64(data, b.ExpectedGeneration)
}

func (b OperationKeyBinding) target() string {
	hash := sha256.Sum256(b.identityBytes([]byte(operationKeyNamespace)))
	return operationKeyNamespace + hex.EncodeToString(hash[:])
}

func encodeOperationKey(b OperationKeyBinding, raw []byte) []byte {
	version := operationKeyVersion
	if b.Pin != (OperationPin{}) {
		version = operationKeyVersion2
	}
	data := b.identityBytes(append(make([]byte, 0, maxOperationRecord), version...))
	data = append(data, b.RecipientPublic[:]...)
	data = binary.BigEndian.AppendUint64(data, uint64(b.RetainUntil))
	if b.Pin != (OperationPin{}) {
		data = appendField(data, encodePin(b.Pin))
	}
	return append(data, raw...)
}

func decodeOperationKey(data []byte, expected OperationKeyBinding) (recovery.PrivateKey, error) {
	v2 := bytes.HasPrefix(data, []byte(operationKeyVersion2))
	if len(data) > maxOperationRecord || (!v2 && !bytes.HasPrefix(data, []byte(operationKeyVersion))) {
		return recovery.PrivateKey{}, ErrOperationKeyCorrupt
	}
	r := recordReader{data: data[len(operationKeyVersion):]}
	got := OperationKeyBinding{Profile: ProfileID{r.field(), r.field(), r.field()}, AppID: r.field(),
		ConnectionID: r.field(), OperationID: r.field(), ExpectedGeneration: r.number()}
	copy(got.RecipientPublic[:], r.take(32))
	got.RetainUntil = int64(r.number())
	if v2 && !decodePin(r.field(), &got.Pin) {
		return recovery.PrivateKey{}, ErrOperationKeyCorrupt
	}
	raw := r.take(32)
	if r.invalid || len(r.data) != 0 || got != expected {
		return recovery.PrivateKey{}, ErrOperationKeyCorrupt
	}
	key, err := recovery.ImportPrivateKey(raw)
	if err != nil {
		return recovery.PrivateKey{}, ErrOperationKeyCorrupt
	}
	pub, err := key.PublicKey()
	if err != nil || subtle.ConstantTimeCompare(pub[:], expected.RecipientPublic[:]) != 1 {
		return recovery.PrivateKey{}, ErrOperationKeyCorrupt
	}
	return key, nil
}

func (s *Store) withOperationKey(ctx context.Context, binding OperationKeyBinding, use func(OperationKeyBinding, string, string) error) error {
	if s == nil || s.protector == nil {
		return ErrUnsupported
	}
	b, err := binding.canonical()
	if err != nil {
		return err
	}
	name, err := target(b.Profile)
	if err != nil {
		return err
	}
	return s.lock(ctx, name, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return use(b, name, b.target())
	})
}

// CreateOperationKey consumes the candidate and never overwrites a vault entry.
// The current profile must still match and have no recorded pending refresh.
func (s *Store) CreateOperationKey(ctx context.Context, binding OperationKeyBinding, candidate OperationKeyCandidate) error {
	return s.createOperationKey(ctx, binding, candidate, time.Time{})
}

// PrepareOperation persists the key before publishing its journal while holding
// the same profile mutex. No broker lease request can precede publication.
func (s *Store) PrepareOperation(ctx context.Context, binding OperationKeyBinding, candidate OperationKeyCandidate, at time.Time) error {
	if !validTime(at) || !binding.Pin.valid(false) {
		return ErrOperationKeyInvalid
	}
	return s.createOperationKey(ctx, binding, candidate, at)
}

func (s *Store) createOperationKey(ctx context.Context, binding OperationKeyBinding, candidate OperationKeyCandidate, at time.Time) error {
	return s.withOperationKey(ctx, binding, func(b OperationKeyBinding, profile, name string) error {
		m := candidate.material
		if m == nil || m.operation != b.OperationID || m.public != b.RecipientPublic {
			return ErrOperationKeyInvalid
		}
		m.mutex.Lock()
		defer m.mutex.Unlock()
		if m.used {
			return ErrOperationKeyInvalid
		}
		m.used = true
		defer clear(m.raw[:])
		current, err := s.read(profile)
		if err != nil {
			return err
		}
		if current.ConnectionID != b.ConnectionID || current.Generation != b.ExpectedGeneration || current.Pending != nil {
			return ErrOperationKeyInvalid
		}
		if current.Trust != nil && b.Pin == (OperationPin{}) {
			return ErrOperationKeyInvalid
		}
		if b.Pin != (OperationPin{}) && (current.Trust == nil || *current.Trust != b.Pin.Trust) {
			return ErrOperationKeyInvalid
		}
		existing, err := s.readProtectedKey(name)
		clear(existing)
		if err == nil {
			return ErrOperationKeyExists
		}
		if !errors.Is(err, ErrOperationKeyMissing) {
			return err
		}
		plain := encodeOperationKey(b, m.raw[:])
		defer clear(plain)
		if len(plain) > maxOperationRecord {
			return ErrOperationKeySize
		}
		protected, err := s.protector.protect(plain, []byte(name))
		defer clear(protected)
		if errors.Is(err, ErrOperationKeySize) {
			return ErrOperationKeySize
		}
		if err != nil || len(protected) == 0 {
			return ErrOperationProtection
		}
		if len(protected) > maxBlob {
			return ErrOperationKeySize
		}
		if err := s.vault.replace(name, protected); err != nil {
			if at.IsZero() {
				return ErrVaultUnavailable
			}
			got, readErr := s.readProtectedKey(name)
			defer clear(got)
			if readErr != nil {
				return ErrVaultUnavailable
			}
			if _, err := s.openOperationKey(b, name, got); err != nil {
				return ErrVaultUnavailable
			}
		}
		if at.IsZero() {
			return nil
		}
		return s.publishOperation(profile, name, current, b, at)
	})
}

// RecordOperationPin publishes the journal only after checking the protected
// key and exact bound lease under the profile mutex. It never dispatches.
func (s *Store) RecordOperationPin(ctx context.Context, binding OperationKeyBinding, at time.Time) error {
	return s.withOperationKey(ctx, binding, func(b OperationKeyBinding, profile, name string) error {
		if !b.Pin.valid(b.Pin.LeaseDigest != "") || !validTime(at) {
			return ErrOperationKeyInvalid
		}
		current, err := s.read(profile)
		if err != nil {
			return err
		}
		if !matchesOperationTrust(current, b) || current.ConnectionID != b.ConnectionID ||
			current.Generation != b.ExpectedGeneration {
			return ErrOperationKeyInvalid
		}
		if current.Pending != nil {
			if current.Pending.Pin == b.Pin && current.Pending.RecoveryKeyRef == name &&
				current.Pending.OperationID == b.OperationID {
				return nil
			}
			previous := b.Pin
			previous.Lease, previous.LeaseDigest = authproto.RefreshLease{}, ""
			if b.Pin.LeaseDigest == "" || current.Pending.Stage != RefreshPrepared ||
				current.Pending.Pin != previous || current.Pending.RecoveryKeyRef != name ||
				current.Pending.RetainUntil != b.RetainUntil || current.Pending.RecipientPublic != b.RecipientPublic {
				return ErrConnectionMismatch
			}
		}
		protected, err := s.readProtectedKey(name)
		defer clear(protected)
		if err != nil {
			return err
		}
		if _, err := s.openOperationKey(b, name, protected); err != nil {
			return err
		}
		return s.publishOperation(profile, name, current, b, at)
	})
}

func (s *Store) publishOperation(profile, name string, current Profile, b OperationKeyBinding, at time.Time) error {
	current.Pending = &PendingRefresh{OperationID: b.OperationID, RecoveryKeyRef: name,
		ExpectedGeneration: b.ExpectedGeneration, Stage: RefreshPrepared, PreparedAt: at, Pin: b.Pin,
		RetainUntil: b.RetainUntil, RecipientPublic: b.RecipientPublic}
	data, err := encodeProfile(current)
	if err != nil {
		return err
	}
	defer clear(data)
	if err := s.vault.replace(profile, data); err != nil {
		got, readErr := s.vault.read(profile)
		defer clear(got)
		if readErr != nil || !bytes.Equal(got, data) {
			return ErrVaultUnavailable
		}
	}
	return nil
}

// BindOperationLease replaces the protected record once with the exact
// verified lease. The caller must authenticate the broker response first.
// An identical retry reconciles an ambiguous vault write.
func (s *Store) BindOperationLease(ctx context.Context, binding OperationKeyBinding, lease authproto.RefreshLease) (OperationKeyBinding, error) {
	b, err := binding.canonical()
	if err != nil || b.Pin == (OperationPin{}) || b.Pin.LeaseDigest != "" {
		return OperationKeyBinding{}, ErrOperationKeyInvalid
	}
	digest, err := lease.Digest()
	if err != nil {
		return OperationKeyBinding{}, ErrOperationKeyInvalid
	}
	next := b
	next.Pin.Lease, next.Pin.LeaseDigest = lease, base64.RawURLEncoding.EncodeToString(digest[:])
	if _, err := next.canonical(); err != nil {
		return OperationKeyBinding{}, err
	}
	err = s.withOperationKey(ctx, b, func(_ OperationKeyBinding, profile, name string) error {
		current, err := s.read(profile)
		if err != nil {
			return err
		}
		if !matchesOperationTrust(current, b) || current.ConnectionID != b.ConnectionID ||
			current.Generation != b.ExpectedGeneration {
			return ErrOperationKeyInvalid
		}
		protected, err := s.readProtectedKey(name)
		defer clear(protected)
		if err != nil {
			return err
		}
		plain, err := s.protector.unprotect(protected, []byte(name))
		defer clear(plain)
		if err != nil {
			return ErrOperationProtection
		}
		if _, err := decodeOperationKey(plain, next); err == nil {
			return nil
		}
		if _, err := decodeOperationKey(plain, b); err != nil {
			return err
		}
		if len(plain) < 32 {
			return ErrOperationKeyCorrupt
		}
		updated := encodeOperationKey(next, plain[len(plain)-32:])
		defer clear(updated)
		if len(updated) > maxOperationRecord {
			return ErrOperationKeySize
		}
		sealed, err := s.protector.protect(updated, []byte(name))
		defer clear(sealed)
		if err != nil || len(sealed) == 0 {
			return ErrOperationProtection
		}
		if len(sealed) > maxBlob {
			return ErrOperationKeySize
		}
		if err := s.vault.replace(name, sealed); err != nil {
			got, readErr := s.readProtectedKey(name)
			defer clear(got)
			if readErr != nil {
				return ErrVaultUnavailable
			}
			if _, err := s.openOperationKey(next, name, got); err != nil {
				return ErrVaultUnavailable
			}
		}
		return nil
	})
	if err != nil {
		return OperationKeyBinding{}, err
	}
	return next, nil
}

func (s *Store) readProtectedKey(name string) ([]byte, error) {
	data, err := s.vault.read(name)
	switch {
	case errors.Is(err, ErrNotFound):
		err = ErrOperationKeyMissing
	case errors.Is(err, ErrCorrupt), err == nil && (len(data) == 0 || len(data) > maxBlob):
		err = ErrOperationKeyCorrupt
	case err != nil:
		err = ErrVaultUnavailable
	}
	if err != nil {
		clear(data)
		return nil, err
	}
	return data, nil
}

func matchesOperationTrust(current Profile, b OperationKeyBinding) bool {
	t := b.Pin.Trust
	if current.Trust == nil || !t.matches(current, b.Profile) || current.Trust.Root != t.Root {
		return false
	}
	return current.Trust.Head.Version() > t.Head.Version() || current.Trust.Head == t.Head
}

func (s *Store) openOperationKey(b OperationKeyBinding, name string, protected []byte) (recovery.PrivateKey, error) {
	plain, err := s.protector.unprotect(protected, []byte(name))
	defer clear(plain)
	if err != nil {
		return recovery.PrivateKey{}, sanitize(err, ErrOperationProtection, ErrOperationKeyCorrupt)
	}
	return decodeOperationKey(plain, b)
}

// LoadOperationKey returns only the existing opaque HPKE key, without a
// private-byte export. It never regenerates a missing or unreadable key.
func (s *Store) LoadOperationKey(ctx context.Context, binding OperationKeyBinding) (recovery.PrivateKey, error) {
	var key recovery.PrivateKey
	err := s.withOperationKey(ctx, binding, func(b OperationKeyBinding, _, name string) error {
		protected, err := s.readProtectedKey(name)
		defer clear(protected)
		if err != nil {
			return err
		}
		key, err = s.openOperationKey(b, name, protected)
		return err
	})
	if err != nil {
		return recovery.PrivateKey{}, err
	}
	return key, nil
}

// OperationKeyExists checks entry presence without unprotecting it. Presence
// alone establishes neither integrity nor eligibility for recovery.
func (s *Store) OperationKeyExists(ctx context.Context, binding OperationKeyBinding) (bool, error) {
	err := s.withOperationKey(ctx, binding, func(_ OperationKeyBinding, _, name string) error {
		data, err := s.readProtectedKey(name)
		clear(data)
		return err
	})
	if errors.Is(err, ErrOperationKeyMissing) {
		return false, nil
	}
	return err == nil, err
}

// DeleteOperationKey is idempotent. The caller must validate its retirement
// authorization against the reread profile while holding the mutex. The
// bounded callback must not reenter the store or make network requests.
func (s *Store) DeleteOperationKey(ctx context.Context, binding OperationKeyBinding, authorize func(Profile, error) bool) error {
	return s.withOperationKey(ctx, binding, func(b OperationKeyBinding, profile, name string) error {
		protected, err := s.readProtectedKey(name)
		defer clear(protected)
		if errors.Is(err, ErrOperationKeyMissing) {
			return nil
		}
		if err != nil {
			return err
		}
		current, readErr := s.read(profile)
		if readErr != nil && !errors.Is(readErr, ErrNotFound) {
			return readErr
		}
		if authorize == nil || !authorize(current, readErr) {
			return ErrUpdateAborted
		}
		if _, err := s.openOperationKey(b, name, protected); err != nil {
			return err
		}
		err = s.vault.delete(name)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return sanitize(err, ErrVaultUnavailable)
	})
}
