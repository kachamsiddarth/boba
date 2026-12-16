package github

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const deviceVerification = "https://github.com/login/device"

var (
	errDeviceNetwork  = errors.New("GitHub authorization request failed")
	errDeviceReply    = errors.New("GitHub returned an invalid authorization response")
	errDeviceDenied   = errors.New("GitHub authorization was declined")
	errDeviceExpired  = errors.New("GitHub device code expired; connect again")
	errDeviceDisabled = errors.New("enable Device Flow in the GitHub App settings")
	errReconnect      = errors.New("GitHub credentials need reconnection; run /github connect")
	deviceCodePattern = regexp.MustCompile(`^[A-Z0-9]{4}-[A-Z0-9]{4}$`)
)

type deviceOAuth struct {
	clientID string
	http     *http.Client
	wait     func(context.Context, time.Duration) error
}

type deviceReply struct {
	DeviceCode     string `json:"device_code"`
	UserCode       string `json:"user_code"`
	Verification   string `json:"verification_uri"`
	Interval       int    `json:"interval"`
	Expires        int64  `json:"expires_in"`
	RefreshExpires int64  `json:"refresh_token_expires_in"`
	Access         string `json:"access_token"`
	Refresh        string `json:"refresh_token"`
	TokenType      string `json:"token_type"`
	Error          string `json:"error"`
}

func newDeviceOAuth(clientID string, transport http.RoundTripper) deviceOAuth {
	if transport == nil {
		transport = &http.Transport{Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true, TLSHandshakeTimeout: 5 * time.Second, MaxResponseHeaderBytes: 1 << 16}
	}
	return deviceOAuth{clientID: clientID, http: &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, wait: waitDevice}
}

func waitDevice(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func (d deviceOAuth) post(ctx context.Context, path string, form url.Values) (deviceReply, error) {
	var out deviceReply
	form.Set("client_id", d.clientID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://github.com"+path, strings.NewReader(form.Encode()))
	if err != nil {
		return out, errDeviceNetwork
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := d.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, errDeviceNetwork
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 || resp.StatusCode == 403 && (resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0") {
		return out, errRateLimit
	}
	if resp.StatusCode != 200 && resp.StatusCode != 400 && resp.StatusCode != 401 && resp.StatusCode != 403 && resp.StatusCode != 422 {
		return out, errDeviceNetwork
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (16<<10)+1))
	defer clear(data)
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if err != nil || len(data) > 16<<10 || json.Unmarshal(data, &out) != nil || (resp.StatusCode != 200 && out.Error == "") {
		return deviceReply{}, errDeviceReply
	}
	return out, nil
}

func (d deviceOAuth) start(ctx context.Context) (deviceReply, error) {
	out, err := d.post(ctx, "/login/device/code", url.Values{})
	if err != nil {
		return deviceReply{}, err
	}
	if out.Error == "device_flow_disabled" {
		return deviceReply{}, errDeviceDisabled
	}
	if out.Error == "incorrect_client_credentials" {
		return deviceReply{}, errClientID
	}
	if out.Error != "" || len(out.DeviceCode) > 512 || !bearerPattern.MatchString(out.DeviceCode) ||
		!deviceCodePattern.MatchString(out.UserCode) || out.Verification != deviceVerification ||
		out.Expires <= 0 || out.Expires > 1800 || out.Interval <= 0 || out.Interval > 1800 {
		return deviceReply{}, errDeviceReply
	}
	return out, nil
}

func (d deviceOAuth) poll(ctx context.Context, code deviceReply) (deviceGrant, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(code.Expires)*time.Second)
	defer cancel()
	interval := code.Interval
	for {
		if err := d.wait(ctx, time.Duration(interval)*time.Second); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return deviceGrant{}, errDeviceExpired
			}
			return deviceGrant{}, err
		}
		began := time.Now()
		out, err := d.post(ctx, "/login/oauth/access_token", url.Values{"device_code": {code.DeviceCode}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}})
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return deviceGrant{}, errDeviceExpired
			}
			return deviceGrant{}, err
		}
		switch out.Error {
		case "authorization_pending":
			continue
		case "slow_down":
			interval = max(interval+5, out.Interval)
			if interval > 1800 {
				return deviceGrant{}, errDeviceReply
			}
		case "expired_token", "token_expired":
			return deviceGrant{}, errDeviceExpired
		case "access_denied":
			return deviceGrant{}, errDeviceDenied
		case "device_flow_disabled":
			return deviceGrant{}, errDeviceDisabled
		case "":
			return out.grant(began)
		default:
			return deviceGrant{}, errDeviceReply
		}
	}
}

func (d deviceOAuth) refresh(ctx context.Context, token string) (deviceGrant, error) {
	began := time.Now()
	out, err := d.post(ctx, "/login/oauth/access_token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}})
	if err != nil {
		return deviceGrant{}, errReconnect
	}
	if out.Error != "" {
		return deviceGrant{}, errReconnect
	}
	return out.grant(began)
}

func (r deviceReply) grant(now time.Time) (deviceGrant, error) {
	if !strings.EqualFold(r.TokenType, "bearer") || !validDeviceToken(r.Access, "ghu_") ||
		!validDeviceToken(r.Refresh, "ghr_") || r.Expires <= 0 || r.Expires > 86400 ||
		r.RefreshExpires <= r.Expires || r.RefreshExpires > 366*86400 {
		return deviceGrant{}, errDeviceReply
	}
	return deviceGrant{Access: r.Access, Refresh: r.Refresh, AccessUntil: now.UTC().Add(time.Duration(r.Expires) * time.Second), RefreshUntil: now.UTC().Add(time.Duration(r.RefreshExpires) * time.Second)}, nil
}

func validDeviceToken(value, prefix string) bool {
	return strings.HasPrefix(value, prefix) && len(value) > len(prefix) && len(value) <= 1024 && bearerPattern.MatchString(value)
}
