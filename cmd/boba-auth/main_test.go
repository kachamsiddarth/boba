package main

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boba/internal/authbroker"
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

func TestBrokerGracefullyDrainsAnActiveRequest(t *testing.T) {
	trusted := httptest.NewTLSServer(nil)
	defer trusted.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, finish := make(chan struct{}), make(chan struct{})
	server := &http.Server{Addr: "127.0.0.1:0", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-finish:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
			t.Error("shutdown canceled an in-flight handler")
		}
	})}
	ready := make(chan net.Addr, 1)
	stopped := make(chan error, 1)
	go func() {
		stopped <- serveBroker(ctx, server, trusted.TLS.Certificates[0], func(a net.Addr) { ready <- a })
	}()
	var addr net.Addr
	select {
	case addr = <-ready:
	case err := <-stopped:
		t.Fatalf("broker failed startup: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("broker did not report readiness")
	}
	client := trusted.Client()
	client.Timeout = 5 * time.Second
	result := make(chan int, 1)
	go func() {
		resp, err := client.Get("https://" + addr.String())
		if err != nil {
			result <- 0
			return
		}
		resp.Body.Close()
		result <- resp.StatusCode
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not enter handler")
	}
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if conn, err := net.DialTimeout("tcp4", addr.String(), 100*time.Millisecond); err != nil {
			break
		} else {
			conn.Close()
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(finish)
	if status := <-result; status != http.StatusNoContent {
		t.Fatalf("in-flight request returned HTTP %d", status)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

func TestDevelopmentStoreRequiresExplicitProvisioningAndProductionFailsClosed(t *testing.T) {
	if validateMode("production") == nil || validateMode("invalid") == nil || validateMode("development") != nil {
		t.Fatal("unexpected broker mode validation")
	}
	broker := func() *authbroker.Broker {
		t.Helper()
		b, err := authbroker.NewGitHub("https://broker.example", "fixture-app", "fixture-secret-only-in-test", false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	ctx := context.Background()
	trust := developmentManifestFixture(t, "https://broker.example", "fixture-app")
	trust.database, trust.authority = filepath.Join(t.TempDir(), "store.db"), filepath.Join(t.TempDir(), "authority.db")
	config := trust
	getenv := func(name string) string {
		if name == "BOBA_AUTH_PROTOCOL_SEED" {
			return "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE"
		}
		return "AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI"
	}
	if store, err := configureLocalRefresh(ctx, broker(), config, false, getenv); store != nil || err == nil {
		t.Fatal("broker silently initialized a missing store")
	}
	if _, err := os.Stat(config.database); !os.IsNotExist(err) {
		t.Fatal("failed open created a store file")
	}
	config.create = true
	store, err := configureLocalRefresh(ctx, broker(), config, false, getenv)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	config.create = false
	store, err = configureLocalRefresh(ctx, broker(), config, false, getenv)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got, err := configureLocalRefresh(ctx, broker(), config, true, getenv); got != nil || err == nil {
		t.Fatal("fake issuer was allowed to enable the persistent enrollment service")
	}
}
