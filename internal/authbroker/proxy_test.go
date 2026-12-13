package authbroker

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"boba/internal/authproto"
)

func TestDevelopmentCloudflareProxyPolicy(t *testing.T) {
	strict, err := New(testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	dev, err := NewDevelopmentCloudflareProxy(testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		broker *Broker
		modify func(*http.Request)
		status int
	}{
		{"direct strict", strict, nil, 404},
		{"direct loopback with mode", dev, nil, 404},
		{"strict rejects for", strict, proxyHeader("X-Forwarded-For", "203.0.113.10"), 400},
		{"strict rejects proto", strict, proxyHeader("X-Forwarded-Proto", "https"), 400},
		{"trusted Cloudflare headers", dev, func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "203.0.113.10")
			r.Header.Set("X-Forwarded-Proto", "https")
			r.Header.Set("CF-Connecting-IP", "203.0.113.10")
		}, 404},
		{"bare ipv6 visitor", dev, proxyHeader("X-Forwarded-For", "2001:db8::2"), 404},
		{"non-loopback peer with forwarding", dev, func(r *http.Request) {
			r.RemoteAddr = "192.0.2.5:48122"
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
			r.Header.Set("X-Forwarded-Proto", "https")
		}, 400},
		{"non-loopback peer without forwarding", dev, func(r *http.Request) {
			r.RemoteAddr = "192.0.2.5:48122"
		}, 400},
		{"other ipv4 loopback", dev, func(r *http.Request) { r.RemoteAddr = "127.0.0.2:48122" }, 400},
		{"ipv6 loopback peer", dev, func(r *http.Request) { r.RemoteAddr = "[::1]:48122" }, 400},
		{"mapped peer", dev, func(r *http.Request) { r.RemoteAddr = "[::ffff:127.0.0.1]:48122" }, 400},
		{"peer without port", dev, func(r *http.Request) { r.RemoteAddr = "127.0.0.1" }, 400},
		{"spoofed forwarded host", dev, func(r *http.Request) {
			r.Host = "attacker.example"
			r.Header.Set("X-Forwarded-Host", "broker.example")
		}, 400},
		{"forwarded host even when matching", dev, proxyHeader("X-Forwarded-Host", "broker.example"), 400},
		{"forwarded standard header", dev, proxyHeader("Forwarded", "proto=https;host=broker.example"), 400},
		{"original host", dev, proxyHeader("X-Original-Host", "broker.example"), 400},
		{"forwarded port", dev, proxyHeader("X-Forwarded-Port", "443"), 400},
		{"wrong host with allowed headers", dev, func(r *http.Request) {
			r.Host = "attacker.example"
			r.Header.Set("X-Forwarded-Proto", "https")
		}, 400},
		{"no origin TLS", dev, func(r *http.Request) {
			r.TLS = nil
			r.Header.Set("X-Forwarded-Proto", "https")
		}, 400},
		{"for empty", dev, proxyHeader("X-Forwarded-For", ""), 400},
		{"for hostname", dev, proxyHeader("X-Forwarded-For", "localhost"), 400},
		{"for chain", dev, proxyHeader("X-Forwarded-For", "203.0.113.10, 203.0.113.11"), 400},
		{"for with port", dev, proxyHeader("X-Forwarded-For", "203.0.113.10:8443"), 400},
		{"for with zone", dev, proxyHeader("X-Forwarded-For", "fe80::1%eth0"), 400},
		{"duplicate for", dev, proxyHeader("X-Forwarded-For", "203.0.113.10", "203.0.113.10"), 400},
		{"proto http", dev, proxyHeader("X-Forwarded-Proto", "http"), 400},
		{"proto empty", dev, proxyHeader("X-Forwarded-Proto", ""), 400},
		{"proto list", dev, proxyHeader("X-Forwarded-Proto", "https, https"), 400},
		{"duplicate proto", dev, proxyHeader("X-Forwarded-Proto", "https", "https"), 400},
		{"duplicate with mixed casing", dev, func(r *http.Request) {
			r.Header["X-Forwarded-Proto"] = []string{"https"}
			r.Header["x-forwarded-proto"] = []string{"https"}
		}, 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, testOrigin+"/unknown", nil)
			r.RequestURI = "/unknown"
			r.URL.Scheme, r.URL.Host = "", ""
			r.RemoteAddr = "127.0.0.1:48122"
			if test.modify != nil {
				test.modify(r)
			}
			w := httptest.NewRecorder()
			test.broker.ServeHTTP(w, r)
			if w.Code != test.status {
				t.Fatalf("HTTP %d, want %d", w.Code, test.status)
			}
		})
	}
}

func proxyHeader(name string, values ...string) func(*http.Request) {
	return func(r *http.Request) { r.Header[name] = values }
}

func TestDevelopmentCloudflareProxyKeepsBrowserValidation(t *testing.T) {
	b, err := NewDevelopmentCloudflareProxy(testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, b)
	launch := authproto.StartPath(f.launch)
	r := formRequest(launch, "https://spoofed.example", url.Values{"proof": {f.proof}})
	r.RemoteAddr = "127.0.0.1:48122"
	r.Header.Set("X-Forwarded-For", "203.0.113.10")
	r.Header.Set("X-Forwarded-Proto", "https")
	if w := f.call(r); w.Code != http.StatusConflict {
		t.Fatalf("spoofed Origin got HTTP %d, want conflict", w.Code)
	}
	goodStart := formRequest(launch, authproto.Loopback(55001), url.Values{"proof": {f.proof}})
	goodStart.RemoteAddr = r.RemoteAddr
	goodStart.Header.Set("X-Forwarded-For", "203.0.113.10")
	goodStart.Header.Set("X-Forwarded-Proto", "https")
	w := f.call(goodStart)
	if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) != 1 {
		t.Fatalf("valid start got HTTP %d, want redirect with a cookie", w.Code)
	}
	issuer := formRequest(w.Header().Get("Location"), testOrigin, url.Values{"decision": {"allow"}})
	issuer.RemoteAddr = r.RemoteAddr
	issuer.AddCookie(w.Result().Cookies()[0])
	w = f.call(issuer)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("issuer got HTTP %d, want callback redirect", w.Code)
	}
	callback := httptest.NewRequest(http.MethodGet, testOrigin+w.Header().Get("Location"), nil)
	callback.RemoteAddr = r.RemoteAddr
	callback.Header.Set("X-Forwarded-For", "203.0.113.10")
	callback.Header.Set("X-Forwarded-Proto", "https")
	if w := f.call(callback); w.Code != http.StatusConflict {
		t.Fatalf("callback without browser cookie got HTTP %d, want conflict", w.Code)
	}
}
