package authbroker

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"

	"boba/internal/authbroker/refreshstore"
	"boba/internal/authproto"
)

const protocolRequestLimit = 2048

// EnableRefreshHTTP wires the signed protocol services onto the existing
// broker. The caller must construct an authoritative, restore-fenced store.
// Configure it before starting the listener.
func (b *Broker) EnableRefreshHTTP(store refreshstore.Store, key ed25519.PrivateKey, fingerprintKey [32]byte) error {
	refresh, err := NewRefreshLeases(store, b.origin.String(), key, fingerprintKey)
	if err != nil {
		return err
	}
	if _, err := b.EnableEnrollment(store, key, fingerprintKey); err != nil {
		return err
	}
	b.refresh = refresh
	return nil
}

// EnableRefreshWithManifestHTTP enables v2 sender-bound leases and publishes
// the independently root-signed sender manifest. The root private key is not
// accepted by this API; callers provide only an authenticated public root and
// immutable signed manifests.
func (b *Broker) EnableRefreshWithManifestHTTP(store refreshstore.Store, key ed25519.PrivateKey,
	fingerprintKey [32]byte, bootstrap ManifestBootstrap) error {
	if b.github == nil || b.manifest != nil || b.refresh != nil || b.enrollment != nil {
		return authproto.ErrRequest
	}
	refresh, err := NewRefreshLeases(store, b.origin.String(), key, fingerprintKey)
	if err != nil {
		return err
	}
	if bootstrap.Trust.ClientID != b.github.id ||
		authproto.Match(bootstrap.Trust.RootKeyID, authproto.Ed25519KeyID(key.Public().(ed25519.PublicKey))) {
		return authproto.ErrRequest
	}
	clientID := bootstrap.Trust.ClientID
	manifest, err := newManifestService(context.Background(), store, b.origin.String(), clientID, bootstrap, b.now())
	if err != nil {
		return err
	}
	enrollment, err := b.EnableEnrollment(store, key, fingerprintKey)
	if err != nil {
		return err
	}
	enrollment.manifest = manifest
	b.refresh, b.manifest = refresh, manifest
	return nil
}

func (b *Broker) protocolPOST(w http.ResponseWriter, r *http.Request, shape any, handle func(*http.Request, []byte) (SignedRefreshResponse, error)) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed)
		return
	}
	if len(r.Header.Values("Origin")) != 0 && !authproto.ExactHeader(r.Header, "Origin", b.origin.String()) {
		fail(w, http.StatusForbidden)
		return
	}
	if !authproto.ExactHeader(r.Header, "Content-Type", "application/json") || len(r.Header.Values("Content-Encoding")) != 0 {
		fail(w, http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > protocolRequestLimit {
		fail(w, http.StatusRequestEntityTooLarge)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, protocolRequestLimit))
	defer clear(body)
	var over *http.MaxBytesError
	switch {
	case errors.As(err, &over):
		fail(w, http.StatusRequestEntityTooLarge)
		return
	case err != nil || authproto.DecodeCanonicalProtocol(body, shape) != nil:
		fail(w, http.StatusBadRequest)
		return
	}
	response, err := handle(r, body)
	defer clear(response.Body)
	if err != nil {
		fail(w, protocolErrorStatus(err))
		return
	}
	limit := authproto.MaxJSON
	if r.URL.Path == RefreshRecoverPath {
		limit = refreshRecoveryResponseLimit
	}
	if len(response.Body) == 0 || len(response.Body) > limit ||
		len(response.Header.Values("Signature")) != 1 || len(response.Header.Values("Signature-Input")) != 1 ||
		len(response.Header.Values("Content-Digest")) != 1 {
		fail(w, http.StatusServiceUnavailable)
		return
	}
	for _, name := range []string{"Signature", "Signature-Input", "Content-Digest"} {
		w.Header().Set(name, response.Header.Get(name))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(response.Body)
}

func protocolErrorStatus(err error) int {
	switch {
	case errors.Is(err, refreshstore.ErrConflict), errors.Is(err, refreshstore.ErrReplay):
		return http.StatusConflict
	case errors.Is(err, refreshstore.ErrInvalid), errors.Is(err, authproto.ErrRequest):
		return http.StatusForbidden
	default:
		return http.StatusServiceUnavailable
	}
}

func (b *Broker) rotateUnavailable(r *http.Request, body []byte) (SignedRefreshResponse, error) {
	// No worker is configured. Reject even valid requests before consuming a nonce or
	// recording irreversible dispatch. Never expose an internal permit.
	proof, err := b.refresh.rotateProof(r, body)
	if err != nil {
		return SignedRefreshResponse{}, err
	}
	if err := b.refresh.store.CheckRotate(r.Context(), proof); err != nil {
		return SignedRefreshResponse{}, err
	}
	return SignedRefreshResponse{}, refreshstore.ErrUnavailable
}
