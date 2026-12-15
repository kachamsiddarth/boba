package authbroker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"boba/internal/authproto"
)

var errGitHubRefreshOutcome = errors.New("GitHub refresh outcome could not be verified")

// Refresh exchanges the rotating token once. A failed account lookup after
// rotation is an uncertain outcome, just like losing the token response.
func (g *githubIssuer) Refresh(ctx context.Context, refreshToken string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if ctx.Err() != nil || !authproto.ValidGitHubToken(refreshToken) {
		return nil, errGitHubRefreshOutcome
	}
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {g.id},
		"client_secret": {g.secret}, "refresh_token": {refreshToken}}
	start := time.Now().UTC().Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, githubToken, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errGitHubRefreshOutcome
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Boba")
	reply, status, err := g.readRefreshResponse(req)
	if err != nil {
		return nil, err
	}
	if reply.Error == "bad_refresh_token" && reply.AccessToken == "" && reply.RefreshToken == "" &&
		reply.ExpiresIn == 0 && reply.RefreshExpiresIn == 0 && reply.Type == "" {
		return nil, ErrInvalidRefreshToken
	}
	const lastVaultSecond = int64(253402300799)
	if status != http.StatusOK || reply.Error != "" || !strings.EqualFold(reply.Type, "bearer") ||
		!strings.HasPrefix(reply.AccessToken, "ghu_") || !strings.HasPrefix(reply.RefreshToken, "ghr_") ||
		len(reply.AccessToken) <= 4 || len(reply.RefreshToken) <= 4 ||
		!authproto.ValidGitHubToken(reply.AccessToken) || !authproto.ValidGitHubToken(reply.RefreshToken) ||
		authproto.Match(reply.AccessToken, reply.RefreshToken) || authproto.Match(reply.RefreshToken, refreshToken) ||
		reply.ExpiresIn <= 0 || reply.RefreshExpiresIn <= reply.ExpiresIn || reply.RefreshExpiresIn > lastVaultSecond-start {
		return nil, errGitHubRefreshOutcome
	}
	account, _, err := g.account(ctx, reply.AccessToken)
	if err != nil {
		return nil, errGitHubRefreshOutcome
	}
	result := refreshIssuerResponse{AccessToken: reply.AccessToken, RefreshToken: reply.RefreshToken,
		AccessExpires: start + reply.ExpiresIn, RefreshExpires: start + reply.RefreshExpiresIn, AccountID: account}
	if ctx.Err() != nil || !result.valid(account, time.Now()) {
		return nil, errGitHubRefreshOutcome
	}
	rendered, err := json.Marshal(result)
	if err != nil || len(rendered) > refreshIssuerMaxBody {
		clear(rendered)
		return nil, errGitHubRefreshOutcome
	}
	return rendered, nil
}

type githubTokenReply struct {
	Error            string `json:"error"`
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshExpiresIn int64  `json:"refresh_token_expires_in"`
	Type             string `json:"token_type"`
}

func (g *githubIssuer) readRefreshResponse(req *http.Request) (githubTokenReply, int, error) {
	var reply githubTokenReply
	resp, err := g.http.Do(req)
	if err != nil {
		return reply, 0, errGitHubRefreshOutcome
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest {
		return reply, 0, errGitHubRefreshOutcome
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, refreshIssuerMaxBody+1))
	defer clear(data)
	if err != nil || len(data) > refreshIssuerMaxBody || decodeGitHub(data, &reply) != nil || req.Context().Err() != nil {
		return githubTokenReply{}, 0, errGitHubRefreshOutcome
	}
	return reply, resp.StatusCode, nil
}

func (g *githubIssuer) account(ctx context.Context, token string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubUser, nil)
	if err != nil {
		return "", "", errGitHubUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	data, err := g.request(req)
	if err != nil {
		return "", "", err
	}
	var account struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := decodeGitHub(data, &account); err != nil {
		return "", "", err
	}
	id := strconv.FormatInt(account.ID, 10)
	if !authproto.ValidGitHubAccount(id, account.Login) {
		return "", "", errGitHubResponse
	}
	return id, account.Login, nil
}
