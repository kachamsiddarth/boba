package authproto

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"strconv"
)

const (
	ManifestTrustProtocol   = "boba-github-manifest-trust-v1"
	ManifestHeadProtocol    = "boba-github-manifest-head-v1"
	ManifestHeadPath        = "/v1/github/refresh/manifest/head"
	ManifestVersionPath     = "/v1/github/refresh/manifest/"
	ManifestHeadTag         = "boba-refresh-manifest-head-v1"
	ManifestLeaseV2Tag      = "boba-refresh-lease-v2"
	ManifestLeaseProtocol   = "boba-github-refresh-lease-v2"
	ManifestMaxBytes        = 32 << 10
	ManifestHTTPMaxBytes    = 48 << 10
	ManifestSignatureHeader = "Boba-Manifest-Signature"
	ManifestRootKeyIDHeader = "Boba-Manifest-Root-Key-ID"
)

// ManifestTrust is an Ed25519 HPKE-manifest root authenticated as part of the
// broker-signed enrollment response. It is deliberately distinct from the
// broker protocol response key.
type ManifestTrust struct {
	Algorithm     string `json:"algorithm"`
	ClientID      string `json:"client_id"`
	NotBefore     int64  `json:"not_before"`
	Origin        string `json:"origin"`
	Protocol      string `json:"protocol"`
	RootEpoch     string `json:"root_epoch"`
	RootKeyID     string `json:"root_key_id"`
	RootPublicKey string `json:"root_public_key"`
}

func (m ManifestTrust) Valid() bool {
	canonical, err := Origin(m.Origin)
	if err != nil || canonical.String() != m.Origin || m.Protocol != ManifestTrustProtocol || m.Algorithm != "Ed25519" ||
		!ValidGitHubClientID(m.ClientID) || m.NotBefore <= 0 || m.NotBefore > 253402300799 ||
		!canonicalDecimal(m.RootEpoch, false) || !Valid(m.RootKeyID) || !Valid(m.RootPublicKey) {
		return false
	}
	public, err := base64.RawURLEncoding.Strict().DecodeString(m.RootPublicKey)
	return err == nil && len(public) == ed25519.PublicKeySize && [32]byte(public) != ([32]byte{}) &&
		Match(m.RootKeyID, Ed25519KeyID(ed25519.PublicKey(public)))
}

// ManifestHead is the protocol-key-authenticated pointer to the current
// manifest. The manifest itself remains signed only by ManifestTrust.
type ManifestHead struct {
	ClientID        string `json:"client_id"`
	ManifestDigest  string `json:"manifest_digest"`
	ManifestVersion string `json:"manifest_version"`
	Origin          string `json:"origin"`
	RootEpoch       string `json:"root_epoch"`
	RootKeyID       string `json:"root_key_id"`
}

func (h ManifestHead) Valid() bool {
	origin, err := Origin(h.Origin)
	if err != nil || origin.String() != h.Origin || !ValidGitHubClientID(h.ClientID) ||
		!canonicalDecimal(h.RootEpoch, false) || !canonicalDecimal(h.ManifestVersion, false) ||
		!Valid(h.RootKeyID) || !Valid(h.ManifestDigest) {
		return false
	}
	digest, err := base64.RawURLEncoding.Strict().DecodeString(h.ManifestDigest)
	return err == nil && len(digest) == sha256.Size
}

func (h ManifestHead) MatchesTrust(trust ManifestTrust) bool {
	return h.Valid() && trust.Valid() && h.Origin == trust.Origin && h.ClientID == trust.ClientID &&
		h.RootEpoch == trust.RootEpoch && Match(h.RootKeyID, trust.RootKeyID)
}

type ManifestHeadRequest struct {
	AccountID          string `json:"account_id"`
	ClientID           string `json:"client_id"`
	ConnectionID       string `json:"connection_id"`
	ExpectedGeneration string `json:"expected_generation"`
	Expires            int64  `json:"expires"`
	Issued             int64  `json:"issued"`
	Origin             string `json:"origin"`
	RequestNonce       string `json:"request_nonce"`
	SigningKeyID       string `json:"signing_key_id"`
}

func (r ManifestHeadRequest) Valid() bool {
	origin, err := Origin(r.Origin)
	generation, generationErr := strconv.ParseUint(r.ExpectedGeneration, 10, 64)
	return err == nil && origin.String() == r.Origin && ValidGitHubAccountID(r.AccountID) &&
		ValidGitHubClientID(r.ClientID) && Valid(r.ConnectionID) && Valid(r.RequestNonce) &&
		Valid(r.SigningKeyID) && generationErr == nil && strconv.FormatUint(generation, 10) == r.ExpectedGeneration &&
		r.Issued > 0 && r.Expires > r.Issued && r.Expires-r.Issued <= 60
}

type ManifestHeadResponse struct {
	ManifestHead
	IssuedAt     int64  `json:"issued_at"`
	Protocol     string `json:"protocol"`
	RequestNonce string `json:"request_nonce"`
}

func (r ManifestHeadResponse) ValidFor(request ManifestHeadRequest, now int64) bool {
	return request.Valid() && r.ManifestHead.Valid() && r.Protocol == ManifestHeadProtocol && r.IssuedAt > 0 &&
		r.IssuedAt <= now+10 && now-r.IssuedAt <= 60 && r.Origin == request.Origin &&
		r.ClientID == request.ClientID && Match(r.RequestNonce, request.RequestNonce)
}

// Ed25519KeyID returns the RFC 7638 thumbprint of an RFC 8037 OKP Ed25519 JWK.
// The same helper is used for protocol response keys and manifest roots.
func Ed25519KeyID(public ed25519.PublicKey) string {
	if len(public) != ed25519.PublicKeySize || [32]byte(public) == ([32]byte{}) {
		return ""
	}
	jwk := `{"crv":"Ed25519","kty":"OKP","x":"` + base64.RawURLEncoding.EncodeToString(public) + `"}`
	sum := sha256.Sum256([]byte(jwk))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func canonicalDecimal(value string, allowZero bool) bool {
	n, err := strconv.ParseUint(value, 10, 64)
	return err == nil && (allowZero || n > 0) && strconv.FormatUint(n, 10) == value
}

func validDigest(value string) bool {
	if !Valid(value) {
		return false
	}
	digest, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(digest) == sha256.Size
}

func (ManifestTrust) Format(w fmt.State, _ rune) {
	_, _ = io.WriteString(w, "[manifest trust redacted]")
}
func (ManifestTrust) LogValue() slog.Value      { return slog.StringValue("[manifest trust redacted]") }
func (ManifestHead) Format(w fmt.State, _ rune) { _, _ = io.WriteString(w, "[manifest head redacted]") }
func (ManifestHead) LogValue() slog.Value       { return slog.StringValue("[manifest head redacted]") }

func (h ManifestHead) Version() uint64 {
	v, _ := strconv.ParseUint(h.ManifestVersion, 10, 64)
	return v
}

func (h ManifestHead) DigestBytes() [32]byte {
	var out [32]byte
	b, _ := base64.RawURLEncoding.Strict().DecodeString(h.ManifestDigest)
	copy(out[:], b)
	return out
}

func (m ManifestTrust) RootBytes() (ed25519.PublicKey, error) {
	if !m.Valid() {
		return nil, ErrRequest
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(m.RootPublicKey)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, ErrRequest
	}
	return ed25519.PublicKey(b), nil
}
