package authproto

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIndependentP256RequestSignature(t *testing.T) {
	// Fixture generated with Node/OpenSSL's ECDSA IEEE-P1363 output over an
	// independently assembled RFC 9421 signature base. No private key is retained.
	key := PublicKey{Crv: "P-256", Kty: "EC", X: "Zp4uiEe-Uxdbv2IKhdSP2BSU3nBT4VeI-09y1gshm_g", Y: "4sOh6MQzyvQiENgV8TqyFnx7sEgIzFE3ZwBg9dmXTXI"}
	const id = "GfTaoSUUc8LEiJYyNbo5Z3KUNCJrkKpwaVwtKyb3kGE"
	const nonce = "CQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQk"
	const target = "https://broker.example/v1/github/test-vector"
	body := []byte(`{"proof":"fixture"}`)
	req := httptest.NewRequest(http.MethodPost, target, nil)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Digest", "sha-256=:W7U+2R1BdeWsbssurHt+/rmztnu9Mdmj8nJ2pesSmG8=:")
	req.Header.Set("Signature-Input", `boba=("@method" "@target-uri" "content-type" "content-digest");created=1800000000;expires=1800000060;nonce="`+nonce+`";keyid="`+id+`";alg="ecdsa-p256-sha256";tag="boba-auth-v1"`)
	req.Header.Set("Signature", "boba=:Gs9/W/sydDgXI0w+RYKkeTCWX/VGoIB4//B0keq8/CBpbzeaiU6sjAV/PHH3a/43FTro2SIK/t21B8rEtnraqw==:")
	challenge := Nonce{Value: nonce, Issued: 1800000000, Expires: 1800000060}
	now := time.Unix(1800000001, 0)
	if key.ID() != id || !Verify(req, body, target, key, challenge, now) {
		t.Fatal("independent RFC signature fixture rejected")
	}
	if Verify(req, body, target, key, challenge, time.Unix(challenge.Expires, 0)) {
		t.Fatal("expired signature accepted")
	}
	if Verify(req, body, target+"/another-route", key, challenge, now) ||
		Verify(req, []byte(`{"proof":"changed"}`), target, key, challenge, now) {
		t.Fatal("signature was accepted with a substituted URI or body")
	}
	req.Header.Add("Signature", req.Header.Get("Signature"))
	if Verify(req, body, target, key, challenge, now) {
		t.Fatal("ambiguous signature accepted")
	}
}
