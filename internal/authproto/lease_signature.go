package authproto

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
)

const leaseResponseComponents = `("@status" "content-digest" "@method";req "@target-uri";req "content-digest";req)`

var leaseResponseInput = regexp.MustCompile(`^boba=` + regexp.QuoteMeta(leaseResponseComponents) +
	`;created=([1-9][0-9]{0,11});expires=([1-9][0-9]{0,11});keyid="([A-Za-z0-9_-]{43})";alg="ed25519";tag="(boba-refresh-lease-v1|boba-refresh-terminal-v1|boba-enrollment-grant-v1|boba-enrollment-challenge-v1|boba-enrollment-active-v1)"$`)

const (
	LeaseSignatureTag    = "boba-refresh-lease-v1"
	TerminalSignatureTag = "boba-refresh-terminal-v1"
)

func leaseSignerID(key ed25519.PublicKey) string {
	jwk := `{"crv":"Ed25519","kty":"OKP","x":"` + base64.RawURLEncoding.EncodeToString(key) + `"}`
	sum := sha256.Sum256([]byte(jwk))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func leaseResponseBase(body, requestBody []byte, target, params string) []byte {
	return []byte("\"@status\": 200\n\"content-digest\": " + contentDigest(body) +
		"\n\"@method\";req: POST\n\"@target-uri\";req: " + target +
		"\n\"content-digest\";req: " + contentDigest(requestBody) + "\n\"@signature-params\": " + params)
}

// SignLeaseResponse implements the narrow RFC 9421 response profile for the
// supplied, already verified POST. The signed status is always 200.
func SignLeaseResponse(key ed25519.PrivateKey, body, requestBody []byte, target, tag string, now int64) (http.Header, error) {
	if len(key) != ed25519.PrivateKeySize || now <= 0 || now > 253402300739 {
		return nil, ErrRequest
	}
	h := make(http.Header)
	params := fmt.Sprintf(`%s;created=%d;expires=%d;keyid="%s";alg="ed25519";tag="%s"`,
		leaseResponseComponents, now, now+60, leaseSignerID(key.Public().(ed25519.PublicKey)), tag)
	if !leaseResponseInput.MatchString("boba=" + params) {
		return nil, ErrRequest
	}
	signature := ed25519.Sign(key, leaseResponseBase(body, requestBody, target, params))
	h.Set("Content-Digest", contentDigest(body))
	h.Set("Signature-Input", "boba="+params)
	h.Set("Signature", "boba=:"+base64.StdEncoding.EncodeToString(signature)+":")
	return h, nil
}

// VerifyLeaseResponse uses an enrollment-pinned key and the exact outstanding
// request target and body. The request body contains its fresh broker nonce.
func VerifyLeaseResponse(key ed25519.PublicKey, status int, h http.Header, body, requestBody []byte, target, tag string, now int64) bool {
	if len(key) != ed25519.PublicKeySize || status != http.StatusOK || !ExactHeader(h, "Content-Digest", contentDigest(body)) {
		return false
	}
	input, sig := h.Values("Signature-Input"), h.Values("Signature")
	if len(input) != 1 || len(sig) != 1 {
		return false
	}
	f := leaseResponseInput.FindStringSubmatch(input[0])
	if f == nil || f[4] != tag || !Match(f[3], leaseSignerID(key)) {
		return false
	}
	created, _ := strconv.ParseInt(f[1], 10, 64)
	expires, _ := strconv.ParseInt(f[2], 10, 64)
	if created > now+10 || expires != created+60 || now >= expires {
		return false
	}
	s := sig[0]
	if len(s) != 95 || s[:6] != "boba=:" || s[len(s)-1] != ':' {
		return false
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(s[6 : len(s)-1])
	return err == nil && ed25519.Verify(key, leaseResponseBase(body, requestBody, target, input[0][5:]), raw)
}
