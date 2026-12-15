// boba-auth runs the loopback GitHub authorization broker.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"time"

	"boba/internal/authbroker"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	mode := flag.String("mode", "development", "broker deployment mode")
	origin := flag.String("origin", "", "canonical HTTPS broker origin")
	listen := flag.String("listen", "127.0.0.1:8443", "IPv4 loopback bind address")
	cert := flag.String("tls-cert", "", "trusted development TLS certificate")
	key := flag.String("tls-key", "", "development TLS private key")
	cloudflareDev := flag.Bool("dev-cloudflare-proxy", false, "development only: accept Cloudflare forwarding headers from 127.0.0.1")
	fake := flag.Bool("dev-fake-issuer", false, "development only: use a fake issuer instead of GitHub")
	refreshDB := flag.String("dev-refresh-db", "", "development only: absolute SQLite refresh store path")
	refreshAuthority := flag.String("dev-refresh-authority-db", "", "development only: absolute independent authority path")
	createRefresh := flag.Bool("dev-create-refresh-store", false, "development only: explicitly provision a new store and authority")
	manifestRoot := flag.String("dev-manifest-root-public", "", "development only: base64url Ed25519 manifest root public key")
	manifestRootEpoch := flag.String("dev-manifest-root-epoch", "", "development only: manifest root epoch")
	manifestRootNotBefore := flag.Int64("dev-manifest-root-not-before", 0, "development only: manifest root Unix not-before time")
	manifestFile := flag.String("dev-sender-manifest", "", "development only: absolute path to a root-signed canonical sender manifest")
	manifestSignatureFile := flag.String("dev-sender-manifest-signature", "", "development only: absolute path to the base64url Ed25519 signature")
	senderKeyFile := flag.String("dev-refresh-sender-key-file", "", "development only: absolute private X25519 key file outside the workspace")
	senderKeyID := flag.String("dev-refresh-sender-key-id", "", "development only: authorized X25519 sender key ID")
	flag.Parse()
	if err := validateMode(*mode); err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || host != "127.0.0.1" || *cert == "" || *key == "" || flag.NArg() != 0 {
		return errors.New("provide a loopback listen address and a development TLS certificate and key")
	}
	var broker *authbroker.Broker
	if *fake {
		newBroker := authbroker.New
		if *cloudflareDev {
			newBroker = authbroker.NewDevelopmentCloudflareProxy
		}
		broker, err = newBroker(*origin)
	} else {
		broker, err = authbroker.NewGitHub(*origin, os.Getenv("BOBA_GITHUB_CLIENT_ID"), os.Getenv("BOBA_GITHUB_CLIENT_SECRET"), *cloudflareDev, nil)
	}
	if err != nil {
		return err
	}
	certificate, err := tls.LoadX509KeyPair(*cert, *key)
	if err != nil {
		return errors.New("could not load the development broker TLS certificate and key")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	config := localRefreshConfig{database: *refreshDB, authority: *refreshAuthority, create: *createRefresh,
		origin: *origin, clientID: os.Getenv("BOBA_GITHUB_CLIENT_ID"), rootPublic: *manifestRoot,
		rootEpoch: *manifestRootEpoch, rootNotBefore: *manifestRootNotBefore,
		manifestFile: *manifestFile, manifestSignatureFile: *manifestSignatureFile,
		senderKeyFile: *senderKeyFile, senderKeyID: *senderKeyID}
	store, err := configureLocalRefresh(ctx, broker, config, *fake, os.Getenv)
	if err != nil {
		return err
	}
	if store != nil {
		defer store.Close()
	}
	server := &http.Server{Addr: *listen, Handler: broker, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 6 * time.Second,
		WriteTimeout: 6 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	if config.senderKeyFile != "" {
		server.WriteTimeout = 12 * time.Second
	}
	err = serveBroker(ctx, server, certificate, func(addr net.Addr) {
		if *fake {
			fmt.Fprintf(os.Stderr, "Development broker with fake issuer listening on https://%s\n", addr)
		} else {
			fmt.Fprintf(os.Stderr, "Development GitHub authorization broker listening on https://%s\n", addr)
		}
		if store != nil {
			if config.senderKeyFile != "" {
				fmt.Fprintln(os.Stderr, "Development-only SQLite store and live GitHub refresh dispatch enabled.")
			} else {
				fmt.Fprintln(os.Stderr, "Development-only SQLite enrollment and manifest store enabled. Refresh dispatch is unavailable.")
			}
		}
		if *cloudflareDev {
			fmt.Fprintln(os.Stderr, "Cloudflare proxy mode enabled for development; origin TLS and exact Host are required.")
		}
	})
	if err == nil && ctx.Err() != nil {
		fmt.Fprintln(os.Stderr, "Authorization broker stopped.")
	}
	return err
}

func validateMode(mode string) error {
	switch mode {
	case "development":
		return nil
	case "production":
		return errors.New("production broker startup requires a supported production refresh store and restore authority")
	default:
		return errors.New("unknown broker deployment mode")
	}
}

func serveBroker(ctx context.Context, server *http.Server, certificate tls.Certificate, ready func(net.Addr)) error {
	listener, err := net.Listen("tcp4", server.Addr)
	if err != nil {
		return fmt.Errorf("could not bind authorization broker on %s: %w", server.Addr, err)
	}
	defer listener.Close()
	server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.BaseContext = func(net.Listener) context.Context { return context.WithoutCancel(ctx) }
	if ctx.Err() != nil {
		return nil
	}
	ready(listener.Addr())
	stopped := make(chan error, 1)
	go func() { stopped <- server.ServeTLS(listener, "", "") }()
	select {
	case err := <-stopped:
		if errors.Is(err, http.ErrServerClosed) && ctx.Err() != nil {
			return nil
		}
		return errors.New("authorization broker HTTPS server stopped unexpectedly")
	case <-ctx.Done():
		deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr := server.Shutdown(deadline)
		if shutdownErr != nil {
			_ = server.Close()
		}
		err := <-stopped
		if shutdownErr != nil {
			return errors.New("authorization broker exceeded its graceful shutdown deadline")
		}
		if !errors.Is(err, http.ErrServerClosed) {
			return errors.New("authorization broker HTTPS server stopped unexpectedly")
		}
		return nil
	}
}
