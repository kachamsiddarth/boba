package authbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/authproto"
)

const testOrigin = "https://broker.example"

type signer struct{ key *ecdsa.PrivateKey }

func (s signer) PublicKey(context.Context) (*ecdsa.PublicKey, error) { return &s.key.PublicKey, nil }
func (s signer) SignDigest(_ context.Context, digest []byte) ([]byte, error) {
	return ecdsa.SignASN1(rand.Reader, s.key, digest)
}

type fixture struct {
	b                                   *Broker
	now                                 *time.Time
	signer                              signer
	key                                 authproto.PublicKey
	id, launch, proof, secret, verifier string
	cookie                              *http.Cookie
}

func newFixture(t *testing.T, b *Broker) *fixture {
	t.Helper()
	if b == nil {
		var err error
		b, err = New(testOrigin)
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Unix(1_800_000_000, 0)
	b.now = func() time.Time { return now }
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := authproto.NewPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{b: b, now: &now, signer: signer{key}, key: pub, proof: authproto.Random(), secret: authproto.Random(), verifier: authproto.Random()}
	r := jsonRequest(t, "/v1/github/transactions", authproto.Create{Port: 55001, PathNonce: authproto.Random(), StartHash: authproto.Commitment(f.proof), RedeemHash: authproto.Commitment(f.secret), PKCE: authproto.PKCE(f.verifier), Key: pub})
	r.RemoteAddr = "127.0.0.1:48122"
	response := f.call(r)
	var tx authproto.Created
	if response.Code != 201 || authproto.Decode(response.Body.Bytes(), &tx) != nil {
		t.Fatalf("create = %d", response.Code)
	}
	f.id, f.launch = tx.ID, tx.Launch
	return f
}
func jsonRequest(t *testing.T, path string, value any) *http.Request {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, testOrigin+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	return req
}
func formRequest(path, origin string, values url.Values) *http.Request {
	r := httptest.NewRequest(http.MethodPost, testOrigin+path, strings.NewReader(values.Encode()))
	r.Header.Set("Origin", origin)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}
func (f *fixture) call(r *http.Request) *httptest.ResponseRecorder {
	// Model the origin-form request delivered by net/http after TLS termination.
	r.RequestURI = r.URL.RequestURI()
	r.URL.Scheme, r.URL.Host = "", ""
	w := httptest.NewRecorder()
	f.b.ServeHTTP(w, r)
	return w
}
func (f *fixture) begin(t *testing.T, decision string) string {
	t.Helper()
	path := authproto.StartPath(f.launch)
	bad := f.call(formRequest(path, authproto.Loopback(55002), url.Values{"proof": {f.proof}}))
	if bad.Code != 409 {
		t.Fatalf("wrong start origin = %d", bad.Code)
	}
	start := f.call(formRequest(path, authproto.Loopback(55001), url.Values{"proof": {f.proof}}))
	if start.Code != 303 || len(start.Result().Cookies()) != 1 {
		t.Fatalf("begin = %d", start.Code)
	}
	if f.call(formRequest(path, authproto.Loopback(55001), url.Values{"proof": {f.proof}})).Code != 409 {
		t.Fatal("start proof replay passed")
	}
	f.cookie = start.Result().Cookies()[0]
	r := formRequest(start.Header().Get("Location"), testOrigin, url.Values{"decision": {decision}})
	r.AddCookie(f.cookie)
	response := f.call(r)
	if response.Code != 303 {
		t.Fatalf("fake issuer = %d", response.Code)
	}
	return response.Header().Get("Location")
}
func (f *fixture) callback(t *testing.T, callback string) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, testOrigin+callback, nil)
	r.AddCookie(f.cookie)
	response := f.call(r)
	if response.Code != 303 {
		t.Fatalf("callback = %d", response.Code)
	}
	u, err := url.Parse(response.Header().Get("Location"))
	if err != nil || u.RawQuery != "" || u.Host != "127.0.0.1:55001" {
		t.Fatal("unsafe finish redirect")
	}
	ticket := strings.TrimPrefix(u.Fragment, "ticket=")
	if !authproto.Valid(ticket) {
		t.Fatal("missing ticket")
	}
	return ticket
}
func (f *fixture) challenge(t *testing.T, operation string) authproto.Nonce {
	t.Helper()
	w := f.call(jsonRequest(t, authproto.Transaction(f.id)+"/challenge", authproto.Challenge{Operation: operation, Secret: f.secret}))
	var nonce authproto.Nonce
	if w.Code != 200 || authproto.Decode(w.Body.Bytes(), &nonce) != nil {
		t.Fatalf("challenge=%d", w.Code)
	}
	return nonce
}
func (f *fixture) signed(t *testing.T, op string, nonce authproto.Nonce, input any) *http.Request {
	t.Helper()
	b, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, testOrigin+authproto.Transaction(f.id)+"/"+op, bytes.NewReader(b))
	if err := authproto.Sign(r, b, f.signer, f.key, nonce); err != nil {
		t.Fatal(err)
	}
	return r
}
func (f *fixture) claim(ticket string) authproto.Redeem {
	return authproto.Redeem{Ticket: ticket, Secret: f.secret, Verifier: f.verifier}
}

func TestBrokerRejectsWrongCallbackBindings(t *testing.T) {
	f := newFixture(t, nil)
	callback := f.begin(t, "allow")
	u, err := url.Parse(callback)
	if err != nil {
		t.Fatal(err)
	}
	wrong := u.Query()
	wrong.Set("state", authproto.Random())
	for _, tc := range []struct {
		path, cookie string
		code         int
	}{
		{u.Path + "?" + wrong.Encode(), f.cookie.Value, 409},
		{callback, authproto.Random(), 409},
		{callback + "&code=" + authproto.Random(), f.cookie.Value, 400},
	} {
		r := httptest.NewRequest(http.MethodGet, testOrigin+tc.path, nil)
		r.AddCookie(&http.Cookie{Name: f.cookie.Name, Value: tc.cookie})
		if w := f.call(r); w.Code != tc.code {
			t.Fatalf("callback accepted invalid binding (%d)", w.Code)
		}
	}
	ticket := f.callback(t, callback)
	nonce := f.challenge(t, "redeem")
	if w := f.call(f.signed(t, "redeem", nonce, f.claim(ticket))); w.Code != 200 {
		t.Fatalf("redeem=%d", w.Code)
	}
	if w := f.call(f.signed(t, "redeem", nonce, f.claim(ticket))); w.Code != 409 {
		t.Fatal("ticket or nonce replay passed")
	}
	r := httptest.NewRequest(http.MethodGet, testOrigin+callback, nil)
	r.AddCookie(f.cookie)
	if f.call(r).Code != 409 {
		t.Fatal("callback replay passed")
	}
}

func TestBrokerConcurrentRedemptionAndCrossTransactionTicket(t *testing.T) {
	a := newFixture(t, nil)
	first := a.callback(t, a.begin(t, "allow"))
	b := newFixture(t, a.b)
	second := b.callback(t, b.begin(t, "allow"))
	nonce := b.challenge(t, "redeem")
	if b.call(b.signed(t, "redeem", nonce, b.claim(first))).Code != 409 {
		t.Fatal("cross-transaction ticket accepted")
	}
	requests := make([]*http.Request, 12)
	for i := range requests {
		requests[i] = b.signed(t, "redeem", nonce, b.claim(second))
	}
	var successes atomic.Int32
	var group sync.WaitGroup
	for _, r := range requests {
		group.Go(func() {
			w := b.call(r)
			if w.Code == 200 {
				successes.Add(1)
			} else if w.Code != 409 {
				t.Errorf("redemption status=%d", w.Code)
			}
		})
	}
	group.Wait()
	if successes.Load() != 1 {
		t.Fatalf("concurrent claim succeeded %d times", successes.Load())
	}
}

func TestBrokerExpiryDenialAndCancellation(t *testing.T) {
	t.Run("expired transaction", func(t *testing.T) {
		f := newFixture(t, nil)
		*f.now = f.now.Add(authproto.Lifetime)
		r := formRequest(authproto.StartPath(f.launch), authproto.Loopback(55001), url.Values{"proof": {f.proof}})
		if f.call(r).Code != 409 {
			t.Fatal("expired transaction started")
		}
	})
	for _, mode := range []string{"expired ticket", "denied", "cancelled", "wrong scope", "signature", "key ID", "wrong signature expiry"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, nil)
			decision := "allow"
			if mode == "denied" {
				decision = "deny"
			}
			ticket := f.callback(t, f.begin(t, decision))
			nonce := f.challenge(t, "redeem")
			want := 409
			if mode == "denied" {
				want = 200
			}
			claim := f.claim(ticket)
			switch mode {
			case "expired ticket":
				*f.now = f.now.Add(authproto.TicketLifetime)
			case "cancelled":
				challenge := f.challenge(t, "cancel")
				if w := f.call(f.signed(t, "cancel", challenge, authproto.Cancel{Secret: f.secret})); w.Code != 200 {
					t.Fatalf("cancel=%d", w.Code)
				}
			case "wrong scope":
				nonce = f.challenge(t, "cancel")
			case "wrong signature expiry":
				nonce.Expires++
				nonce.Issued++
			}
			r := f.signed(t, "redeem", nonce, claim)
			switch mode {
			case "signature":
				sig := r.Header.Get("Signature")
				replacement := "A"
				if sig[6] == 'A' {
					replacement = "B"
				}
				r.Header.Set("Signature", sig[:6]+replacement+sig[7:])
			case "key ID":
				r.Header.Set("Signature-Input", strings.Replace(r.Header.Get("Signature-Input"), f.key.ID(), authproto.Random(), 1))
			}
			w := f.call(r)
			if w.Code != want || (mode == "denied" && !strings.Contains(w.Body.String(), `"denied"`)) {
				t.Fatalf("%s: status %d", mode, w.Code)
			}
		})
	}
}

func TestMalformedBrokerRequests(t *testing.T) {
	f := newFixture(t, nil)
	for _, input := range []string{`{"loopback_port":123,"loopback_port":55001}`, strings.Repeat("x", authproto.MaxJSON+1), `{"unexpected":true}`} {
		r := httptest.NewRequest(http.MethodPost, testOrigin+"/v1/github/transactions", strings.NewReader(input))
		r.Header.Set("Content-Type", "application/json")
		if f.call(r).Code != 400 {
			t.Fatal("malformed transaction accepted")
		}
	}
	for _, path := range []string{"/v1/github/../github/transactions", "/v1/github/%74ransactions", "/v1/github/transactions?extra=1"} {
		if w := f.call(httptest.NewRequest(http.MethodGet, fmt.Sprint(testOrigin, path), nil)); w.Code != 400 {
			t.Fatalf("accepted unsafe path: %s", path)
		}
	}
}
