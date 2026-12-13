package main

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBrokerReportsBindFailureWithoutReadiness(t *testing.T) {
	occupied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	ready := false
	err = serveBroker(context.Background(), &http.Server{Addr: occupied.Addr().String()}, tls.Certificate{}, func(net.Addr) { ready = true })
	if ready || err == nil || !strings.Contains(err.Error(), "could not bind authorization broker") {
		t.Fatalf("misreported broker startup: ready=%v err=%v", ready, err)
	}
}

func TestBrokerListenerShutdown(t *testing.T) {
	trusted := httptest.NewTLSServer(nil)
	defer trusted.Close()
	certificate := trusted.TLS.Certificates[0]
	for _, interrupted := range []bool{true, false} {
		t.Run(map[bool]string{true: "intentional cancellation", false: "unexpected server closure"}[interrupted], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			server := &http.Server{Addr: "127.0.0.1:0", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})}
			ready := make(chan net.Addr, 1)
			finished := make(chan error, 1)
			go func() { finished <- serveBroker(ctx, server, certificate, func(addr net.Addr) { ready <- addr }) }()
			select {
			case addr := <-ready:
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+addr.String(), nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := trusted.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusNoContent {
					t.Fatalf("broker readiness returned HTTP %d", resp.StatusCode)
				}
				if interrupted {
					cancel()
				} else if err := server.Close(); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-finished:
					if interrupted && err != nil || !interrupted && (err == nil || !strings.Contains(err.Error(), "stopped unexpectedly")) {
						t.Fatalf("incorrect broker shutdown outcome: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("broker did not stop")
				}
				conn, err := net.DialTimeout("tcp4", addr.String(), time.Second)
				if err == nil {
					conn.Close()
					t.Fatal("listener remained open after broker exit")
				}
			case err := <-finished:
				t.Fatalf("broker exited before readiness: %v", err)
			case <-ctx.Done():
				t.Fatal("broker startup timed out")
			}
		})
	}
}
