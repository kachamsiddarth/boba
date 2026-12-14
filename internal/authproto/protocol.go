// Package authproto defines the bounded wire contracts for the browser handoff.
package authproto

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	Lifetime       = 5 * time.Minute
	TicketLifetime = time.Minute
	NonceLifetime  = time.Minute
	MaxJSON        = 4096
)

var (
	ErrRequest = errors.New("invalid authentication request")
	opaque     = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	authority  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?(?::[1-9][0-9]{0,4})?$`)
)

type Create struct {
	Port       int       `json:"loopback_port"`
	PathNonce  string    `json:"loopback_nonce"`
	StartHash  string    `json:"start_proof_hash"`
	RedeemHash string    `json:"redeem_secret_hash"`
	PKCE       string    `json:"code_challenge"`
	Key        PublicKey `json:"public_key"`
}
type Created struct {
	ID     string `json:"transaction_id"`
	Launch string `json:"launch_id"`
	Mode   string `json:"mode,omitempty"`
}
type Challenge struct {
	Operation string `json:"operation"`
	Secret    string `json:"redeem_secret"`
}
type TransactionStatus struct {
	Secret string `json:"redeem_secret"`
}
type Nonce struct {
	Value   string `json:"nonce"`
	Issued  int64  `json:"issued"`
	Expires int64  `json:"expires"`
}
type Redeem struct {
	Ticket   string `json:"ticket"`
	Verifier string `json:"code_verifier"`
	Secret   string `json:"redeem_secret"`
}
type Cancel struct {
	Secret string `json:"redeem_secret"`
}
type Result struct {
	Status string       `json:"status"`
	Grant  *GitHubGrant `json:"github_grant,omitempty"`
}

// GitHubGrant is sent only in the signed redemption response over TLS.
type GitHubGrant struct {
	ClientID       string           `json:"client_id"`
	ConnectionID   string           `json:"connection_id"`
	KeyID          string           `json:"key_id"`
	Generation     uint64           `json:"generation"`
	AccountID      string           `json:"account_id"`
	Login          string           `json:"login"`
	AccessToken    string           `json:"access_token"`
	RefreshToken   string           `json:"refresh_token"`
	AccessExpires  int64            `json:"access_expires"`
	RefreshExpires int64            `json:"refresh_expires"`
	Enrollment     *EnrollmentGrant `json:"enrollment,omitempty"`
}

func (GitHubGrant) Format(w fmt.State, _ rune) { _, _ = io.WriteString(w, "[GitHub grant redacted]") }
func (GitHubGrant) LogValue() slog.Value       { return slog.StringValue("[GitHub grant redacted]") }
func (r Result) LogValue() slog.Value          { return slog.GroupValue(slog.String("status", r.Status)) }

var (
	githubClientID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{1,127}$`)
	githubLogin    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)
	githubBearer   = regexp.MustCompile(`^[a-zA-Z0-9._~+/-]+=*$`)
)

func ValidGitHubClientID(id string) bool        { return githubClientID.MatchString(id) }
func GitHubRegistration(clientID string) string { return "github.com/" + clientID }
func ValidGitHubAccount(id, login string) bool {
	return ValidGitHubAccountID(id) && githubLogin.MatchString(login)
}
func ValidGitHubAccountID(id string) bool {
	number, err := strconv.ParseInt(id, 10, 64)
	return err == nil && number > 0 && id == strconv.FormatInt(number, 10)
}
func ValidGitHubToken(token string) bool {
	return len(token) <= 1024 && githubBearer.MatchString(token)
}

func (g GitHubGrant) Valid(now time.Time) bool {
	const lastVaultSecond = 253402300799
	return ValidGitHubAccount(g.AccountID, g.Login) &&
		ValidGitHubClientID(g.ClientID) && Valid(g.ConnectionID) && Valid(g.KeyID) && g.Generation == 0 &&
		ValidGitHubToken(g.AccessToken) && ValidGitHubToken(g.RefreshToken) && g.AccessToken != g.RefreshToken &&
		g.AccessExpires > now.Unix() && g.RefreshExpires > now.Unix() &&
		g.AccessExpires <= lastVaultSecond && g.RefreshExpires <= lastVaultSecond
}

type Deliver struct {
	Ticket string `json:"ticket"`
}

func Random() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}
func Valid(value string) bool {
	if !opaque.MatchString(value) {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil
}
func PKCE(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}
func Commitment(proof string) string {
	if !Valid(proof) {
		return ""
	}
	b, _ := base64.RawURLEncoding.Strict().DecodeString(proof)
	digest := sha256.Sum256(b)
	clear(b)
	return base64.RawURLEncoding.EncodeToString(digest[:])
}
func Match(expected, actual string) bool {
	return expected != "" && subtle.ConstantTimeCompare([]byte(expected), []byte(actual)) == 1
}
func ValidPort(port int) bool        { return port >= 49152 && port <= 65535 }
func Loopback(port int) string       { return "http://127.0.0.1:" + strconv.Itoa(port) }
func LocalPath(nonce string) string  { return "/boba/v1/" + nonce + "/" }
func Transaction(id string) string   { return "/v1/github/transactions/" + id }
func StartPath(launch string) string { return "/oauth/github/start/" + launch }

// Origin accepts one canonical HTTPS origin, so both peers sign the same URI.
func Origin(value string) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || !authority.MatchString(u.Host) ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		value != "https://"+u.Host || strings.Contains(u.Hostname(), "..") ||
		strings.HasSuffix(u.Hostname(), ".") || (net.ParseIP(u.Hostname()) != nil && u.Hostname() != "127.0.0.1") {
		return nil, ErrRequest
	}
	if p := u.Port(); p != "" {
		port, err := strconv.Atoi(p)
		if err != nil || port > 65535 || port == 443 {
			return nil, ErrRequest
		}
	}
	return u, nil
}

// CleanTarget rejects alternate path spellings and untrusted proxy metadata.
func CleanTarget(r *http.Request, host string, query bool) bool {
	return cleanTarget(r, host, query) && cleanForwarding(r.Header, false)
}

// CleanCloudflareDevTarget allows two inert proxy headers from an IPv4
// loopback TCP peer. The expected host still comes from broker configuration.
func CleanCloudflareDevTarget(r *http.Request, host string, query bool) bool {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && peer.Addr() == netip.AddrFrom4([4]byte{127, 0, 0, 1}) && peer.Port() != 0 &&
		cleanTarget(r, host, query) && cleanForwarding(r.Header, true)
}

func cleanTarget(r *http.Request, host string, query bool) bool {
	if r.Host != host || r.URL.IsAbs() || r.URL.RawPath != "" ||
		strings.Contains(r.URL.EscapedPath(), "%") || !strings.HasPrefix(r.RequestURI, "/") ||
		strings.HasPrefix(r.RequestURI, "//") || strings.Contains(r.URL.Path, "//") ||
		strings.Contains(r.URL.Path, "\\") || (!query && (r.URL.RawQuery != "" || r.URL.ForceQuery)) {
		return false
	}
	for _, part := range strings.Split(r.URL.Path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func cleanForwarding(headers http.Header, cloudflareDev bool) bool {
	var seenFor, seenProto bool
	for key, values := range headers {
		name := strings.ToLower(key)
		switch name {
		case "x-forwarded-for":
			if !cloudflareDev || seenFor || len(values) != 1 {
				return false
			}
			// Reject chains, port suffixes, and zone identifiers. The address
			// is never read again after this syntax check.
			ip, err := netip.ParseAddr(values[0])
			if err != nil || ip.Zone() != "" {
				return false
			}
			seenFor = true
		case "x-forwarded-proto":
			if !cloudflareDev || seenProto || len(values) != 1 || values[0] != "https" {
				return false
			}
			seenProto = true
		case "forwarded", "x-original-host", "x-forwarded":
			return false
		default:
			if strings.HasPrefix(name, "x-forwarded-") {
				return false
			}
		}
	}
	return true
}

func JSONBody(r *http.Request, limit int) ([]byte, error) {
	if !ExactHeader(r.Header, "Content-Type", "application/json") || len(r.Header.Values("Content-Encoding")) != 0 ||
		r.ContentLength > int64(limit) {
		return nil, ErrRequest
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, ErrRequest
	}
	return data, nil
}
func ExactHeader(h http.Header, key, want string) bool {
	values := h.Values(key)
	return len(values) == 1 && values[0] == want
}

// Decode rejects duplicate object fields, trailing data and unknown fields.
func Decode(data []byte, dst any) error {
	tokens := json.NewDecoder(bytes.NewReader(data))
	if !unique(tokens, true, 0) {
		return ErrRequest
	}
	if _, err := tokens.Token(); !errors.Is(err, io.EOF) {
		return ErrRequest
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil {
		return ErrRequest
	}
	return nil
}

func unique(d *json.Decoder, object bool, depth int) bool {
	if depth > 4 {
		return false
	}
	t, err := d.Token()
	if err != nil {
		return false
	}
	if t != json.Delim('{') {
		_, nested := t.(json.Delim)
		return !object && !nested && t != nil
	}
	seen := make(map[string]bool)
	for d.More() {
		token, err := d.Token()
		name, ok := token.(string)
		if err != nil || !ok || name != strings.ToLower(name) || seen[name] || !unique(d, false, depth+1) {
			return false
		}
		seen[name] = true
	}
	closeToken, err := d.Token()
	return err == nil && closeToken == json.Delim('}')
}

func SecurityHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
}
