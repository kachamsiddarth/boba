package credentials

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

const (
	operationKeyNamespace = "Boba/operation-keys/v1/"
	operationKeyVersion   = "BORK\x01"
	maxOperationRecord    = 512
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
	Profile                          ProfileID
	AppID, ConnectionID, OperationID string
	ExpectedGeneration               uint64
	RecipientPublic                  [32]byte
	RetainUntil                      int64
}

// OperationKeyCandidate owns a fresh key until creation is attempted or it is
// discarded. Copying a candidate shares its one-shot state.
type OperationKeyCandidate struct{ material *operationKeyMaterial }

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
	data := b.identityBytes(append(make([]byte, 0, maxOperationRecord), operationKeyVersion...))
	data = append(data, b.RecipientPublic[:]...)
	data = binary.BigEndian.AppendUint64(data, uint64(b.RetainUntil))
	return append(data, raw...)
}

func decodeOperationKey(data []byte, expected OperationKeyBinding) (recovery.PrivateKey, error) {
	if len(data) > maxOperationRecord || !bytes.HasPrefix(data, []byte(operationKeyVersion)) {
		return recovery.PrivateKey{}, ErrOperationKeyCorrupt
	}
	r := recordReader{data: data[len(operationKeyVersion):]}
	got := OperationKeyBinding{Profile: ProfileID{r.field(), r.field(), r.field()}, AppID: r.field(),
		ConnectionID: r.field(), OperationID: r.field(), ExpectedGeneration: r.number()}
	copy(got.RecipientPublic[:], r.take(32))
	got.RetainUntil = int64(r.number())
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
		return sanitize(s.vault.replace(name, protected), ErrVaultUnavailable)
	})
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
