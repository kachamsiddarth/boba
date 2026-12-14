package recovery

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"sync"
	"time"

	"boba/internal/authproto"
)

const (
	ManifestProtocol = "boba-github-refresh-sender-keys-v1"
	maxManifestBytes = 32 << 10
)

// Field order matches JCS. A key omitted by a normal rotation remains usable
// for existing operations. A revocation must stay in subsequent manifests.
type SenderKey struct {
	KeyID     string `json:"key_id"`
	NotAfter  int64  `json:"not_after"`
	NotBefore int64  `json:"not_before"`
	PublicKey string `json:"public_key"`
	Revoked   bool   `json:"revoked"`
}

type Manifest struct {
	ClientID  string      `json:"client_id"`
	ExpiresAt int64       `json:"expires_at"`
	Keys      []SenderKey `json:"keys"`
	NotBefore int64       `json:"not_before"`
	Origin    string      `json:"origin"`
	Protocol  string      `json:"protocol"`
	Version   string      `json:"version"`
}

func (m Manifest) Canonical() ([]byte, error) {
	if _, err := authproto.Origin(m.Origin); err != nil || len(m.Origin) > 1024 || !authproto.ValidGitHubClientID(m.ClientID) ||
		m.Protocol != ManifestProtocol || !validWindow(m.NotBefore, m.ExpiresAt) || len(m.Keys) == 0 || len(m.Keys) > 64 {
		return nil, ErrManifest
	}
	version, err := strconv.ParseUint(m.Version, 10, 64)
	if err != nil || version == 0 || m.Version != strconv.FormatUint(version, 10) {
		return nil, ErrManifest
	}
	previous := ""
	for _, entry := range m.Keys {
		if entry.KeyID <= previous || !validWindow(entry.NotBefore, entry.NotAfter) || !authproto.Valid(entry.PublicKey) {
			return nil, ErrManifest
		}
		raw, err := base64.RawURLEncoding.Strict().DecodeString(entry.PublicKey)
		if err != nil {
			return nil, ErrManifest
		}
		keyID, err := SenderKeyID(raw)
		if err != nil || !authproto.Match(keyID, entry.KeyID) {
			return nil, ErrManifest
		}
		previous = entry.KeyID
	}
	return json.Marshal(m)
}

func validWindow(start, end int64) bool { return validTime(start) && validTime(end) && start < end }

// Trust is rooted in the manifest verification key authenticated by browser
// redemption. Callers must preserve the accepted version and operation pins
// across process restarts when implementing persistent recovery.
type Trust struct {
	mu         sync.RWMutex
	connection Connection
	root       ed25519.PublicKey
	manifest   Manifest
	version    uint64
	digest     [32]byte
}

// NewTrust accepts only enrollment data already authenticated by the signed
// redemption handoff over the chosen broker origin. The root must never come
// from a refresh envelope, a redirect, or an unsigned key-discovery response.
func NewTrust(connection Connection, root ed25519.PublicKey, data, signature []byte, now time.Time) (*Trust, error) {
	if !connection.valid() || len(root) != ed25519.PublicKeySize ||
		bytes.Equal(root, make([]byte, ed25519.PublicKeySize)) {
		return nil, ErrManifest
	}
	t := &Trust{connection: connection, root: bytes.Clone(root)}
	if err := t.Update(connection.Origin, data, signature, now); err != nil {
		return nil, err
	}
	return t, nil
}

// Update verifies and installs a same-origin signed manifest. The caller
// supplies the actual TLS response origin and is responsible for disallowing
// HTTP redirects. This method never changes the pinned verification root.
func (t *Trust) Update(sourceOrigin string, data, signature []byte, now time.Time) error {
	if t == nil || len(t.root) != ed25519.PublicKeySize || sourceOrigin != t.connection.Origin || len(data) > maxManifestBytes ||
		len(signature) != ed25519.SignatureSize || !ed25519.Verify(t.root, data, signature) {
		return ErrManifest
	}
	var next Manifest
	if json.Unmarshal(data, &next) != nil || next.Origin != t.connection.Origin || next.ClientID != t.connection.ClientID ||
		now.Unix() < next.NotBefore || now.Unix() >= next.ExpiresAt {
		return ErrManifest
	}
	canonical, err := next.Canonical()
	// Byte equality also rejects unknown, duplicated, missing, and differently
	// cased fields in the signed JSON, including inside key entries.
	if err != nil || !bytes.Equal(data, canonical) {
		return ErrManifest
	}
	version, _ := strconv.ParseUint(next.Version, 10, 64)
	digest := sha256.Sum256(canonical)
	t.mu.Lock()
	defer t.mu.Unlock()
	if version < t.version || (version == t.version && digest != t.digest) {
		return ErrManifest
	}
	for _, entry := range t.manifest.Keys {
		if entry.Revoked && !next.isRevoked(entry.KeyID) {
			return ErrManifest
		}
	}
	t.manifest, t.version, t.digest = next, version, digest
	return nil
}

func (m Manifest) isRevoked(id string) bool {
	for _, entry := range m.Keys {
		if entry.KeyID == id {
			return entry.Revoked
		}
	}
	return false
}

// Pin is only constructible through verified enrollment trust. It binds a
// sender to one operation and retains its public key through normal rotation.
type Pin struct {
	trust     *Trust
	operation Operation
	sender    [32]byte
}

func (t *Trust) Pin(op Operation, now time.Time) (Pin, error) {
	if t == nil || !op.valid() || op.Connection != t.connection {
		return Pin{}, ErrContext
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	second := now.Unix()
	if second < t.manifest.NotBefore || second >= t.manifest.ExpiresAt {
		return Pin{}, ErrManifest
	}
	for _, entry := range t.manifest.Keys {
		if entry.KeyID == op.SenderKeyID && !entry.Revoked && second >= entry.NotBefore && second < entry.NotAfter {
			raw, err := base64.RawURLEncoding.Strict().DecodeString(entry.PublicKey)
			if err != nil || len(raw) != 32 {
				return Pin{}, ErrKey
			}
			return Pin{trust: t, operation: op, sender: [32]byte(raw)}, nil
		}
	}
	return Pin{}, ErrKey
}
