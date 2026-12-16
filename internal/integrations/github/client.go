// Package github provides Boba's compiled-in, read-only GitHub integration.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	apiOrigin    = "https://api.github.com"
	apiVersion   = "2026-03-10"
	pageSize     = 30
	maxPages     = 6
	maxResults   = 30
	maxBodyBytes = 1 << 20
)

var (
	ErrCredentials = errors.New("GitHub credentials unavailable or invalid")
	errRateLimit   = errors.New("GitHub rate limit reached")
	errAccess      = errors.New("GitHub resource unavailable or access denied")
	errResponse    = errors.New("invalid GitHub response")
	errTransport   = errors.New("GitHub request failed")
	ownerPattern   = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?$`)
	repoPattern    = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,100}$`)
	bearerPattern  = regexp.MustCompile(`^[a-zA-Z0-9._~+/-]+=*$`)
)

// TokenSource returns a GitHub App user access token. Implementations own any
// authentication or refresh logic and must respect context cancellation.
type TokenSource interface {
	Token(context.Context) (string, error)
}

// CredentialProvider resolves an available profile locally, without networking.
// Token acquisition is deferred until an authorized tool makes a request.
type CredentialProvider interface {
	Source(profile string) (TokenSource, error)
}

func NormalizeRepository(value string) (string, error) {
	owner, repo, ok := strings.Cut(value, "/")
	if !ok || !ownerPattern.MatchString(owner) || !repoPattern.MatchString(repo) || repo == "." || repo == ".." {
		return "", errors.New("expected a valid GitHub owner/repository identifier")
	}
	return strings.ToLower(value), nil
}

type client struct {
	http   *http.Client
	source TokenSource
}

func newClient(source TokenSource, transport http.RoundTripper) *client {
	if transport == nil {
		transport = &http.Transport{
			Proxy:                  http.ProxyFromEnvironment,
			DisableKeepAlives:      true,
			TLSHandshakeTimeout:    5 * time.Second,
			MaxResponseHeaderBytes: 1 << 16,
		}
	}
	return &client{source: source, http: &http.Client{
		Transport:     transport,
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *client) get(ctx context.Context, path, state string, page int, result any) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	token, err := c.source.Token(ctx)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if errors.Is(err, errReconnect) {
		return false, errors.Join(ErrCredentials, errReconnect)
	}
	if err != nil || len(token) > 4096 || !bearerPattern.MatchString(token) {
		return false, ErrCredentials
	}
	query := url.Values{}
	if page > 0 {
		query.Set("page", strconv.Itoa(page))
		query.Set("per_page", strconv.Itoa(pageSize))
	}
	if state != "" {
		query.Set("state", state)
	}
	target := apiOrigin + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false, errTransport
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "Boba")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if ctx.Err() != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return false, ctx.Err()
	}
	if err != nil {
		return false, errTransport
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		if _, ok := c.source.(deviceSource); ok {
			return false, errors.Join(ErrCredentials, errReconnect)
		}
		return false, ErrCredentials
	case http.StatusTooManyRequests:
		return false, errRateLimit
	case http.StatusForbidden:
		if resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0" {
			return false, errRateLimit
		}
		return false, errAccess
	case http.StatusNotFound:
		return false, errAccess
	default:
		return false, fmt.Errorf("%w: HTTP %d", errResponse, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil || len(data) > maxBodyBytes || json.Unmarshal(data, result) != nil {
		return false, errResponse
	}
	return hasNextLink(resp.Header.Values("Link")), nil
}

// Follow page numbers constructed by Boba. Treat GitHub's link as a flag only.
func hasNextLink(headers []string) bool {
	for _, header := range headers {
		for _, link := range strings.Split(header, ",") {
			_, params, ok := strings.Cut(link, ">")
			if !ok {
				continue
			}
			for _, param := range strings.Split(params, ";") {
				if field, value, ok := strings.Cut(strings.TrimSpace(param), "="); ok && field == "rel" && strings.Trim(value, "\"") == "next" {
					return true
				}
			}
		}
	}
	return false
}
