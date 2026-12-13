package authbroker

import (
	"bytes"
	"context"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"boba/internal/authproto"
)

const (
	testClientID     = "Iv.testApp"
	testClientSecret = "fixture-secret-only-for-tests"
	testCode         = "fixture-code-only-for-tests"
	testAccess       = "ghu_fixture_access"
	testRefresh      = "ghr_fixture_refresh"
	tokenJSON        = `{"access_token":"ghu_fixture_access","refresh_token":"ghr_fixture_refresh","expires_in":137,"refresh_token_expires_in":123456,"token_type":"bearer","scope":""}`
)

type upstream func(*http.Request) (*http.Response, error)

func (f upstream) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func githubReply(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func realFixture(t *testing.T, transport upstream) *fixture {
	t.Helper()
	b, err := NewGitHub(testOrigin, testClientID, testClientSecret, false, transport)
	if err != nil {
		t.Fatal(err)
	}
	return newFixture(t, b)
}

func (f *fixture) beginGitHub(t *testing.T) string {
	t.Helper()
	w := f.call(formRequest(authproto.StartPath(f.launch), authproto.Loopback(55001), url.Values{"proof": {f.proof}}))
	if w.Code != 303 || len(w.Result().Cookies()) != 1 {
		t.Fatalf("GitHub browser start HTTP %d", w.Code)
	}
	f.cookie = w.Result().Cookies()[0]
	page := httptest.NewRequest(http.MethodGet, testOrigin+w.Header().Get("Location"), nil)
	page.AddCookie(f.cookie)
	w = f.call(page)
	href := regexp.MustCompile(`href="([^"]+)"`).FindStringSubmatch(w.Body.String())
	if w.Code != 200 || len(href) != 2 {
		t.Fatalf("GitHub navigation HTTP %d", w.Code)
	}
	u, err := url.Parse(html.UnescapeString(href[1]))
	if err != nil {
		t.Fatal(err)
	}
	query := u.Query()
	if u.Scheme+"://"+u.Host+u.Path != githubAuthorize || query.Get("client_id") != testClientID ||
		query.Get("redirect_uri") != testOrigin+callbackPath || query.Get("code_challenge") != authproto.PKCE(f.verifier) ||
		query.Get("code_challenge_method") != "S256" || query.Get("scope") != "offline_access" ||
		!authproto.Valid(query.Get("state")) || strings.Contains(u.String(), testClientSecret) || strings.Contains(u.String(), f.verifier) {
		t.Fatal("incorrect GitHub authorization URL")
	}
	return query.Get("state")
}

func TestGitHubSignedExchangeAndAccountBinding(t *testing.T) {
	var f *fixture
	var calls int
	f = realFixture(t, func(r *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.URL.String() != githubToken || r.Method != http.MethodPost || r.GetBody != nil ||
				r.Form.Get("redirect_uri") != testOrigin+callbackPath || r.Form.Get("code_verifier") != f.verifier ||
				r.Form.Get("client_id") != testClientID || r.Form.Get("client_secret") != testClientSecret ||
				r.Form.Get("code") != testCode || len(r.Form) != 5 {
				t.Fatal("incorrect code exchange")
			}
			return githubReply(200, tokenJSON)
		case 2:
			if r.URL.String() != githubUser || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+testAccess {
				t.Fatal("incorrect user verification request")
			}
			return githubReply(200, `{"id":9007199254740993,"login":"octocat","name":"ignored"}`)
		default:
			t.Fatal("authorization code exchanged more than once")
			return nil, nil
		}
	})
	state := f.beginGitHub(t)
	query := url.Values{"state": {state}, "code": {testCode}, "iss": {githubIssuerID}}
	callback := callbackPath + "?" + query.Encode()
	ticket := f.callback(t, callback)
	if calls != 0 {
		t.Fatal("the browser callback exchanged the code")
	}
	if err := f.b.store.update(f.b.now, selector{id: f.id}, func(tx *transaction) error {
		if len(tx.CodeBox) == 0 || bytes.Contains(tx.CodeBox, []byte(testCode)) {
			t.Fatal("code not sealed pending redemption")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	replay := httptest.NewRequest(http.MethodGet, testOrigin+callback, nil)
	replay.AddCookie(f.cookie)
	if f.call(replay).Code != 409 {
		t.Fatal("callback replay accepted")
	}

	nonce := f.challenge(t, "redeem")
	wrong := f.claim(ticket)
	wrong.Verifier = authproto.Random()
	if f.call(f.signed(t, "redeem", nonce, wrong)).Code != 409 || calls != 0 {
		t.Fatal("wrong PKCE verifier reached GitHub")
	}
	response := f.call(f.signed(t, "redeem", nonce, f.claim(ticket)))
	var result authproto.Result
	if response.Code != 200 || authproto.Decode(response.Body.Bytes(), &result) != nil || result.Status != "connected" || result.Grant == nil {
		t.Fatalf("signed redemption HTTP %d", response.Code)
	}
	g := result.Grant
	if g.AccountID != "9007199254740993" || g.Login != "octocat" || g.KeyID != f.key.ID() || g.ConnectionID != f.id ||
		g.ClientID != testClientID || g.Generation != 0 || g.AccessToken != testAccess || g.RefreshToken != testRefresh ||
		g.AccessExpires != f.now.Unix()+137 || g.RefreshExpires != f.now.Unix()+123456 {
		t.Fatal("wrong account, credential binding or returned lifetime")
	}
	if f.call(f.signed(t, "redeem", nonce, f.claim(ticket))).Code != 409 || calls != 2 {
		t.Fatal("signed redemption replay accepted")
	}
}

func TestGitHubExchangeFailuresConsumeClaimAndHideUpstream(t *testing.T) {
	for _, tc := range []struct {
		name, token, account, want string
		status                     int
		transportErr               error
	}{
		{name: "redirect_uri_mismatch", token: `{"error":"redirect_uri_mismatch","error_description":"fixture-private-response"}`, want: "exchange_rejected"},
		{name: "missing access", token: `{"refresh_token":"ghr_fixture_refresh","expires_in":137,"refresh_token_expires_in":123456,"token_type":"bearer"}`, want: "exchange_invalid_response"},
		{name: "missing refresh", token: `{"access_token":"ghu_fixture_access","expires_in":137,"refresh_token_expires_in":123456,"token_type":"bearer"}`, want: "exchange_invalid_response"},
		{name: "bad expiry", token: strings.Replace(tokenJSON, `"expires_in":137`, `"expires_in":-1`, 1), want: "exchange_invalid_response"},
		{name: "string expiry", token: strings.Replace(tokenJSON, `"expires_in":137`, `"expires_in":"137"`, 1), want: "exchange_invalid_response"},
		{name: "malformed expiry", token: strings.Replace(tokenJSON, `"refresh_token_expires_in":123456`, `"refresh_token_expires_in":9223372036854775807`, 1), want: "exchange_invalid_response"},
		{name: "duplicate token field", token: strings.Replace(tokenJSON, `"expires_in":137`, `"expires_in":137,"EXPIRES_IN":222`, 1), want: "exchange_invalid_response"},
		{name: "invalid account", token: tokenJSON, account: `{"id":0,"login":"invalid account"}`, want: "exchange_invalid_response"},
		{name: "unavailable upstream", status: 503, token: "fixture-private-response", want: "exchange_unavailable"},
		{name: "redirect rejected", status: 302, want: "exchange_rejected"},
		{name: "network timeout", transportErr: context.DeadlineExceeded, want: "exchange_unavailable"},
		{name: "private transport error", transportErr: errors.New("fixture-private-response"), want: "exchange_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts int
			f := realFixture(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == githubUser {
					return githubReply(200, tc.account)
				}
				posts++
				if tc.transportErr != nil {
					return nil, tc.transportErr
				}
				status := tc.status
				if status == 0 {
					status = 200
				}
				return githubReply(status, tc.token)
			})
			state := f.beginGitHub(t)
			ticket := f.callback(t, callbackPath+"?"+url.Values{"state": {state}, "code": {testCode}, "iss": {githubIssuerID}}.Encode())
			nonce := f.challenge(t, "redeem")
			w := f.call(f.signed(t, "redeem", nonce, f.claim(ticket)))
			if w.Code != 200 {
				t.Fatalf("failure result HTTP %d", w.Code)
			}
			var result authproto.Result
			if err := authproto.Decode(w.Body.Bytes(), &result); err != nil || result.Status != tc.want || result.Grant != nil {
				t.Fatalf("wrong failure category: %s", result.Status)
			}
			for _, s := range []string{testCode, testClientSecret, testAccess, testRefresh, "fixture-private-response"} {
				if strings.Contains(w.Body.String(), s) {
					t.Fatal("sensitive upstream data leaked")
				}
			}
			if f.call(f.signed(t, "redeem", nonce, f.claim(ticket))).Code != 409 || posts != 1 {
				t.Fatal("failed exchange was retried")
			}
		})
	}
}

func TestGitHubDenialAndOAuthError(t *testing.T) {
	for _, tc := range []struct{ kind, status string }{{"access_denied", "denied"}, {"server_error", "authorization_error"}} {
		t.Run(tc.kind, func(t *testing.T) {
			f := realFixture(t, func(*http.Request) (*http.Response, error) {
				t.Fatal("denied authorization reached GitHub")
				return nil, nil
			})
			state := f.beginGitHub(t)
			ticket := f.callback(t, callbackPath+"?"+url.Values{"state": {state}, "iss": {githubIssuerID}, "error": {tc.kind},
				"error_description": {"fixture-private-response"}, "error_uri": {"https://example.invalid/"}}.Encode())
			w := f.call(f.signed(t, "redeem", f.challenge(t, "redeem"), f.claim(ticket)))
			if w.Code != 200 || !strings.Contains(w.Body.String(), tc.status) || strings.Contains(w.Body.String(), "fixture-private-response") {
				t.Fatalf("incorrect terminal authorization result HTTP %d", w.Code)
			}
		})
	}
}

func TestGitHubHTTPTimeoutConsumesClaim(t *testing.T) {
	var calls int
	f := realFixture(t, func(r *http.Request) (*http.Response, error) {
		calls++
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	f.b.github.http.Timeout = 20 * time.Millisecond
	state := f.beginGitHub(t)
	ticket := f.callback(t, callbackPath+"?"+url.Values{"state": {state}, "code": {testCode}, "iss": {githubIssuerID}}.Encode())
	nonce := f.challenge(t, "redeem")
	response := f.call(f.signed(t, "redeem", nonce, f.claim(ticket)))
	if response.Code != 200 || !strings.Contains(response.Body.String(), "exchange_unavailable") ||
		f.call(f.signed(t, "redeem", nonce, f.claim(ticket))).Code != 409 || calls != 1 {
		t.Fatal("timed-out exchange did not consume exactly one claim")
	}
}

func TestLiveCallbackRejectsInvalidIssuerStateAndCookie(t *testing.T) {
	f := realFixture(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("callback must not exchange a code")
		return nil, nil
	})
	state := f.beginGitHub(t)
	for _, tc := range []struct {
		name                    string
		issuers                 []string
		wrongState, wrongCookie bool
		want                    int
	}{
		{name: "missing issuer", want: 400},
		{name: "wrong issuer", issuers: []string{"https://untrusted.invalid"}, want: 400},
		{name: "trailing slash", issuers: []string{githubIssuerID + "/"}, want: 400},
		{name: "duplicate issuer", issuers: []string{githubIssuerID, githubIssuerID}, want: 400},
		{name: "wrong state", issuers: []string{githubIssuerID}, wrongState: true, want: 409},
		{name: "wrong browser", issuers: []string{githubIssuerID}, wrongCookie: true, want: 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := url.Values{"state": {state}, "code": {testCode}}
			for _, issuer := range tc.issuers {
				query.Add("iss", issuer)
			}
			if tc.wrongState {
				query.Set("state", authproto.Random())
			}
			req := httptest.NewRequest(http.MethodGet, testOrigin+callbackPath+"?"+query.Encode(), nil)
			if !tc.wrongCookie {
				req.AddCookie(f.cookie)
			}
			w := f.call(req)
			if w.Code != tc.want || strings.Contains(w.Body.String(), testCode) || strings.Contains(w.Body.String(), state) {
				t.Fatalf("unsafe callback response: status %d", w.Code)
			}
			if tc.want == 400 && !strings.Contains(w.Body.String(), "issuer missing or invalid") {
				t.Fatal("missing safe issuer diagnostic")
			}
		})
	}
	// Rejecting malformed requests must leave the valid browser callback usable.
	f.callback(t, callbackPath+"?"+url.Values{"state": {state}, "code": {testCode}, "iss": {githubIssuerID}}.Encode())
}

func TestWaitingTransactionStatusDoesNotExtendExpiry(t *testing.T) {
	f := newFixture(t, nil)
	path := authproto.Transaction(f.id) + "/status"
	check := func(secret string) int {
		return f.call(jsonRequest(t, path, authproto.TransactionStatus{Secret: secret})).Code
	}
	if check(authproto.Random()) != 409 {
		t.Fatal("wrong secret revealed transaction status")
	}
	*f.now = f.now.Add(authproto.Lifetime - time.Second)
	for range 10 {
		if check(f.secret) != 204 {
			t.Fatal("status checks consumed the transaction or its challenge budget")
		}
	}
	*f.now = f.now.Add(time.Second)
	if check(f.secret) != 409 {
		t.Fatal("transaction remained available after its original deadline")
	}
}

func TestGitHubStartupConfiguration(t *testing.T) {
	for _, tc := range []struct{ origin, id, secret string }{
		{testOrigin, "", testClientSecret}, {testOrigin, "bad id", testClientSecret},
		{testOrigin, testClientID, ""}, {testOrigin, testClientID, "invalid secret with spaces"},
		{testOrigin + "/wrong-callback", testClientID, testClientSecret},
	} {
		if _, err := NewGitHub(tc.origin, tc.id, tc.secret, false, nil); err == nil ||
			(tc.secret != "" && strings.Contains(err.Error(), tc.secret)) {
			t.Fatal("invalid GitHub startup configuration was accepted or leaked")
		}
	}
}
