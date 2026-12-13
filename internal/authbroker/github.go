package authbroker

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"boba/internal/authproto"
)

const (
	githubIssuerID  = "https://github.com/login/oauth"
	githubAuthorize = githubIssuerID + "/authorize"
	githubToken     = "https://github.com/login/oauth/access_token"
	githubUser      = "https://api.github.com/user"
	callbackPath    = "/oauth/github/callback"
	maxGitHubBody   = 64 << 10
)

var (
	errGitHubRejected    = errors.New("GitHub rejected the authorization exchange")
	errGitHubUnavailable = errors.New("GitHub authorization endpoint unavailable")
	errGitHubResponse    = errors.New("invalid GitHub authorization response")
	githubSecret         = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,256}$`)
)

type githubIssuer struct {
	id, secret, redirect string
	http                 *http.Client
	codes                cipher.AEAD
}

// NewGitHub uses fixed GitHub.com endpoints and the broker's configured HTTPS
// origin. transport is reserved for trusted dependency injection.
func NewGitHub(origin, clientID, clientSecret string, cloudflareDev bool, transport http.RoundTripper) (*Broker, error) {
	if !authproto.ValidGitHubClientID(clientID) {
		return nil, errors.New("set BOBA_GITHUB_CLIENT_ID to the GitHub App Client ID")
	}
	if !githubSecret.MatchString(clientSecret) {
		return nil, errors.New("set BOBA_GITHUB_CLIENT_SECRET to the GitHub App Client Secret")
	}
	b, err := newBroker(origin, cloudflareDev)
	if err != nil {
		return nil, err
	}
	codes, err := codeCipher()
	if err != nil {
		return nil, err
	}
	if transport == nil {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true,
			TLSHandshakeTimeout: 4 * time.Second, MaxResponseHeaderBytes: 1 << 16,
		}
	}
	b.github = &githubIssuer{
		id: clientID, secret: clientSecret, redirect: b.origin.String() + callbackPath, codes: codes,
		http: &http.Client{Transport: transport, Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	return b, nil
}

func codeCipher() (cipher.AEAD, error) {
	// The broker retains only a sealed code until the signed one-use claim.
	// This key and all transactions are intentionally process-local.
	var key [32]byte
	rand.Read(key[:])
	defer clear(key[:])
	block, err := aes.NewCipher(key[:])
	if err == nil {
		var aead cipher.AEAD
		aead, err = cipher.NewGCMWithRandomNonce(block)
		if err == nil {
			return aead, nil
		}
	}
	return nil, errors.New("could not initialize broker authorization-code protection")
}

func (g *githubIssuer) authorizationURL(state, challenge string) string {
	return githubAuthorize + "?" + url.Values{
		"client_id": {g.id}, "redirect_uri": {g.redirect}, "state": {state}, "scope": {"offline_access"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
	}.Encode()
}

func (g *githubIssuer) exchange(ctx context.Context, id string, box []byte, verifier string, now time.Time) (authproto.GitHubGrant, error) {
	var grant authproto.GitHubGrant
	code, err := g.codes.Open(nil, nil, box, []byte(id))
	if err != nil {
		return grant, errGitHubResponse
	}
	defer clear(code)
	form := url.Values{
		"client_id": {g.id}, "client_secret": {g.secret},
		"redirect_uri": {g.redirect}, "code": {string(code)}, "code_verifier": {verifier},
	}
	tokenReq, err := http.NewRequestWithContext(ctx, http.MethodPost, githubToken, strings.NewReader(form.Encode()))
	if err != nil {
		return grant, errGitHubUnavailable
	}
	// The one-time authorization code is never eligible for a body replay.
	tokenReq.GetBody = nil
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	data, err := g.request(tokenReq)
	if err != nil {
		return grant, err
	}
	result := struct {
		Error            string `json:"error"`
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		ExpiresIn        int64  `json:"expires_in"`
		RefreshExpiresIn int64  `json:"refresh_token_expires_in"`
		Type             string `json:"token_type"`
	}{}
	if err := decodeGitHub(data, &result); err != nil {
		return grant, err
	}
	if result.Error != "" {
		return grant, errGitHubRejected
	}
	maxLifetime := int64(253402300799) - now.Unix()
	if !strings.EqualFold(result.Type, "bearer") || !authproto.ValidGitHubToken(result.AccessToken) ||
		!authproto.ValidGitHubToken(result.RefreshToken) || result.AccessToken == result.RefreshToken ||
		result.ExpiresIn <= 0 || result.ExpiresIn > maxLifetime || result.RefreshExpiresIn <= 0 || result.RefreshExpiresIn > maxLifetime {
		return grant, errGitHubResponse
	}

	userReq, err := http.NewRequestWithContext(ctx, http.MethodGet, githubUser, nil)
	if err != nil {
		return grant, errGitHubUnavailable
	}
	userReq.Header.Set("Authorization", "Bearer "+result.AccessToken)
	userReq.Header.Set("Accept", "application/vnd.github+json")
	userReq.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	data, err = g.request(userReq)
	if err != nil {
		return grant, err
	}
	var account struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := decodeGitHub(data, &account); err != nil {
		return grant, err
	}
	return authproto.GitHubGrant{
		ClientID: g.id, ConnectionID: id, AccountID: strconv.FormatInt(account.ID, 10), Login: account.Login,
		AccessToken: result.AccessToken, RefreshToken: result.RefreshToken,
		AccessExpires: now.Unix() + result.ExpiresIn, RefreshExpires: now.Unix() + result.RefreshExpiresIn,
	}, nil
}

func (g *githubIssuer) request(req *http.Request) ([]byte, error) {
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("User-Agent", "Boba")
	resp, err := g.http.Do(req)
	if err != nil {
		// HTTP client errors can include request details. Only return a fixed
		// category here, even when the outcome of the exchange is unknown.
		return nil, errGitHubUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, errGitHubUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errGitHubRejected
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubBody+1))
	if err != nil || len(data) > maxGitHubBody {
		clear(data)
		return nil, errGitHubResponse
	}
	return data, nil
}

// GitHub can add response fields. Accept extensions but reject ambiguous keys
// and trailing data before decoding the fields we use.
func decodeGitHub(data []byte, value any) error {
	defer clear(data)
	d := json.NewDecoder(bytes.NewReader(data))
	if first, err := d.Token(); err != nil || first != json.Delim('{') {
		return errGitHubResponse
	}
	seen := make(map[string]bool)
	for d.More() {
		field, err := d.Token()
		name, ok := field.(string)
		if err != nil || !ok || seen[strings.ToLower(name)] {
			return errGitHubResponse
		}
		seen[strings.ToLower(name)] = true
		var skipped json.RawMessage
		if d.Decode(&skipped) != nil {
			return errGitHubResponse
		}
		clear(skipped)
	}
	if closing, err := d.Token(); err != nil || closing != json.Delim('}') || json.Unmarshal(data, value) != nil {
		return errGitHubResponse
	}
	return nil
}
