package sidecar

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProtocol(t *testing.T) {
	frame := encodeRequest("12", ping, emptyParams)
	if string(frame) != `{"jsonrpc":"2.0","protocolVersion":1,"id":"12","method":"system.ping","params":{}}`+"\n" {
		t.Fatal("incorrect wire request")
	}
	valid := `{"jsonrpc":"2.0","protocolVersion":1,"id":"12","success":true,"result":{"message":"pong"}}`
	if r, err := parseResponse([]byte(valid)); err != nil || r.ID != "12" {
		t.Fatal("valid response rejected")
	}
	for _, invalid := range []string{
		"garbage", strings.Replace(valid, `"protocolVersion":1`, `"protocolVersion":2`, 1),
		strings.Replace(valid, `"12"`, `"01"`, 1),
		strings.Replace(valid, `"success":true`, `"success":false`, 1),
		strings.Replace(valid, `"result":{`, `"unexpected":0,"result":{`, 1),
		valid + "{}",
	} {
		if _, err := parseResponse([]byte(invalid)); !errors.Is(err, ErrProtocol) {
			t.Fatal("invalid response accepted")
		}
	}
	if _, _, err := splitFrame([]byte("partial"), true); err == nil {
		t.Fatal("unterminated response accepted")
	}
	if _, _, err := splitFrame(make([]byte, maxFrame+1), false); err == nil {
		t.Fatal("oversized response accepted")
	}
}

func helperCommand(t *testing.T, mode string) Command {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Command{executable: exe, entry: exe, args: []string{"-test.run=^TestSidecarPeer$", "--", mode}}
}

func testManager(t *testing.T, mode string, change func(*Config)) *Manager {
	t.Helper()
	cfg := Config{Command: helperCommand(t, mode), StartupTimeout: 3 * time.Second, RequestTimeout: time.Second, ShutdownTimeout: time.Second}
	if change != nil {
		change(&cfg)
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	return m
}

func TestSidecarPeer(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--" {
		return
	}
	mode := os.Args[len(os.Args)-1]
	if mode == "startup timeout" {
		time.Sleep(10 * time.Second)
		os.Exit(2)
	}
	if mode == "stderr closed" {
		_ = os.Stderr.Close()
	}
	if mode == "stderr flood" {
		fmt.Fprint(os.Stderr, strings.Repeat("PRIVATE-STDERR-DIAGNOSTIC\n", 10000))
	}
	scanner := bufio.NewScanner(os.Stdin)
	var held request
	send := func(id string, result string) {
		fmt.Printf(`{"jsonrpc":"2.0","protocolVersion":1,"id":%q,"success":true,"result":%s}`+"\n", id, result)
	}
	for scanner.Scan() {
		var r request
		if json.Unmarshal(scanner.Bytes(), &r) != nil {
			os.Exit(2)
		}
		switch r.Method {
		case handshake:
			version := 1
			if mode == "bad handshake" {
				version = 9
			}
			if os.Getenv("GROQ_API_KEY") != "" || os.Getenv("NODE_OPTIONS") != "" {
				os.Exit(3)
			}
			send(r.ID, fmt.Sprintf(`{"protocolVersion":%d,"methods":["system.handshake","system.health","system.ping","system.shutdown","diagnostic.delay"]}`, version))
		case ping:
			switch mode {
			case "crash":
				os.Exit(3)
			case "stdout closed":
				_ = os.Stdout.Close()
				time.Sleep(10 * time.Second)
				os.Exit(2)
			case "malformed":
				fmt.Println("PRIVATE-STDOUT-DIAGNOSTIC")
			case "unknown ID":
				send("987654", `{"message":"pong"}`)
			default:
				send(r.ID, `{"message":"pong"}`)
				if held.ID != "" {
					send(held.ID, `{"elapsed":true}`)
					held = request{}
				}
			}
		case delay:
			held = r
		case health:
			send(r.ID, `{"status":"ok"}`)
		case shutdown:
			if mode == "shutdown timeout" {
				time.Sleep(10 * time.Second)
				os.Exit(2)
			}
			send(r.ID, `{"stopped":true}`)
			os.Exit(0)
		}
	}
	os.Exit(0)
}

func TestFailuresAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		mode string
		err  error
	}{
		{"crash", ErrExited}, {"stdout closed", ErrExited}, {"malformed", ErrProtocol}, {"unknown ID", ErrProtocol},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			m := testManager(t, tc.mode, nil)
			if err := m.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			child := m.child
			if err := m.Ping(t.Context()); !errors.Is(err, tc.err) || strings.Contains(err.Error(), "PRIVATE") {
				t.Fatalf("unexpected error: %v", err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err := wait(ctx, child.reaped); err != nil {
				t.Fatal("process or one of its IO workers was left running")
			}
			child.mu.Lock()
			defer child.mu.Unlock()
			if len(child.pending) != 0 {
				t.Fatal("pending requests leaked")
			}
		})
	}
	for _, mode := range []string{"bad handshake", "startup timeout", "missing executable"} {
		t.Run(mode, func(t *testing.T) {
			m := testManager(t, mode, func(cfg *Config) {
				if mode == "startup timeout" {
					cfg.StartupTimeout = 120 * time.Millisecond
				}
				if mode == "missing executable" {
					cfg.Command.executable = filepath.Join(t.TempDir(), "missing")
				}
			})
			if err := m.Start(t.Context()); !errors.Is(err, ErrStartup) {
				t.Fatalf("startup error: %v", err)
			}
		})
	}
	t.Run("stderr closure is independent", func(t *testing.T) {
		t.Setenv("GROQ_API_KEY", "fake-test-secret")
		t.Setenv("NODE_OPTIONS", "fake-forbidden-option")
		m := testManager(t, "stderr closed", nil)
		if err := m.Health(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := m.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := m.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := m.Start(t.Context()); !errors.Is(err, ErrClosed) {
			t.Fatal("intentional shutdown allowed restart")
		}
	})
	t.Run("stderr drained without logging child data", func(t *testing.T) {
		var logs bytes.Buffer
		m := testManager(t, "stderr flood", func(c *Config) {
			c.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		})
		if err := m.Ping(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := m.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(logs.String(), "stderr received") || strings.Contains(logs.String(), "PRIVATE") {
			t.Fatal("stderr was not bounded and sanitized")
		}
	})
}

func TestConcurrentAndLateResponses(t *testing.T) {
	m := testManager(t, "normal", func(c *Config) { c.RequestTimeout = 150 * time.Millisecond })
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := m.Request(t.Context(), "forbidden", nil, nil); !errors.Is(err, ErrMethod) {
		t.Fatal("unknown method was not rejected")
	}
	if err := m.Request(t.Context(), delay, DelayParams{Milliseconds: 1}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("request timeout: %v", err)
	}
	if err := m.Ping(t.Context()); err != nil {
		t.Fatalf("late response disrupted ping: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.Request(ctx, delay, DelayParams{}, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation was ignored")
	}
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			if err := m.Ping(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
}

func TestRestartAndConcurrentShutdown(t *testing.T) {
	t.Run("shutdown interrupts restart backoff", func(t *testing.T) {
		m := testManager(t, "crash", func(c *Config) {
			c.Restart = RestartPolicy{MaxRestarts: 2, Backoff: time.Hour}
		})
		if err := m.Ping(t.Context()); !errors.Is(err, ErrExited) {
			t.Fatal(err)
		}
		restart := make(chan error, 1)
		go func() { restart <- m.Start(t.Context()) }()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if err := m.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-restart; !errors.Is(err, ErrClosed) && !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected restart result: %v", err)
		}
		if m.restarts != 0 {
			t.Fatal("shutdown allowed a new launch")
		}
	})
	t.Run("bounded restart and backoff", func(t *testing.T) {
		const backoff = 180 * time.Millisecond
		m := testManager(t, "crash", func(c *Config) { c.Restart = RestartPolicy{MaxRestarts: 1, Backoff: backoff, StableFor: time.Hour} })
		if err := m.Ping(t.Context()); !errors.Is(err, ErrExited) {
			t.Fatal(err)
		}
		first := m.child
		if err := m.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if m.child == first || m.readyAt.Before(first.failedAt.Add(backoff)) {
			t.Fatal("restart bypassed policy")
		}
		if err := m.Ping(t.Context()); !errors.Is(err, ErrExited) {
			t.Fatal(err)
		}
		if err := m.Start(t.Context()); !errors.Is(err, ErrRestartLimit) {
			t.Fatal(err)
		}
	})
	t.Run("stable uptime resets budget", func(t *testing.T) {
		m := testManager(t, "crash", func(c *Config) {
			c.Restart = RestartPolicy{MaxRestarts: 1, Backoff: time.Millisecond, StableFor: time.Hour}
		})
		if err := m.Ping(t.Context()); !errors.Is(err, ErrExited) {
			t.Fatal(err)
		}
		if err := m.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.readyAt = m.readyAt.Add(-2 * time.Hour) // Simulate stable uptime without a long sleep.
		if err := m.Ping(t.Context()); !errors.Is(err, ErrExited) {
			t.Fatal(err)
		}
		if err := m.Start(t.Context()); err != nil {
			t.Fatalf("stable uptime did not replenish restart budget: %v", err)
		}
	})
	t.Run("concurrent shutdown timeout", func(t *testing.T) {
		m := testManager(t, "shutdown timeout", func(c *Config) { c.ShutdownTimeout = 150 * time.Millisecond })
		if err := m.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		child := m.child
		var workers sync.WaitGroup
		for range 3 {
			workers.Go(func() {
				if err := m.Shutdown(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("shutdown timeout: %v", err)
				}
			})
		}
		workers.Wait()
		select {
		case <-child.reaped:
		default:
			t.Fatal("timed out child was not reaped")
		}
		if err := m.Start(t.Context()); !errors.Is(err, ErrClosed) {
			t.Fatal("shutdown restarted")
		}
	})
}
