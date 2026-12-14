package authproto

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/base64"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const components = `("@method" "@target-uri" "content-type" "content-digest")`

var signatureInput = regexp.MustCompile(`^boba=` + regexp.QuoteMeta(components) +
	`;created=([1-9][0-9]{0,11});expires=([1-9][0-9]{0,11});nonce="([A-Za-z0-9_-]{43})";keyid="([A-Za-z0-9_-]{43})";alg="ecdsa-p256-sha256";tag="boba-auth-v1"$`)

// Signer is satisfied by the Milestone 1 CNG-backed signing key.
type Signer interface {
	PublicKey(context.Context) (*ecdsa.PublicKey, error)
	SignDigest(context.Context, []byte) ([]byte, error)
}

// PublicKey is the RFC 7638 P-256 JWK subset used by this protocol.
type PublicKey struct {
	Crv string `json:"crv"`
	Kty string `json:"kty"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func NewPublicKey(key *ecdsa.PublicKey) (PublicKey, error) {
	if key == nil || key.Curve != elliptic.P256() || key.X == nil || key.Y == nil || !key.Curve.IsOnCurve(key.X, key.Y) {
		return PublicKey{}, ErrRequest
	}
	return PublicKey{Crv: "P-256", Kty: "EC", X: base64.RawURLEncoding.EncodeToString(key.X.FillBytes(make([]byte, 32))), Y: base64.RawURLEncoding.EncodeToString(key.Y.FillBytes(make([]byte, 32)))}, nil
}

func (key PublicKey) ECDSA() (*ecdsa.PublicKey, error) {
	if key.Crv != "P-256" || key.Kty != "EC" || !Valid(key.X) || !Valid(key.Y) {
		return nil, ErrRequest
	}
	x, _ := base64.RawURLEncoding.Strict().DecodeString(key.X)
	y, _ := base64.RawURLEncoding.Strict().DecodeString(key.Y)
	p := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
	if !p.Curve.IsOnCurve(p.X, p.Y) {
		return nil, ErrRequest
	}
	return p, nil
}

func (key PublicKey) ID() string {
	// The four required JWK members are ordered lexicographically.
	canonical := fmt.Sprintf(`{"crv":"%s","kty":"%s","x":"%s","y":"%s"}`, key.Crv, key.Kty, key.X, key.Y)
	hash := sha256.Sum256([]byte(canonical))
	return base64.RawURLEncoding.EncodeToString(hash[:])
}

func contentDigest(data []byte) string {
	digest := sha256.Sum256(data)
	return "sha-256=:" + base64.StdEncoding.EncodeToString(digest[:]) + ":"
}

func signatureBase(target, digest, params string) string {
	return "\"@method\": POST\n\"@target-uri\": " + target +
		"\n\"content-type\": application/json\n\"content-digest\": " + digest + "\n\"@signature-params\": " + params
}

func Sign(r *http.Request, body []byte, signer Signer, key PublicKey, nonce Nonce) error {
	if !Valid(nonce.Value) || nonce.Expires <= nonce.Issued || nonce.Expires-nonce.Issued > 60 ||
		r.Method != http.MethodPost || r.URL.Scheme != "https" || r.URL.RawQuery != "" {
		return ErrRequest
	}
	params := fmt.Sprintf(`%s;created=%d;expires=%d;nonce="%s";keyid="%s";alg="ecdsa-p256-sha256";tag="boba-auth-v1"`,
		components, nonce.Issued, nonce.Expires, nonce.Value, key.ID())
	digest := contentDigest(body)
	hashed := sha256.Sum256([]byte(signatureBase(r.URL.String(), digest, params)))
	der, err := signer.SignDigest(r.Context(), hashed[:])
	if err != nil {
		return err
	}
	var pair struct{ R, S *big.Int }
	tail, err := asn1.Unmarshal(der, &pair)
	order := elliptic.P256().Params().N
	if err != nil || len(tail) != 0 || pair.R == nil || pair.S == nil ||
		pair.R.Sign() <= 0 || pair.S.Sign() <= 0 || pair.R.Cmp(order) >= 0 || pair.S.Cmp(order) >= 0 {
		return ErrRequest
	}
	var raw [64]byte
	pair.R.FillBytes(raw[:32])
	pair.S.FillBytes(raw[32:])
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Content-Digest", digest)
	r.Header.Set("Signature-Input", "boba="+params)
	r.Header.Set("Signature", "boba=:"+base64.StdEncoding.EncodeToString(raw[:])+":")
	return nil
}

// Verify checks the exact RFC 9421 profile against the configured public origin.
// The broker consumes the nonce atomically with the matching operation.
func Verify(r *http.Request, body []byte, target string, key PublicKey, nonce Nonce, now time.Time) bool {
	inputs, signatures := r.Header.Values("Signature-Input"), r.Header.Values("Signature")
	if len(inputs) != 1 || len(signatures) != 1 || r.Method != http.MethodPost ||
		!ExactHeader(r.Header, "Content-Type", "application/json") {
		return false
	}
	fields := signatureInput.FindStringSubmatch(inputs[0])
	if fields == nil || !Valid(fields[3]) || !Match(nonce.Value, fields[3]) || !Match(key.ID(), fields[4]) {
		return false
	}
	created, _ := strconv.ParseInt(fields[1], 10, 64)
	expires, _ := strconv.ParseInt(fields[2], 10, 64)
	if created < nonce.Issued-10 || created > now.Unix()+10 || expires <= created ||
		expires-created > 60 || expires > nonce.Expires || now.Unix() >= expires {
		return false
	}
	digest := contentDigest(body)
	if !ExactHeader(r.Header, "Content-Digest", digest) {
		return false
	}
	sig := signatures[0]
	if !strings.HasPrefix(sig, "boba=:") || !strings.HasSuffix(sig, ":") || len(sig) != 95 {
		return false
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(sig[6 : len(sig)-1])
	if err != nil || len(raw) != 64 {
		return false
	}
	public, err := key.ECDSA()
	if err != nil {
		return false
	}
	hash := sha256.Sum256([]byte(signatureBase(target, digest, inputs[0][5:])))
	return ecdsa.Verify(public, hash[:], new(big.Int).SetBytes(raw[:32]), new(big.Int).SetBytes(raw[32:]))
}

// VerifyChallengeRequest additionally binds the client-authored nonce lifetime
// to the exact signed parameters before it can mint a server challenge.
func VerifyChallengeRequest(r *http.Request, body []byte, target string, key PublicKey, nonce Nonce, now time.Time) bool {
	if !Verify(r, body, target, key, nonce, now) {
		return false
	}
	fields := signatureInput.FindStringSubmatch(r.Header.Get("Signature-Input"))
	return fields != nil && fields[1] == strconv.FormatInt(nonce.Issued, 10) && fields[2] == strconv.FormatInt(nonce.Expires, 10)
}
