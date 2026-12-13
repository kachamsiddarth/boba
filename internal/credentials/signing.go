package credentials

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

// WithTemporarySigningKey provides a non-exportable local key without creating
// a credential profile. A process crash can leave the unreferenced key behind.
func (s *Store) WithTemporarySigningKey(ctx context.Context, use func(SigningKey) error) (err error) {
	if use == nil {
		return ErrUpdateAborted
	}
	key, err := createSigningKey(ctx, s.keys)
	if err != nil {
		return err
	}
	defer func() {
		if cleanup := s.keys.delete(key.ref); cleanup != nil {
			err = errors.Join(err, ErrKeyCleanup)
		}
	}()
	return use(key)
}

func createSigningKey(ctx context.Context, keys keyVault) (SigningKey, error) {
	if err := ctx.Err(); err != nil {
		return SigningKey{}, err
	}
	var id [16]byte
	rand.Read(id[:])
	ref := KeyRef(hex.EncodeToString(id[:]))
	if err := keys.create(ref); err != nil {
		return SigningKey{}, ErrKeyUnavailable
	}
	return SigningKey{ref: ref, keys: keys}, nil
}

// SigningKey references a persisted P-256 key. It holds no private key bytes
// or live native handles.
type SigningKey struct {
	ref  KeyRef
	keys keyVault
}

func (s *Store) OpenSigningKey(ctx context.Context, ref KeyRef) (SigningKey, error) {
	if !keyPattern.MatchString(string(ref)) {
		return SigningKey{}, ErrInvalidProfile
	}
	key := SigningKey{ref: ref, keys: s.keys}
	if _, err := key.PublicKey(ctx); err != nil {
		return SigningKey{}, err
	}
	return key, nil
}

func (k SigningKey) Reference() KeyRef { return k.ref }

func (k SigningKey) PublicKey(ctx context.Context) (*ecdsa.PublicKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if k.keys == nil {
		return nil, ErrKeyUnavailable
	}
	key, err := k.keys.public(k.ref)
	return key, sanitize(err, ErrKeyUnavailable, ErrKeyNotFound)
}

// SignDigest signs a SHA-256 digest and returns an ASN.1 DER ECDSA signature.
func (k SigningKey) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if k.keys == nil || len(digest) != sha256.Size {
		return nil, ErrKeyUnavailable
	}
	der, err := k.keys.sign(k.ref, digest)
	return der, sanitize(err, ErrKeyUnavailable, ErrKeyNotFound)
}
