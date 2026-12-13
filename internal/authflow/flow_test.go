package authflow

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/authbroker"
	"boba/internal/authproto"
	"boba/internal/credentials"
)

type testSigner struct{ key *ecdsa.PrivateKey }

func (s testSigner) PublicKey(context.Context) (*ecdsa.PublicKey, error) {
	return &s.key.PublicKey, nil
}
func (s testSigner) SignDigest(_ context.Context, b []byte) ([]byte, error) {
	return ecdsa.SignASN1(rand.Reader, s.key, b)
}

func runningBroker(t *testing.T) (*Client, *http.Client) {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	origin := "https://" + server.Listener.Addr().String()
	broker, err := authbroker.New(origin)
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = broker
	server.StartTLS()
	t.Cleanup(server.Close)
	return handoffClients(t, server)
}

func handoffClients(t *testing.T, server *httptest.Server) (*Client, *http.Client) {
	t.Helper()
	client, err := NewClient(server.URL, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Transport: server.Client().Transport, Jar: jar, Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return client, browser
}

func TestBrowserHandoffThroughCloudflareStyleProxy(t *testing.T) {
	edge := httptest.NewUnstartedServer(nil)
	publicOrigin := "https://" + edge.Listener.Addr().String()
	broker, err := authbroker.NewDevelopmentCloudflareProxy(publicOrigin)
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewTLSServer(broker)
	t.Cleanup(upstream.Close)
	destination, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	edge.Config.Handler = &httputil.ReverseProxy{
		Transport: upstream.Client().Transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(destination)
			r.Out.Host = r.In.Host
			r.Out.Header.Set("X-Forwarded-For", "203.0.113.10")
			r.Out.Header.Set("X-Forwarded-Proto", "https")
		},
	}
	edge.StartTLS()
	t.Cleanup(edge.Close)
	client, browser := handoffClients(t, edge)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err = client.Connect(ctx, testSigner{key}, func(ctx context.Context, address string) error {
		return simulateBrowser(ctx, browser, address, "allow")
	})
	if err != nil {
		t.Fatalf("proxied handoff failed: %v", err)
	}
}

func browserRequest(ctx context.Context, browser *http.Client, method, address, origin, content, body string) (int, http.Header, string, error) {
	r, err := http.NewRequestWithContext(ctx, method, address, strings.NewReader(body))
	if err != nil {
		return 0, nil, "", err
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if content != "" {
		r.Header.Set("Content-Type", content)
	}
	res, err := browser.Do(r)
	if err != nil {
		return 0, nil, "", err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8192))
	return res.StatusCode, res.Header, string(data), err
}

func simulateBrowser(ctx context.Context, browser *http.Client, start, decision string) error {
	return simulateBrowserWithPause(ctx, browser, start, decision, nil)
}

func simulateBrowserWithPause(ctx context.Context, browser *http.Client, start, decision string, pause func() error) error {
	const form = "application/x-www-form-urlencoded"
	local, err := url.Parse(start)
	if err != nil {
		return err
	}
	localOrigin := local.Scheme + "://" + local.Host
	status, _, page, err := browserRequest(ctx, browser, "GET", start, "", "", "")
	if err != nil || status != 200 {
		return fmt.Errorf("bootstrap: HTTP %d, %w", status, err)
	}
	fields := regexp.MustCompile(`action="(https://[^"]+)".*name="proof" value="([A-Za-z0-9_-]{43})"`).FindStringSubmatch(page)
	if fields == nil {
		return errors.New("missing bootstrap form")
	}
	remote, err := url.Parse(fields[1])
	if err != nil || remote.RawQuery != "" || remote.Fragment != "" {
		return errors.New("unsafe broker start URL")
	}
	brokerOrigin := remote.Scheme + "://" + remote.Host
	status, h, _, err := browserRequest(ctx, browser, "POST", fields[1], localOrigin, form, url.Values{"proof": {fields[2]}}.Encode())
	if err != nil || status != 303 {
		return fmt.Errorf("start: HTTP %d, %w", status, err)
	}
	issuer := brokerOrigin + h.Get("Location")
	status, _, issuerPage, err := browserRequest(ctx, browser, "GET", issuer, "", "", "")
	if err != nil || status != 200 {
		return fmt.Errorf("issuer: HTTP %d, %w", status, err)
	}
	var callback string
	if decision == "mock-github" {
		match := regexp.MustCompile(`href="(https://github.com/[^"]+)"`).FindStringSubmatch(issuerPage)
		if len(match) != 2 {
			return errors.New("missing GitHub authorization URL")
		}
		authorize, err := url.Parse(html.UnescapeString(match[1]))
		if err != nil || authorize.Query().Get("redirect_uri") != brokerOrigin+"/oauth/github/callback" {
			return errors.New("unexpected registered callback")
		}
		callback = authorize.Query().Get("redirect_uri") + "?" + url.Values{
			"state": {authorize.Query().Get("state")}, "code": {"fixture-oauth-code"}, "iss": {"https://github.com/login/oauth"},
		}.Encode()
	} else {
		status, h, _, err = browserRequest(ctx, browser, "POST", issuer, brokerOrigin, form, url.Values{"decision": {decision}}.Encode())
		if err != nil || status != 303 {
			return fmt.Errorf("fake authorization: HTTP %d, %w", status, err)
		}
		callback = brokerOrigin + h.Get("Location")
	}
	if pause != nil {
		if err := pause(); err != nil {
			return err
		}
	}
	status, h, _, err = browserRequest(ctx, browser, "GET", callback, "", "", "")
	if err != nil || status != 303 {
		return fmt.Errorf("callback: HTTP %d, %w", status, err)
	}
	finish, err := url.Parse(h.Get("Location"))
	if err != nil || finish.Scheme+"://"+finish.Host != localOrigin || finish.RawQuery != "" {
		return errors.New("unsafe finish destination")
	}
	ticket := strings.TrimPrefix(finish.Fragment, "ticket=")
	finish.Fragment = ""
	status, _, _, err = browserRequest(ctx, browser, "GET", finish.String(), "", "", "")
	if err != nil || status != 200 {
		return fmt.Errorf("finish: HTTP %d, %w", status, err)
	}
	status, _, _, err = browserRequest(ctx, browser, "POST", strings.TrimSuffix(finish.String(), "finish")+"deliver", localOrigin, "application/json", fmt.Sprintf(`{"ticket":%q}`, ticket))
	if err != nil || status != 204 {
		return fmt.Errorf("deliver: HTTP %d, %w", status, err)
	}
	return nil
}

type mockGitHubTransport func(*http.Request) (*http.Response, error)

func (f mockGitHubTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGitHubHandoffSurvivesBrowserConnectionIdleTimeout(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	origin := "https://" + server.Listener.Addr().String()
	broker, err := authbroker.NewGitHub(origin, "fixture-app", "fixture-secret-only-in-test", false,
		mockGitHubTransport(func(r *http.Request) (*http.Response, error) {
			var data string
			switch r.URL.String() {
			case "https://github.com/login/oauth/access_token":
				data = `{"access_token":"ghu_fixture","refresh_token":"ghr_fixture","expires_in":300,"refresh_token_expires_in":6000,"token_type":"bearer"}`
			case "https://api.github.com/user":
				data = `{"id":42,"login":"octocat"}`
			default:
				return nil, errors.New("unexpected upstream endpoint")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = broker
	server.Config.IdleTimeout = 100 * time.Millisecond
	var waiting atomic.Bool
	idleClosed := make(chan struct{}, 1)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if waiting.Load() && state == http.StateClosed {
			select {
			case idleClosed <- struct{}{}:
			default:
			}
		}
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	client, browser := handoffClients(t, server)
	signingKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var grant authproto.GitHubGrant
	err = client.handoff(ctx, testSigner{signingKey}, func(ctx context.Context, address string) error {
		return simulateBrowserWithPause(ctx, browser, address, "mock-github", func() error {
			waiting.Store(true)
			select {
			case <-idleClosed:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}, func(result authproto.GitHubGrant) { grant = result })
	if err != nil || grant.AccountID != "42" {
		t.Fatalf("delayed browser callback did not reach signed redemption: %v", err)
	}
}

func TestConnectDetectsBrokerShutdownWhileWaiting(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	broker, err := authbroker.New("https://" + server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = broker
	server.StartTLS()
	t.Cleanup(server.Close)
	client, browser := handoffClients(t, server)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	var local string
	err = client.Connect(ctx, testSigner{key}, func(_ context.Context, address string) error {
		local = address
		server.Close()
		return nil
	})
	if !errors.Is(err, ErrBrokerDisconnected) {
		t.Fatalf("waiting CLI did not detect broker shutdown: %v", err)
	}
	if resp, err := browser.Get(local); err == nil {
		resp.Body.Close()
		t.Fatal("CLI loopback listener remained open after broker shutdown")
	}
}

type failingProfileConnector struct {
	store    *credentials.Store
	received bool
}

func (f *failingProfileConnector) ConnectProfile(ctx context.Context, authorize func(credentials.SigningKey) (credentials.ProfileID, credentials.Profile, error)) error {
	return f.store.WithTemporarySigningKey(ctx, func(key credentials.SigningKey) error {
		id, profile, err := authorize(key)
		if err != nil {
			return err
		}
		f.received = id.Name == "work" && id.Registration == "github.com/fixture-app" &&
			profile.AccountID == "42" && profile.AccessToken == "ghu_fixture" && profile.RefreshToken == "ghr_fixture"
		return credentials.ErrVaultUnavailable
	})
}

func TestMockGitHubHandoffDoesNotReportSuccessAfterVaultFailure(t *testing.T) {
	if os.Getenv("BOBA_TEST_WINDOWS_CREDENTIALS") != "1" {
		t.Skip("enable the disposable Windows CNG integration tests")
	}
	store, err := credentials.OpenLocal()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	origin := "https://" + server.Listener.Addr().String()
	broker, err := authbroker.NewGitHub(origin, "fixture-app", "fixture-secret-only-in-test", false,
		mockGitHubTransport(func(r *http.Request) (*http.Response, error) {
			var data string
			switch r.URL.String() {
			case "https://github.com/login/oauth/access_token":
				data = `{"access_token":"ghu_fixture","refresh_token":"ghr_fixture","expires_in":300,"refresh_token_expires_in":6000,"token_type":"bearer"}`
			case "https://api.github.com/user":
				data = `{"id":42,"login":"octocat"}`
			default:
				return nil, errors.New("unexpected upstream endpoint")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = broker
	server.StartTLS()
	t.Cleanup(server.Close)
	client, browser := handoffClients(t, server)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	vault := &failingProfileConnector{store: store}
	login, err := client.ConnectGitHub(ctx, vault, "work", "fixture-app", func(ctx context.Context, address string) error {
		return simulateBrowser(ctx, browser, address, "mock-github")
	})
	if !vault.received || login != "" || !errors.Is(err, credentials.ErrVaultUnavailable) {
		t.Fatalf("connect reported an incorrect save outcome: %v", err)
	}
	vault.received = false
	login, err = client.ConnectGitHub(ctx, vault, "work", "different-app", func(ctx context.Context, address string) error {
		return simulateBrowser(ctx, browser, address, "mock-github")
	})
	if vault.received || login != "" || err == nil || !strings.Contains(err.Error(), "different GitHub App") {
		t.Fatal("connect accepted a grant for the wrong GitHub App")
	}
}

func TestBrowserHandoff(t *testing.T) {
	for _, mode := range []string{"allow", "deny", "browser failure", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			client, browser := runningBroker(t)
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			var visited string
			err = client.Connect(ctx, testSigner{key}, func(ctx context.Context, address string) error {
				visited = address
				switch mode {
				case "browser failure":
					return errors.New("browser failed with private material")
				case "cancelled":
					cancel()
					return nil
				default:
					err := simulateBrowser(ctx, browser, address, mode)
					if err != nil {
						t.Error(err)
					}
					return err
				}
			})
			want := map[string]error{"allow": nil, "deny": ErrDenied, "browser failure": ErrBrowser, "cancelled": context.Canceled}[mode]
			if !errors.Is(err, want) {
				t.Fatalf("connect error=%v, want %v", err, want)
			}
			if visited == "" {
				t.Fatal("browser was never invoked")
			}
			if res, err := browser.Get(visited); err == nil {
				res.Body.Close()
				t.Fatal("loopback listener remained open")
			}
		})
	}
}

func TestLoopbackValidation(t *testing.T) {
	local := newLoopback(55001, authproto.Random(), "https://broker.example/oauth/github/start/"+authproto.Random(), authproto.Random())
	req := httptest.NewRequest(http.MethodGet, local.path+"start", nil)
	req.Host = localAddress(local.origin)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	local.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("start=%d", w.Code)
	}
	cookie := w.Result().Cookies()[0]
	validBody := fmt.Sprintf(`{"ticket":%q}`, authproto.Random())
	for _, tc := range []struct {
		name, method, path, body string
		mutate                   func(*http.Request)
	}{
		{"host", "POST", "deliver", validBody, func(r *http.Request) { r.Host = "localhost:55001" }},
		{"origin", "POST", "deliver", validBody, func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:55002") }},
		{"no origin", "POST", "deliver", validBody, func(r *http.Request) { r.Header.Del("Origin") }},
		{"cookie", "POST", "deliver", validBody, func(r *http.Request) { r.Header.Set("Cookie", cookie.Name+"="+authproto.Random()) }},
		{"method", "GET", "deliver", "", nil},
		{"oversize", "POST", "deliver", strings.Repeat("x", 513), nil},
		{"malformed", "POST", "deliver", `{"ticket":"bad","ticket":"duplicate"}`, nil},
		{"encoded", "POST", "%64eliver", validBody, nil},
		{"normalized", "POST", "a/../deliver", validBody, nil},
		{"query", "POST", "deliver?secret=1", validBody, nil},
		{"forwarded", "POST", "deliver", validBody, func(r *http.Request) { r.Header.Set("X-Forwarded-Host", r.Host) }},
		{"absolute", "POST", "deliver", validBody, func(r *http.Request) { r.RequestURI = local.origin + r.RequestURI }},
		{"content type", "POST", "deliver", validBody, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }},
		{"remote", "POST", "deliver", validBody, func(r *http.Request) { r.RemoteAddr = "192.0.2.5:55001" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, local.path+tc.path, strings.NewReader(tc.body))
			r.Host = localAddress(local.origin)
			r.RemoteAddr = "127.0.0.1:12345"
			r.Header.Set("Origin", local.origin)
			r.Header.Set("Content-Type", "application/json")
			r.AddCookie(cookie)
			if tc.mutate != nil {
				tc.mutate(r)
			}
			w := httptest.NewRecorder()
			local.ServeHTTP(w, r)
			if w.Code < 400 || len(local.tickets) != 0 {
				t.Fatalf("unsafe local request accepted: %d", w.Code)
			}
		})
	}
}

func TestBrokerFailureDoesNotLaunchBrowser(t *testing.T) {
	client, browser := runningBroker(t)
	// Force a TLS trust failure against the development certificate.
	client.http.Transport = &http.Transport{}
	defer browser.CloseIdleConnections()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	err = client.Connect(context.Background(), testSigner{key}, func(context.Context, string) error {
		t.Fatal("browser opened after a broker failure")
		return nil
	})
	if !errors.Is(err, ErrBroker) {
		t.Fatalf("connect error = %v", err)
	}
}

func TestBrowserHandoffWithTemporaryCNGKey(t *testing.T) {
	if os.Getenv("BOBA_TEST_WINDOWS_CREDENTIALS") != "1" {
		t.Skip("enable the disposable Windows CNG integration tests")
	}
	store, err := credentials.OpenLocal()
	if err != nil {
		t.Fatal(err)
	}
	client, browser := runningBroker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var keyRef credentials.KeyRef
	err = store.WithTemporarySigningKey(ctx, func(key credentials.SigningKey) error {
		keyRef = key.Reference()
		return client.Connect(ctx, key, func(ctx context.Context, start string) error {
			return simulateBrowser(ctx, browser, start, "allow")
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenSigningKey(ctx, keyRef); !errors.Is(err, credentials.ErrKeyNotFound) {
		t.Fatalf("temporary signing key was not removed: %v", err)
	}
}
