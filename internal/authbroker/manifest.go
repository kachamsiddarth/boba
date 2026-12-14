package authbroker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"time"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

type manifestStore interface {
	InstallManifest(context.Context, refreshstore.ManifestSnapshot) error
	CurrentManifest(context.Context, string, string) (refreshstore.ManifestSnapshot, error)
	ManifestVersion(context.Context, string, string, uint64) (refreshstore.ManifestSnapshot, error)
}

// ManifestBootstrap contains only public trust material and root-signed
// manifests. Manifest signing private keys remain offline and are never read
// by the broker.
type ManifestBootstrap struct {
	Trust     authproto.ManifestTrust
	Snapshots []refreshstore.ManifestSnapshot
}

// ManifestService pins one manifest root for this broker configuration and
// delegates durable, monotonic head changes to the refresh store.
type ManifestService struct {
	store  manifestStore
	trust  authproto.ManifestTrust
	root   ed25519.PublicKey
	origin string
	app    string
}

func newManifestService(ctx context.Context, store manifestStore, origin, app string, bootstrap ManifestBootstrap, now time.Time) (*ManifestService, error) {
	if store == nil || !bootstrap.Trust.Valid() || bootstrap.Trust.Origin != origin ||
		bootstrap.Trust.ClientID != app || now.Unix() < bootstrap.Trust.NotBefore {
		return nil, authproto.ErrRequest
	}
	root, err := bootstrap.Trust.RootBytes()
	if err != nil {
		return nil, authproto.ErrRequest
	}
	service := &ManifestService{store: store, trust: bootstrap.Trust, root: root, origin: origin, app: app}
	for _, snapshot := range bootstrap.Snapshots {
		if _, err := service.validateSnapshot(snapshot); err != nil {
			return nil, authproto.ErrRequest
		}
		if err := store.InstallManifest(ctx, cloneManifestSnapshot(snapshot)); err != nil {
			return nil, err
		}
	}
	current, err := service.current(ctx, now)
	if err != nil || current.RootEpoch != mustRootEpoch(bootstrap.Trust.RootEpoch) || current.RootKeyID != bootstrap.Trust.RootKeyID {
		return nil, authproto.ErrRequest
	}
	return service, nil
}

func (s *ManifestService) current(ctx context.Context, now time.Time) (refreshstore.ManifestSnapshot, error) {
	snapshot, err := s.store.CurrentManifest(ctx, s.app, s.origin)
	if err != nil {
		return refreshstore.ManifestSnapshot{}, err
	}
	manifest, err := s.validateSnapshot(snapshot)
	if err != nil || now.Unix() < manifest.NotBefore || now.Unix() >= manifest.ExpiresAt {
		return refreshstore.ManifestSnapshot{}, refreshstore.ErrUnavailable
	}
	return snapshot, nil
}

func (s *ManifestService) version(ctx context.Context, version uint64) (refreshstore.ManifestSnapshot, error) {
	snapshot, err := s.store.ManifestVersion(ctx, s.app, s.origin, version)
	if err != nil {
		return refreshstore.ManifestSnapshot{}, err
	}
	if _, err := s.validateSnapshot(snapshot); err != nil {
		return refreshstore.ManifestSnapshot{}, refreshstore.ErrUnavailable
	}
	return snapshot, nil
}

func (s *ManifestService) enrollment(ctx context.Context, now time.Time) (authproto.ManifestTrust, authproto.ManifestHead, error) {
	snapshot, err := s.current(ctx, now)
	if err != nil {
		return authproto.ManifestTrust{}, authproto.ManifestHead{}, err
	}
	return s.trust, headFor(snapshot), nil
}

func (s *ManifestService) validateSnapshot(snapshot refreshstore.ManifestSnapshot) (recovery.Manifest, error) {
	var manifest recovery.Manifest
	if snapshot.ClientID != s.app || snapshot.Origin != s.origin || snapshot.RootEpoch != mustRootEpoch(s.trust.RootEpoch) ||
		snapshot.RootKeyID != s.trust.RootKeyID || !bytes.Equal(snapshot.RootPublicKey, s.root) ||
		len(snapshot.Signature) != ed25519.SignatureSize || len(snapshot.Body) == 0 || len(snapshot.Body) > authproto.ManifestMaxBytes ||
		sha256.Sum256(snapshot.Body) != [32]byte(snapshot.Digest) || json.Unmarshal(snapshot.Body, &manifest) != nil {
		return recovery.Manifest{}, authproto.ErrRequest
	}
	canonical, err := manifest.Canonical()
	version, versionErr := strconv.ParseUint(manifest.Version, 10, 64)
	if err != nil || versionErr != nil || version != snapshot.Version || manifest.ClientID != s.app || manifest.Origin != s.origin ||
		!bytes.Equal(canonical, snapshot.Body) || !ed25519.Verify(s.root, snapshot.Body, snapshot.Signature) {
		return recovery.Manifest{}, authproto.ErrRequest
	}
	return manifest, nil
}

func headFor(snapshot refreshstore.ManifestSnapshot) authproto.ManifestHead {
	return authproto.ManifestHead{ClientID: snapshot.ClientID,
		ManifestDigest:  base64.RawURLEncoding.EncodeToString(snapshot.Digest[:]),
		ManifestVersion: strconv.FormatUint(snapshot.Version, 10), Origin: snapshot.Origin,
		RootEpoch: strconv.FormatUint(snapshot.RootEpoch, 10), RootKeyID: snapshot.RootKeyID}
}

func mustRootEpoch(value string) uint64 {
	epoch, _ := strconv.ParseUint(value, 10, 64)
	return epoch
}

func cloneManifestSnapshot(snapshot refreshstore.ManifestSnapshot) refreshstore.ManifestSnapshot {
	snapshot.RootPublicKey = bytes.Clone(snapshot.RootPublicKey)
	snapshot.Body = bytes.Clone(snapshot.Body)
	snapshot.Signature = bytes.Clone(snapshot.Signature)
	return snapshot
}
