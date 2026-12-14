package refreshstore

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"strconv"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

func validateManifestSnapshot(snapshot ManifestSnapshot) (recovery.Manifest, error) {
	var manifest recovery.Manifest
	if !authproto.ValidGitHubClientID(snapshot.ClientID) || snapshot.RootEpoch == 0 || snapshot.Version == 0 ||
		!authproto.Valid(snapshot.RootKeyID) || len(snapshot.RootPublicKey) != ed25519.PublicKeySize ||
		len(snapshot.Signature) != ed25519.SignatureSize || len(snapshot.Body) == 0 || len(snapshot.Body) > authproto.ManifestMaxBytes ||
		sha256.Sum256(snapshot.Body) != [32]byte(snapshot.Digest) ||
		!authproto.Match(snapshot.RootKeyID, authproto.Ed25519KeyID(ed25519.PublicKey(snapshot.RootPublicKey))) ||
		json.Unmarshal(snapshot.Body, &manifest) != nil {
		return recovery.Manifest{}, ErrInvalid
	}
	canonical, err := manifest.Canonical()
	if err != nil || !bytes.Equal(canonical, snapshot.Body) || manifest.ClientID != snapshot.ClientID || manifest.Origin != snapshot.Origin ||
		!ed25519.Verify(ed25519.PublicKey(snapshot.RootPublicKey), snapshot.Body, snapshot.Signature) {
		return recovery.Manifest{}, ErrInvalid
	}
	return manifest, nil
}

// InstallManifest atomically installs an immutable manifest already checked
// against the broker's configured root by its caller, and advances the head.
// This local backend is development / integration-test only; production
// adapters must provide the same fenced transaction guarantees across instances.
func (s *Local) InstallManifest(ctx context.Context, snapshot ManifestSnapshot) error {
	manifest, err := validateManifestSnapshot(snapshot)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx, now int64) error {
		if manifest.NotBefore > now || manifest.ExpiresAt <= now {
			return ErrConflict
		}
		current, err := readCurrentManifest(ctx, tx, snapshot.ClientID, snapshot.Origin)
		if err == nil {
			if current.RootEpoch != snapshot.RootEpoch || current.RootKeyID != snapshot.RootKeyID {
				return ErrConflict // Root transition protocol is a later step.
			}
			if snapshot.Version < current.Version {
				return ErrConflict
			}
			if snapshot.Version == current.Version {
				if current.Digest != snapshot.Digest {
					return ErrConflict
				}
				return nil
			}
			previous, err := parseStoredManifest(current.Body)
			if err != nil || !retainsRevocations(previous, manifest) {
				return ErrConflict
			}
		} else if err != ErrConflict {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO manifest_versions
			(app,origin,root_epoch,root_id,version,digest,root_public,body,signature,not_before,expires)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`, snapshot.ClientID, snapshot.Origin,
			strconv.FormatUint(snapshot.RootEpoch, 10), snapshot.RootKeyID, strconv.FormatUint(snapshot.Version, 10),
			snapshot.Digest[:], snapshot.RootPublicKey, snapshot.Body, snapshot.Signature, manifest.NotBefore, manifest.ExpiresAt)
		if err != nil {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO manifest_heads(app,origin,root_epoch,root_id,version,digest)
			VALUES (?,?,?,?,?,?) ON CONFLICT(app,origin) DO UPDATE SET root_epoch=excluded.root_epoch,
			root_id=excluded.root_id,version=excluded.version,digest=excluded.digest`,
			snapshot.ClientID, snapshot.Origin, strconv.FormatUint(snapshot.RootEpoch, 10), snapshot.RootKeyID,
			strconv.FormatUint(snapshot.Version, 10), snapshot.Digest[:])
		if err != nil {
			return err
		}
		return nil
	})
}

func (s *Local) CurrentManifest(ctx context.Context, app, origin string) (ManifestSnapshot, error) {
	var out ManifestSnapshot
	err := s.guard(ctx, false, func(tx *sql.Tx, _ int64) error {
		var err error
		out, err = readCurrentManifest(ctx, tx, app, origin)
		return err
	})
	return out, err
}

func (s *Local) ManifestVersion(ctx context.Context, app, origin string, version uint64) (ManifestSnapshot, error) {
	var out ManifestSnapshot
	err := s.guard(ctx, false, func(tx *sql.Tx, _ int64) error {
		var err error
		out, err = readManifestVersion(ctx, tx, app, origin, version)
		return err
	})
	return out, err
}

func readCurrentManifest(ctx context.Context, tx *sql.Tx, app, origin string) (ManifestSnapshot, error) {
	var epoch, rootID, version string
	var digest []byte
	if err := tx.QueryRowContext(ctx, `SELECT root_epoch,root_id,version,digest FROM manifest_heads WHERE app=? AND origin=?`, app, origin).
		Scan(&epoch, &rootID, &version, &digest); err != nil {
		if err == sql.ErrNoRows {
			return ManifestSnapshot{}, ErrConflict
		}
		return ManifestSnapshot{}, ErrUnavailable
	}
	e, eErr := strconv.ParseUint(epoch, 10, 64)
	v, vErr := strconv.ParseUint(version, 10, 64)
	if eErr != nil || vErr != nil || strconv.FormatUint(e, 10) != epoch || strconv.FormatUint(v, 10) != version || len(digest) != sha256.Size {
		return ManifestSnapshot{}, ErrUnavailable
	}
	snapshot, err := readManifestVersion(ctx, tx, app, origin, v)
	if err != nil || snapshot.RootEpoch != e || snapshot.RootKeyID != rootID || !bytes.Equal(snapshot.Digest[:], digest) {
		return ManifestSnapshot{}, ErrUnavailable
	}
	return snapshot, nil
}

func readManifestVersion(ctx context.Context, tx *sql.Tx, app, origin string, version uint64) (ManifestSnapshot, error) {
	var out ManifestSnapshot
	var epoch, storedVersion string
	var digest, root, signature []byte
	err := tx.QueryRowContext(ctx, `SELECT root_epoch,root_id,version,digest,root_public,body,signature
		FROM manifest_versions WHERE app=? AND origin=? AND version=?`, app, origin, strconv.FormatUint(version, 10)).
		Scan(&epoch, &out.RootKeyID, &storedVersion, &digest, &root, &out.Body, &signature)
	if err != nil {
		if err == sql.ErrNoRows {
			return ManifestSnapshot{}, ErrConflict
		}
		return ManifestSnapshot{}, ErrUnavailable
	}
	out.ClientID, out.Origin = app, origin
	out.RootEpoch, err = strconv.ParseUint(epoch, 10, 64)
	if err != nil || strconv.FormatUint(out.RootEpoch, 10) != epoch {
		return ManifestSnapshot{}, ErrUnavailable
	}
	out.Version, err = strconv.ParseUint(storedVersion, 10, 64)
	if err != nil || strconv.FormatUint(out.Version, 10) != storedVersion || len(digest) != sha256.Size ||
		len(root) != ed25519.PublicKeySize || len(signature) != ed25519.SignatureSize {
		return ManifestSnapshot{}, ErrUnavailable
	}
	copy(out.Digest[:], digest)
	out.RootPublicKey, out.Signature = bytes.Clone(root), bytes.Clone(signature)
	if _, err := validateManifestSnapshot(out); err != nil {
		return ManifestSnapshot{}, ErrUnavailable
	}
	return out, nil
}

func parseStoredManifest(body []byte) (recovery.Manifest, error) {
	var manifest recovery.Manifest
	if json.Unmarshal(body, &manifest) != nil {
		return recovery.Manifest{}, ErrUnavailable
	}
	canonical, err := manifest.Canonical()
	if err != nil || !bytes.Equal(canonical, body) {
		return recovery.Manifest{}, ErrUnavailable
	}
	return manifest, nil
}

func retainsRevocations(previous, next recovery.Manifest) bool {
	for _, old := range previous.Keys {
		if old.Revoked {
			found := false
			for _, key := range next.Keys {
				if key.KeyID == old.KeyID && key.Revoked {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	return true
}

func authorizeManifestSender(snapshot ManifestSnapshot, keyID string, now, recoveryDeadline int64) error {
	manifest, err := validateManifestSnapshot(snapshot)
	if err != nil || manifest.NotBefore > now || manifest.ExpiresAt <= recoveryDeadline {
		return ErrConflict
	}
	for _, key := range manifest.Keys {
		if key.KeyID == keyID && !key.Revoked && key.NotBefore <= now && key.NotAfter > recoveryDeadline {
			return nil
		}
	}
	return ErrConflict
}

func senderRevoked(snapshot ManifestSnapshot, keyID string) (bool, error) {
	manifest, err := validateManifestSnapshot(snapshot)
	if err != nil {
		return false, err
	}
	for _, key := range manifest.Keys {
		if key.KeyID == keyID {
			return key.Revoked, nil
		}
	}
	// Removed keys remain usable for already leased operations. Revocations
	// must be retained in every later manifest and are checked above.
	return false, nil
}

func validateLeasedSender(ctx context.Context, tx *sql.Tx, lease leaseRow, now int64) error {
	l := lease.RefreshLease
	if l.Protocol != authproto.LeaseProtocolV2 {
		return ErrConflict
	}
	epoch, eErr := strconv.ParseUint(l.ManifestRootEpoch, 10, 64)
	version, vErr := strconv.ParseUint(l.ManifestVersion, 10, 64)
	issued, iErr := strconv.ParseInt(l.IssuedAt, 10, 64)
	deadline, dErr := strconv.ParseInt(l.MaxRecoveryExpires, 10, 64)
	digest, digestErr := decodeManifestDigest(l.ManifestDigest)
	if eErr != nil || vErr != nil || iErr != nil || dErr != nil || digestErr != nil {
		return ErrUnavailable
	}
	original, err := readManifestVersion(ctx, tx, l.ClientID, l.Origin, version)
	if err != nil || original.RootEpoch != epoch || original.RootKeyID != l.ManifestRootKeyID || original.Digest != digest {
		return ErrUnavailable
	}
	if err := authorizeManifestSender(original, l.SenderKeyID, issued, deadline); err != nil {
		return ErrConflict
	}
	current, err := readCurrentManifest(ctx, tx, l.ClientID, l.Origin)
	if err != nil {
		return err
	}
	manifest, err := validateManifestSnapshot(current)
	if err != nil || manifest.NotBefore > now || manifest.ExpiresAt <= now ||
		current.RootEpoch != epoch || current.RootKeyID != l.ManifestRootKeyID {
		return ErrConflict
	}
	revoked, err := senderRevoked(current, l.SenderKeyID)
	if err != nil || revoked {
		return ErrConflict
	}
	return nil
}

func matchesRotateLease(lease authproto.RefreshLease, req Rotate) bool {
	if lease.Protocol == authproto.LeaseProtocol {
		return req.LeaseProtocol == authproto.LeaseProtocol && req.ManifestRootEpoch == 0 && req.ManifestRootKeyID == "" &&
			req.ManifestVersion == 0 && req.ManifestDigest == (Digest{})
	}
	if lease.Protocol != authproto.LeaseProtocolV2 || req.LeaseProtocol != authproto.LeaseProtocolV2 {
		return false
	}
	epoch, epochErr := strconv.ParseUint(lease.ManifestRootEpoch, 10, 64)
	version, versionErr := strconv.ParseUint(lease.ManifestVersion, 10, 64)
	digest, digestErr := decodeManifestDigest(lease.ManifestDigest)
	return epochErr == nil && versionErr == nil && digestErr == nil && lease.SenderKeyID == req.SenderKeyID &&
		lease.ManifestRootKeyID == req.ManifestRootKeyID && epoch == req.ManifestRootEpoch &&
		version == req.ManifestVersion && digest == req.ManifestDigest
}

func decodeManifestDigest(value string) (Digest, error) {
	var digest Digest
	b, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(b) != len(digest) {
		return digest, ErrInvalid
	}
	copy(digest[:], b)
	return digest, nil
}
