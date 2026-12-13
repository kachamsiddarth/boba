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
	origin := flag.String("origin", "", "canonical HTTPS broker origin")
	listen := flag.String("listen", "127.0.0.1:8443", "IPv4 loopback bind address")
	cert := flag.String("tls-cert", "", "trusted development TLS certificate")
	key := flag.String("tls-key", "", "development TLS private key")
	cloudflareDev := flag.Bool("dev-cloudflare-proxy", false, "development only: accept Cloudflare forwarding headers from 127.0.0.1")
	fake := flag.Bool("dev-fake-issuer", false, "development only: use a fake issuer instead of GitHub")
	flag.Parse()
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
	server := &http.Server{Addr: *listen, Handler: broker, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 6 * time.Second,
		WriteTimeout: 6 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	err = serveBroker(ctx, server, certificate, func(addr net.Addr) {
		if *fake {
			fmt.Fprintf(os.Stderr, "Development broker with fake issuer listening on https://%s\n", addr)
		} else {
			fmt.Fprintf(os.Stderr, "GitHub authorization broker listening on https://%s\n", addr)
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

func serveBroker(ctx context.Context, server *http.Server, certificate tls.Certificate, ready func(net.Addr)) error {
	listener, err := net.Listen("tcp4", server.Addr)
	if err != nil {
		return fmt.Errorf("could not bind authorization broker on %s: %w", server.Addr, err)
	}
	defer listener.Close()
	server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{certificate}}
	server.BaseContext = func(net.Listener) context.Context { return ctx }
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	if ctx.Err() != nil {
		return nil
	}
	ready(listener.Addr())
	err = server.ServeTLS(listener, "", "")
	if errors.Is(err, http.ErrServerClosed) && ctx.Err() != nil {
		return nil
	}
	return errors.New("authorization broker HTTPS server stopped unexpectedly")
}
