package authbroker

import (
	"context"
	"encoding/base64"
	"errors"
	"time"

	"boba/internal/authproto"
	"boba/internal/authproto/recovery"
)

var errRefreshSender = errors.New("refresh sender key does not match an active authorized manifest entry")

type manifestRefreshSender struct {
	manifest *ManifestService
	id       string
	key      recovery.PrivateKey
	public   string
}

// EnableGitHubRefresh attaches the existing worker before serving requests.
// The caller supplies the operator's existing X25519 private key.
func (b *Broker) EnableGitHubRefresh(ctx context.Context, senderID string, key recovery.PrivateKey) error {
	if b.github == nil || b.manifest == nil || b.refresh == nil {
		return errRefreshSender
	}
	pub, err := key.PublicKey()
	if err != nil {
		return errRefreshSender
	}
	derived, err := recovery.SenderKeyID(pub[:])
	if err != nil || !authproto.Match(derived, senderID) {
		return errRefreshSender
	}
	sender := &manifestRefreshSender{manifest: b.manifest, id: senderID, key: key,
		public: base64.RawURLEncoding.EncodeToString(pub[:])}
	now := b.now()
	horizon := now.Unix() + authproto.LeaseClaimSeconds + authproto.RefreshDispatchSeconds + authproto.RefreshRecoverySeconds
	if _, err := sender.authorized(ctx, now, horizon); err != nil {
		return err
	}
	return b.attachRefreshWorker(b.github, sender)
}

func (s *manifestRefreshSender) authorized(ctx context.Context, now time.Time, through int64) (recovery.Manifest, error) {
	snapshot, err := s.manifest.current(ctx, now)
	if err != nil {
		return recovery.Manifest{}, errRefreshSender
	}
	manifest, err := s.manifest.validateSnapshot(snapshot)
	if err != nil || manifest.ExpiresAt <= through {
		return recovery.Manifest{}, errRefreshSender
	}
	for _, entry := range manifest.Keys {
		if entry.KeyID == s.id && entry.PublicKey == s.public && !entry.Revoked && entry.NotBefore <= now.Unix() &&
			entry.NotAfter > through {
			return manifest, nil
		}
	}
	return recovery.Manifest{}, errRefreshSender
}

func (s *manifestRefreshSender) Pin(ctx context.Context, operation recovery.Operation, now time.Time) (recovery.Pin, recovery.PrivateKey, error) {
	if operation.SenderKeyID != s.id || operation.Origin != s.manifest.origin || operation.ClientID != s.manifest.app {
		return recovery.Pin{}, recovery.PrivateKey{}, errRefreshSender
	}
	snapshot, err := s.manifest.current(ctx, now)
	if err != nil {
		return recovery.Pin{}, recovery.PrivateKey{}, errRefreshSender
	}
	trust, err := recovery.NewTrust(operation.Connection, s.manifest.root, snapshot.Body, snapshot.Signature, now)
	if err != nil {
		return recovery.Pin{}, recovery.PrivateKey{}, errRefreshSender
	}
	pin, err := trust.Pin(operation, now)
	if err != nil {
		return recovery.Pin{}, recovery.PrivateKey{}, errRefreshSender
	}
	return pin, s.key, nil
}
