package credentials

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"boba/internal/authproto"
)

var (
	ErrNotFound           = errors.New("credential profile was not found")
	ErrKeyNotFound        = errors.New("signing key was not found; reconnect the profile")
	ErrVaultUnavailable   = errors.New("Windows Credential Manager is unavailable")
	ErrKeyUnavailable     = errors.New("Windows CNG signing-key storage is unavailable")
	ErrLockUnavailable    = errors.New("could not lock the local credential profile")
	ErrUpdateAborted      = errors.New("credential profile update was aborted")
	ErrKeyCleanup         = errors.New("could not confirm cleanup of an uncommitted signing key")
	ErrUnsupported        = errors.New("secure authentication storage requires Windows Credential Manager and CNG")
	ErrAccountMismatch    = errors.New("credential profile belongs to a different account; select a different profile")
	ErrConnectionMismatch = errors.New("credential profile belongs to a different connection; select a different profile")
)

type vault interface {
	read(string) ([]byte, error)
	replace(string, []byte) error
	delete(string) error
}

type keyVault interface {
	create(KeyRef) error
	public(KeyRef) (*ecdsa.PublicKey, error)
	sign(KeyRef, []byte) ([]byte, error)
	delete(KeyRef) error
}

type profileLock func(context.Context, string, func() error) error

// Store exposes Windows-backed profiles without coupling them to an integration.
// Create it with OpenLocal.
type Store struct {
	vault     vault
	keys      keyVault
	lock      profileLock
	protector operationKeyProtector
}

func target(id ProfileID) (string, error) {
	if id.Name == "" {
		id.Name = "default"
	}
	if !profilePart.MatchString(id.Service) || !ValidProfileName(id.Name) || !registrationPart.MatchString(id.Registration) {
		return "", ErrInvalidProfile
	}
	hash := sha256.Sum256([]byte(strings.ToLower(id.Service) + "\x00" + id.Registration + "\x00" + strings.ToLower(id.Name)))
	return "Boba/credentials/v1/" + hex.EncodeToString(hash[:]), nil
}

func (s *Store) read(name string) (Profile, error) {
	data, err := s.vault.read(name)
	defer clear(data)
	if err != nil {
		return Profile{}, sanitize(err, ErrVaultUnavailable, ErrNotFound, ErrCorrupt)
	}
	return decodeProfile(data)
}

// Read returns a point-in-time profile whose signing key is available.
// Use WithProfile to make read-modify-write decisions.
func (s *Store) Read(ctx context.Context, id ProfileID) (Profile, error) {
	if err := ctx.Err(); err != nil {
		return Profile{}, err
	}
	name, err := target(id)
	if err != nil {
		return Profile{}, err
	}
	p, err := s.read(name)
	if err != nil {
		return Profile{}, err
	}
	if !enrollmentMatchesProfileID(p, id) {
		return Profile{}, ErrCorrupt
	}
	if _, err := s.OpenSigningKey(ctx, p.SigningKey); err != nil {
		return Profile{}, err
	}
	return p, nil
}

// Delete removes one profile under its cross-process lock. It preserves keys.
func (s *Store) Delete(ctx context.Context, id ProfileID) error {
	name, err := target(id)
	if err != nil {
		return err
	}
	return s.lock(ctx, name, func() error {
		// A later connect must not resume an explicitly disconnected stage.
		if err := s.vault.delete(stageTarget(name)); err != nil && !errors.Is(err, ErrNotFound) {
			return ErrVaultUnavailable
		}
		return sanitize(s.vault.delete(name), ErrVaultUnavailable)
	})
}

type Edit struct {
	current     Profile
	currentErr  error
	replacement *Profile
	deleting    bool
	newKey      KeyRef
	keys        keyVault
	ctx         context.Context
	active      bool
}

// Current returns the snapshot reread under the cross-process lock.
// A deleted or missing key does not prevent explicit profile recovery.
func (e *Edit) Current() (Profile, error) {
	return cloneProfile(e.current), e.currentErr
}

// Replace stages a whole record. The record is written only if the callback
// returns nil and the record and its signing key validate.
func (e *Edit) Replace(profile Profile) {
	copy := cloneProfile(profile)
	e.replacement, e.deleting = &copy, false
}

// Delete stages removal of the profile. It never deletes its signing key.
func (e *Edit) Delete() { e.replacement, e.deleting = nil, true }

// CreateSigningKey creates a key for this edit. Keep its reference in the
// successfully committed profile to retain it.
func (e *Edit) CreateSigningKey() (SigningKey, error) {
	if !e.active || e.newKey != "" {
		return SigningKey{}, ErrUpdateAborted
	}
	if errors.Is(e.currentErr, ErrCorrupt) {
		return SigningKey{}, ErrCorrupt
	}
	key, err := createSigningKey(e.ctx, e.keys)
	if err != nil {
		return SigningKey{}, err
	}
	e.newKey = key.Reference()
	return key, nil
}

// WithProfile rereads under the lock and commits at most one vault operation.
// An edit is valid only in its callback. Do not nest edits. A callback that
// returns nil authorizes its staged commit, even if cancellation arrives after
// the callback obtains new credentials.
func (s *Store) WithProfile(ctx context.Context, id ProfileID, update func(*Edit) error) error {
	name, err := target(id)
	if err != nil {
		return err
	}
	if update == nil {
		return ErrUpdateAborted
	}
	return s.lock(ctx, name, func() (err error) {
		current, readErr := s.read(name)
		if readErr == nil && !enrollmentMatchesProfileID(current, id) {
			current, readErr = Profile{}, ErrCorrupt
		}
		if readErr != nil && !errors.Is(readErr, ErrNotFound) && !errors.Is(readErr, ErrCorrupt) {
			return readErr
		}
		edit := Edit{current: current, currentErr: readErr, keys: s.keys, ctx: ctx, active: true}
		defer func() {
			edit.active = false
			if edit.newKey != "" {
				err = errors.Join(err, s.cleanupKey(name, edit.newKey))
			}
		}()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := update(&edit); err != nil {
			return sanitize(err, ErrUpdateAborted, context.Canceled, context.DeadlineExceeded, ErrInvalidProfile, ErrKeyUnavailable, ErrKeyNotFound, ErrCorrupt, ErrAccountMismatch, ErrConnectionMismatch)
		}
		if edit.newKey != "" && (edit.replacement == nil || edit.replacement.SigningKey != edit.newKey) {
			return ErrUpdateAborted
		}
		if edit.deleting {
			return sanitize(s.vault.delete(name), ErrVaultUnavailable)
		}
		if errors.Is(readErr, ErrCorrupt) {
			return ErrCorrupt
		}
		if edit.replacement == nil {
			return nil
		}
		if !enrollmentMatchesProfileID(*edit.replacement, id) {
			return ErrInvalidProfile
		}
		data, err := encodeProfile(*edit.replacement)
		if err != nil {
			return err
		}
		defer clear(data)
		if _, err := s.keys.public(edit.replacement.SigningKey); err != nil {
			return sanitize(err, ErrKeyUnavailable, ErrKeyNotFound)
		}
		if err := s.vault.replace(name, data); err != nil {
			return ErrVaultUnavailable
		}
		if edit.replacement.SigningKey == edit.newKey {
			edit.newKey = ""
		}
		return nil
	})
}

func enrollmentMatchesProfileID(p Profile, id ProfileID) bool {
	return (p.Trust == nil || p.Trust.matches(p, id)) && (p.Enrollment == nil || (strings.EqualFold(id.Service, "github") &&
		id.Registration == authproto.GitHubRegistration(p.Enrollment.AppID)))
}

// ConnectProfile creates a signing key for an authorization attempt without
// keeping the profile mutex locked during browser interaction. The callback
// must return a validated profile and safe errors. An existing profile for
// another account is preserved.
func (s *Store) ConnectProfile(ctx context.Context, authorize func(SigningKey) (ProfileID, Profile, error)) (err error) {
	if authorize == nil {
		return ErrUpdateAborted
	}
	key, err := createSigningKey(ctx, s.keys)
	if err != nil {
		return err
	}
	owned := true
	defer func() {
		if owned && s.keys.delete(key.ref) != nil {
			err = errors.Join(err, ErrKeyCleanup)
		}
	}()
	id, profile, err := authorize(key)
	if err != nil {
		return err
	}
	return s.WithProfile(ctx, id, func(edit *Edit) error {
		// From here the edit owns cleanup, including ambiguous vault writes.
		owned, edit.newKey = false, key.ref
		current, readErr := edit.Current()
		if readErr != nil && !errors.Is(readErr, ErrNotFound) {
			return readErr
		}
		if readErr == nil && current.AccountID != profile.AccountID {
			return ErrAccountMismatch
		}
		if readErr == nil && (profile.Enrollment != nil || current.Enrollment != nil) {
			return ErrConnectionMismatch
		}
		profile.SigningKey = key.ref
		edit.Replace(profile)
		return nil
	})
}

func (s *Store) cleanupKey(name string, ref KeyRef) error {
	// Keep the key if a failed or ambiguous vault write could have published
	// its reference. Never sweep unrelated keys by name.
	saved, err := s.read(name)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return ErrKeyCleanup
	}
	if saved.SigningKey != ref {
		return sanitize(s.keys.delete(ref), ErrKeyCleanup)
	}
	return nil
}

func cloneProfile(p Profile) Profile {
	if p.Acknowledged != nil {
		archive := *p.Acknowledged
		p.Acknowledged = &archive
	}
	if p.Pending != nil {
		pending := *p.Pending
		p.Pending = &pending
	}
	if p.Enrollment != nil {
		enrollment := *p.Enrollment
		if enrollment.ManifestTrust != nil {
			root := *enrollment.ManifestTrust
			enrollment.ManifestTrust = &root
		}
		if enrollment.ManifestHead != nil {
			head := *enrollment.ManifestHead
			enrollment.ManifestHead = &head
		}
		p.Enrollment = &enrollment
	}
	if p.Trust != nil {
		trust := *p.Trust
		p.Trust = &trust
	}
	return p
}

func sanitize(err error, fallback error, allowed ...error) error {
	if err == nil {
		return nil
	}
	for _, known := range allowed {
		if errors.Is(err, known) {
			return known
		}
	}
	return fallback
}
