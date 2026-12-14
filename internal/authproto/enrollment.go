package authproto

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
)

const (
	EnrollmentGrantTag      = "boba-enrollment-grant-v1"
	EnrollmentChallengeTag  = "boba-enrollment-challenge-v1"
	EnrollmentActiveTag     = "boba-enrollment-active-v1"
	EnrollmentChallengePath = "/v1/github/enrollment/challenge"
	EnrollmentActivatePath  = "/v1/github/enrollment/activate"
)

type EnrollmentGrant struct {
	Origin        string         `json:"origin"`
	ID            string         `json:"id"`
	Receipt       string         `json:"receipt"`
	Expires       int64          `json:"expires_at"`
	ProtocolKey   string         `json:"protocol_key"`
	ManifestTrust *ManifestTrust `json:"manifest_trust,omitempty"`
	ManifestHead  *ManifestHead  `json:"manifest_head,omitempty"`
}

func (EnrollmentGrant) Format(w fmt.State, _ rune) {
	_, _ = io.WriteString(w, "[enrollment grant redacted]")
}
func (EnrollmentGrant) LogValue() slog.Value { return slog.StringValue("[enrollment grant redacted]") }

func (g EnrollmentGrant) PublicKey() ed25519.PublicKey {
	if !Valid(g.ProtocolKey) {
		return nil
	}
	key, _ := base64.RawURLEncoding.Strict().DecodeString(g.ProtocolKey)
	if [32]byte(key) == ([32]byte{}) {
		return nil
	}
	return ed25519.PublicKey(key)
}

func (g EnrollmentGrant) Valid() bool {
	_, err := Origin(g.Origin)
	if err != nil || !Valid(g.ID) || !Valid(g.Receipt) || g.Expires <= 0 || g.Expires > 253402300799 || g.PublicKey() == nil {
		return false
	}
	if g.ManifestTrust == nil && g.ManifestHead == nil {
		return true // Version-1/2 saved enrollments remain readable.
	}
	if g.ManifestTrust == nil || g.ManifestHead == nil || !g.ManifestTrust.Valid() || !g.ManifestHead.Valid() {
		return false
	}
	return g.ManifestTrust.Origin == g.Origin && g.ManifestHead.Origin == g.Origin &&
		g.ManifestTrust.ClientID == g.ManifestHead.ClientID &&
		g.ManifestTrust.RootEpoch == g.ManifestHead.RootEpoch &&
		Match(g.ManifestTrust.RootKeyID, g.ManifestHead.RootKeyID) &&
		!Match(g.ManifestTrust.RootKeyID, Ed25519KeyID(g.PublicKey())) &&
		!Match(g.ManifestTrust.RootPublicKey, g.ProtocolKey)
}

type EnrollmentScope struct {
	Origin       string `json:"origin"`
	ClientID     string `json:"client_id"`
	AccountID    string `json:"account_id"`
	ConnectionID string `json:"connection_id"`
	EnrollmentID string `json:"enrollment_id"`
	KeyID        string `json:"key_id"`
	Generation   uint64 `json:"generation"`
}

type EnrollmentChallenge struct {
	EnrollmentScope
	Nonce
}

type EnrollmentActivation struct {
	EnrollmentScope
	Nonce   string `json:"nonce"`
	Receipt string `json:"receipt"`
}

func (EnrollmentActivation) Format(w fmt.State, _ rune) {
	_, _ = io.WriteString(w, "[enrollment activation redacted]")
}
func (EnrollmentActivation) LogValue() slog.Value {
	return slog.StringValue("[enrollment activation redacted]")
}

type EnrollmentActive struct {
	EnrollmentScope
	Active bool `json:"active"`
}
