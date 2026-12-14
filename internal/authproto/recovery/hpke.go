package recovery

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"

	"boba/internal/authproto"
	"github.com/cloudflare/circl/hpke"
	"github.com/cloudflare/circl/kem"
)

const maxCiphertext = 4096 // refreshstore accepts at most this many sealed bytes

var suite = hpke.NewSuite(hpke.KEM_X25519_HKDF_SHA256, hpke.KDF_HKDF_SHA256, hpke.AEAD_AES128GCM)

type PrivateKey struct{ key kem.PrivateKey }

func (PrivateKey) Format(w fmt.State, _ rune)   { _, _ = io.WriteString(w, "[recovery key redacted]") }
func (PrivateKey) LogValue() slog.Value         { return slog.StringValue("[recovery key redacted]") }
func (PrivateKey) MarshalJSON() ([]byte, error) { return nil, ErrKey }

func GeneratePrivateKey() (PrivateKey, error) {
	_, key, err := hpke.KEM_X25519_HKDF_SHA256.Scheme().GenerateKeyPair()
	if err != nil {
		return PrivateKey{}, ErrKey
	}
	return PrivateKey{key}, nil
}

// ImportPrivateKey loads a key from trusted protected storage. The caller
// owns and should clear raw. PrivateKey deliberately has no export method.
func ImportPrivateKey(raw []byte) (PrivateKey, error) {
	if len(raw) != 32 || [32]byte(raw) == ([32]byte{}) {
		return PrivateKey{}, ErrKey
	}
	key, err := hpke.KEM_X25519_HKDF_SHA256.Scheme().UnmarshalBinaryPrivateKey(raw)
	if err != nil {
		return PrivateKey{}, ErrKey
	}
	return PrivateKey{key}, nil
}

func (k PrivateKey) PublicKey() ([32]byte, error) {
	if k.key == nil {
		return [32]byte{}, ErrKey
	}
	raw, err := k.key.Public().MarshalBinary()
	if err != nil || len(raw) != 32 {
		return [32]byte{}, ErrKey
	}
	return [32]byte(raw), nil
}

// ValidatePin checks that the pinned operation and private sender key are
// usable before an irreversible upstream refresh request is dispatched.
func ValidatePin(pin Pin, context Context, sender PrivateKey, now time.Time) error {
	if pin.trust == nil || pin.operation != context.Operation || !validTime(now.Unix()) ||
		now.Unix() >= context.RecoveryExpires {
		return ErrContext
	}
	public, err := sender.PublicKey()
	if err != nil || public != pin.sender {
		return ErrKey
	}
	keyID, err := SenderKeyID(public[:])
	if err != nil || !authproto.Match(keyID, context.SenderKeyID) {
		return ErrKey
	}
	pin.trust.mu.RLock()
	defer pin.trust.mu.RUnlock()
	if pin.trust.manifest.isRevoked(context.SenderKeyID) {
		return ErrKey
	}
	return nil
}

func publicKey(raw []byte) (kem.PublicKey, error) {
	if !canonicalX25519(raw) {
		return nil, ErrKey
	}
	curve := ecdh.X25519()
	public, err := curve.NewPublicKey(raw)
	if err != nil {
		return nil, ErrKey
	}
	// A fixed scalar is used only for validation. crypto/ecdh rejects an
	// all-zero shared secret for low-order inputs. This value never enters HPKE.
	probe, err := curve.NewPrivateKey(append([]byte{1}, make([]byte, 31)...))
	if err != nil {
		return nil, ErrKey
	}
	shared, err := probe.ECDH(public)
	clear(shared)
	if err != nil {
		return nil, ErrKey
	}
	key, err := hpke.KEM_X25519_HKDF_SHA256.Scheme().UnmarshalBinaryPublicKey(raw)
	if err != nil {
		return nil, ErrKey
	}
	return key, nil
}

// Boba pins a single representation of the little-endian u-coordinate.
// Reject values >= 2^255-19 instead of relying on RFC 7748 reduction/masking.
func canonicalX25519(raw []byte) bool {
	if len(raw) != 32 || raw[31] > 0x7f {
		return false
	}
	if raw[31] < 0x7f {
		return true
	}
	for _, b := range raw[1:31] {
		if b < 0xff {
			return true
		}
	}
	return raw[0] < 0xed
}

// SenderKeyID is the RFC 7638 thumbprint of the RFC 8037 X25519 OKP JWK.
func SenderKeyID(raw []byte) (string, error) {
	if _, err := publicKey(raw); err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	thumbprint := sha256.Sum256([]byte(`{"crv":"X25519","kty":"OKP","x":"` + encoded + `"}`))
	return base64.RawURLEncoding.EncodeToString(thumbprint[:]), nil
}

type Envelope struct {
	SenderKeyID     string
	RecoveryExpires int64
	EncapsulatedKey [32]byte
	Ciphertext      []byte
}

func (Envelope) Format(w fmt.State, _ rune) { _, _ = io.WriteString(w, "[recovery envelope redacted]") }
func (Envelope) LogValue() slog.Value       { return slog.StringValue("[recovery envelope redacted]") }

type Result struct {
	AccessExpires  int64  `json:"access_expires"`
	AccessToken    string `json:"access_token"`
	AccountID      string `json:"account_id"`
	CommitReceipt  string `json:"commit_receipt"`
	RefreshExpires int64  `json:"refresh_expires"`
	RefreshToken   string `json:"refresh_token"`
}

type resultJSON Result

func (Result) Format(w fmt.State, _ rune)   { _, _ = io.WriteString(w, "[recovery result redacted]") }
func (Result) LogValue() slog.Value         { return slog.StringValue("[recovery result redacted]") }
func (Result) MarshalJSON() ([]byte, error) { return nil, ErrEnvelope }

func (r Result) valid(account string) bool {
	return r.AccountID == account && validTime(r.AccessExpires) && validTime(r.RefreshExpires) &&
		authproto.ValidGitHubToken(r.AccessToken) && authproto.ValidGitHubToken(r.RefreshToken) &&
		!authproto.Match(r.AccessToken, r.RefreshToken) && authproto.Valid(r.CommitReceipt)
}

func Seal(pin Pin, context Context, sender PrivateKey, recipient []byte, result Result, now time.Time) (Envelope, error) {
	if pin.trust == nil || pin.operation != context.Operation || !validTime(now.Unix()) || now.Unix() >= context.RecoveryExpires {
		return Envelope{}, ErrContext
	}
	if !result.valid(context.AccountID) || result.AccessExpires <= now.Unix() || result.RefreshExpires <= now.Unix() {
		return Envelope{}, ErrEnvelope
	}
	aad, err := context.Canonical()
	if err != nil {
		return Envelope{}, err
	}
	pin.trust.mu.RLock()
	defer pin.trust.mu.RUnlock()
	public, err := sender.PublicKey()
	if err != nil || public != pin.sender || pin.trust.manifest.isRevoked(context.SenderKeyID) {
		return Envelope{}, ErrKey
	}
	pk, err := publicKey(recipient)
	if err != nil {
		return Envelope{}, err
	}
	plaintext, err := json.Marshal(resultJSON(result))
	if err != nil {
		return Envelope{}, ErrEnvelope
	}
	defer clear(plaintext)
	enc, ct, err := sealAuth(rand.Reader, sender.key, pk, []byte(Info), aad, plaintext)
	if err != nil || len(enc) != 32 || len(ct) > maxCiphertext {
		return Envelope{}, ErrEnvelope
	}
	return Envelope{SenderKeyID: context.SenderKeyID, RecoveryExpires: context.RecoveryExpires, EncapsulatedKey: [32]byte(enc), Ciphertext: ct}, nil
}

func Open(pin Pin, context Context, recipient PrivateKey, envelope Envelope, now time.Time) (Result, error) {
	if pin.trust == nil || pin.operation != context.Operation || !validTime(now.Unix()) || now.Unix() >= context.RecoveryExpires ||
		context.RecoveryExpires != envelope.RecoveryExpires || !authproto.Match(context.SenderKeyID, envelope.SenderKeyID) {
		return Result{}, ErrContext
	}
	if recipient.key == nil || len(envelope.Ciphertext) < 17 || len(envelope.Ciphertext) > maxCiphertext {
		return Result{}, ErrEnvelope
	}
	aad, err := context.Canonical()
	if err != nil {
		return Result{}, err
	}
	pin.trust.mu.RLock()
	defer pin.trust.mu.RUnlock()
	if pin.trust.manifest.isRevoked(context.SenderKeyID) {
		return Result{}, ErrKey
	}
	sender, err := publicKey(pin.sender[:])
	if err != nil {
		return Result{}, err
	}
	if _, err := publicKey(envelope.EncapsulatedKey[:]); err != nil {
		return Result{}, ErrEnvelope
	}
	plaintext, err := openAuth(recipient.key, sender, []byte(Info), aad, envelope.EncapsulatedKey[:], envelope.Ciphertext)
	if err != nil {
		return Result{}, ErrEnvelope
	}
	defer clear(plaintext)
	var result resultJSON
	if authproto.Decode(plaintext, &result) != nil || !Result(result).valid(context.AccountID) {
		return Result{}, ErrEnvelope
	}
	// An otherwise recoverable pair may have expired access while in storage.
	// The coordinator will persist and acknowledge it before deciding on reuse.
	return Result(result), nil
}

func sealAuth(random io.Reader, sender kem.PrivateKey, recipient kem.PublicKey, info, aad, plaintext []byte) ([]byte, []byte, error) {
	s, err := suite.NewSender(recipient, info)
	if err != nil {
		return nil, nil, ErrKey
	}
	enc, sealer, err := s.SetupAuth(random, sender)
	if err != nil {
		return nil, nil, ErrEnvelope
	}
	ciphertext, err := sealer.Seal(plaintext, aad)
	if err != nil {
		return nil, nil, ErrEnvelope
	}
	return enc, ciphertext, nil
}

func openAuth(recipient kem.PrivateKey, sender kem.PublicKey, info, aad, enc, ciphertext []byte) ([]byte, error) {
	r, err := suite.NewReceiver(recipient, info)
	if err != nil {
		return nil, ErrKey
	}
	opener, err := r.SetupAuth(enc, sender)
	if err != nil {
		return nil, ErrEnvelope
	}
	plaintext, err := opener.Open(ciphertext, aad)
	if err != nil {
		return nil, ErrEnvelope
	}
	return plaintext, nil
}
