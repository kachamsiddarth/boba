package credentials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"

	"boba/internal/authproto"
)

var ErrEnrollmentPending = errors.New("a staged enrollment already exists; resume it first")

// StagedEnrollment is never used by the runtime credential source. The old
// profile remains in place until verification and broker activation complete.
type StagedEnrollment struct {
	Profile  Profile
	Verified bool
	previous [32]byte
}

func stageTarget(name string) string { return name + "/enrollment-staging" }

func encodeStage(stage StagedEnrollment) ([]byte, error) {
	p, err := encodeProfile(stage.Profile)
	if err != nil {
		return nil, err
	}
	defer clear(p)
	if stage.Profile.Trust == nil || stage.Profile.Enrollment == nil || stage.Profile.Enrollment.Active {
		return nil, ErrInvalidProfile
	}
	out := append([]byte("BOES\x01"), stage.previous[:]...)
	if stage.Verified {
		out = append(out, 1)
	} else {
		out = append(out, 0)
	}
	out = append(out, p...)
	if len(out) > maxBlob {
		clear(out)
		return nil, ErrInvalidProfile
	}
	return out, nil
}

func (s *Store) readStage(name string, id ProfileID) (StagedEnrollment, error) {
	data, err := s.vault.read(stageTarget(name))
	defer clear(data)
	if err != nil {
		return StagedEnrollment{}, sanitize(err, ErrVaultUnavailable, ErrNotFound, ErrCorrupt)
	}
	if len(data) < 38 || len(data) > maxBlob || !bytes.HasPrefix(data, []byte("BOES\x01")) || data[37] > 1 {
		return StagedEnrollment{}, ErrCorrupt
	}
	p, err := decodeProfile(data[38:])
	if err != nil || p.Trust == nil || p.Enrollment == nil || p.Enrollment.Active || !enrollmentMatchesProfileID(p, id) {
		return StagedEnrollment{}, ErrCorrupt
	}
	stage := StagedEnrollment{Profile: p, Verified: data[37] == 1}
	copy(stage.previous[:], data[5:37])
	return stage, nil
}

// ReadStagedEnrollment returns a snapshot under the same profile mutex used
// by normal credential updates.
func (s *Store) ReadStagedEnrollment(ctx context.Context, id ProfileID) (StagedEnrollment, error) {
	name, err := target(id)
	if err != nil {
		return StagedEnrollment{}, err
	}
	var stage StagedEnrollment
	err = s.lock(ctx, name, func() error {
		var err error
		stage, err = s.readStage(name, id)
		return err
	})
	return stage, err
}

func (s *Store) snapshot(name string) ([32]byte, Profile, error) {
	data, err := s.vault.read(name)
	defer clear(data)
	if errors.Is(err, ErrNotFound) {
		return [32]byte{}, Profile{}, ErrNotFound
	}
	if err != nil {
		return [32]byte{}, Profile{}, ErrVaultUnavailable
	}
	p, err := decodeProfile(data)
	return sha256.Sum256(data), p, err
}

// StageEnrollment creates a fresh signing key and runs browser authorization
// outside the mutex. Publication checks the original profile again. Replacing
// an existing connection requires explicit consent and the same account.
func (s *Store) StageEnrollment(ctx context.Context, id ProfileID, replace bool, authorize func(SigningKey) (Profile, error)) (err error) {
	name, err := target(id)
	if err != nil || authorize == nil {
		return ErrInvalidProfile
	}
	var previous [32]byte
	err = s.lock(ctx, name, func() error {
		if _, err := s.readStage(name, id); !errors.Is(err, ErrNotFound) {
			if err != nil {
				return err
			}
			return ErrEnrollmentPending
		}
		var current Profile
		var err error
		previous, current, err = s.snapshot(name)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !replace || current.Pending != nil || current.Acknowledged != nil || !enrollmentMatchesProfileID(current, id) {
			return ErrConnectionMismatch
		}
		return nil
	})
	if err != nil {
		return err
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
	p, err := authorize(key)
	if err != nil {
		return err
	}
	p.SigningKey = key.ref
	if p.Trust == nil || !p.Trust.matches(p, id) || p.Enrollment == nil || p.Enrollment.Active {
		return ErrInvalidProfile
	}
	data, err := encodeStage(StagedEnrollment{Profile: p, previous: previous})
	if err != nil {
		return err
	}
	defer clear(data)
	err = s.lock(ctx, name, func() error {
		if _, err := s.readStage(name, id); !errors.Is(err, ErrNotFound) {
			return ErrEnrollmentPending
		}
		hash, current, readErr := s.snapshot(name)
		if readErr != nil && !errors.Is(readErr, ErrNotFound) {
			return readErr
		}
		if hash != previous || (readErr == nil && (current.AccountID != p.AccountID || current.Pending != nil || current.Acknowledged != nil)) {
			return ErrConnectionMismatch
		}
		// An ambiguous write might have published the key reference.
		owned = false
		if err := s.vault.replace(stageTarget(name), data); err != nil {
			got, readErr := s.readStage(name, id)
			if readErr == nil && got.Profile.SigningKey == key.ref {
				return nil
			}
			if errors.Is(readErr, ErrNotFound) {
				owned = true
			}
			return ErrVaultUnavailable
		}
		return nil
	})
	return err
}

// MarkEnrollmentVerified persists the verified head before activation. A
// concurrent update may advance the head but can never roll it back or fork it.
func (s *Store) MarkEnrollmentVerified(ctx context.Context, id ProfileID, connection string, head authproto.ManifestHead, at int64) error {
	name, err := target(id)
	if err != nil {
		return err
	}
	return s.lock(ctx, name, func() error {
		stage, err := s.readStage(name, id)
		if errors.Is(err, ErrNotFound) {
			_, current, readErr := s.snapshot(name)
			if readErr == nil && current.ConnectionID == connection && current.Enrollment != nil &&
				current.Enrollment.Active && current.Trust != nil && current.Trust.matches(current, id) {
				return nil
			}
			return err
		}
		if err != nil {
			return err
		}
		t := stage.Profile.Trust
		if stage.Profile.ConnectionID != connection || !head.MatchesTrust(t.Root) ||
			head.Version() < t.Head.Version() || (head.Version() == t.Head.Version() && head != t.Head) ||
			at < t.Root.NotBefore || at > 253402300799 {
			return ErrConnectionMismatch
		}
		t.Head, t.AcceptedAt, stage.Verified = head, at, true
		return s.writeStage(name, id, stage)
	})
}

func (s *Store) writeStage(name string, id ProfileID, stage StagedEnrollment) error {
	data, err := encodeStage(stage)
	if err != nil {
		return err
	}
	defer clear(data)
	if err := s.vault.replace(stageTarget(name), data); err != nil {
		got, readErr := s.vault.read(stageTarget(name))
		defer clear(got)
		if readErr != nil || !bytes.Equal(data, got) {
			return ErrVaultUnavailable
		}
	}
	return nil
}

// CommitStagedEnrollment is called only after authenticated activation. The
// old profile must still equal the snapshot taken before browser consent.
func (s *Store) CommitStagedEnrollment(ctx context.Context, id ProfileID, connection string) error {
	name, err := target(id)
	if err != nil {
		return err
	}
	return s.lock(ctx, name, func() error {
		stage, err := s.readStage(name, id)
		if errors.Is(err, ErrNotFound) {
			_, current, readErr := s.snapshot(name)
			if readErr == nil && current.ConnectionID == connection && current.Enrollment != nil &&
				current.Enrollment.Active && current.Trust != nil && current.Trust.matches(current, id) {
				return nil
			}
			return err
		}
		if err != nil {
			return err
		}
		if !stage.Verified || stage.Profile.ConnectionID != connection {
			return ErrConnectionMismatch
		}
		p := stage.Profile
		p.Enrollment.Active = true
		data, err := encodeProfile(p)
		if err != nil {
			return err
		}
		defer clear(data)
		hash, _, readErr := s.snapshot(name)
		if readErr != nil && !errors.Is(readErr, ErrNotFound) {
			return readErr
		}
		if hash != stage.previous {
			got, err := s.vault.read(name)
			defer clear(got)
			if err != nil || !bytes.Equal(got, data) {
				return ErrConnectionMismatch
			}
		} else if err := s.vault.replace(name, data); err != nil {
			got, readErr := s.vault.read(name)
			defer clear(got)
			if readErr != nil || !bytes.Equal(got, data) {
				return ErrVaultUnavailable
			}
		}
		// A failed cleanup leaves a resumable, already committed stage.
		_ = s.vault.delete(stageTarget(name))
		return nil
	})
}
