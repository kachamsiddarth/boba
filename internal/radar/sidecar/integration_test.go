package sidecar

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompiledNodeSidecar(t *testing.T) {
	if os.Getenv("BOBA_TEST_RADAR_NODE") != "1" {
		t.Skip("build radar-sidecar and set BOBA_TEST_RADAR_NODE=1")
	}
	command, err := Development("", filepath.Join("..", "..", "..", "radar-sidecar", "dist", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	manager, err := New(Config{Command: command})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Shutdown(context.Background())
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	if err := manager.Start(ctx); err != nil {
		t.Fatal(err)
	}
	child := manager.child
	if err := manager.Health(ctx); err != nil {
		t.Fatal(err)
	}
	requestCtx, abort := context.WithCancel(ctx)
	defer abort()
	done := make(chan error, 1)
	go func() {
		done <- manager.Request(requestCtx, delay, DelayParams{Milliseconds: 5000}, new(DelayResult))
	}()
	for {
		child.mu.Lock()
		active := len(child.pending) > 0
		child.mu.Unlock()
		if active {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("delay request did not start")
		case <-time.After(time.Millisecond):
		}
	}
	if err := manager.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Fatal("diagnostic call completed before the independent ping")
	default:
	}
	abort()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled diagnostic: %v", err)
	}
	if err := manager.Request(ctx, delay, DelayParams{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := manager.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-child.reaped:
	default:
		t.Fatal("compiled Node sidecar was not reaped")
	}
	if !child.exitOK {
		t.Fatal("compiled Node sidecar did not exit cleanly")
	}
}

func TestCompiledNodeCrashAndRestart(t *testing.T) {
	if os.Getenv("BOBA_TEST_RADAR_NODE") != "1" {
		t.Skip("build radar-sidecar and set BOBA_TEST_RADAR_NODE=1")
	}
	command, err := Development("", filepath.Join("..", "..", "..", "radar-sidecar", "dist", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	manager, err := New(Config{Command: command, Restart: RestartPolicy{MaxRestarts: 1, Backoff: time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Shutdown(context.Background())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := manager.Start(ctx); err != nil {
		t.Fatal(err)
	}
	first := manager.child
	waiting := make(chan error, 1)
	go func() { waiting <- manager.Request(ctx, delay, DelayParams{Milliseconds: 5000}, nil) }()
	for {
		first.mu.Lock()
		pending := len(first.pending) > 0
		first.mu.Unlock()
		if pending {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("request never became pending")
		case <-time.After(time.Millisecond):
		}
	}
	if err := first.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := <-waiting; !errors.Is(err, ErrExited) {
		t.Fatalf("interrupted request returned %v", err)
	}
	if err := manager.Ping(ctx); err != nil || manager.child == first {
		t.Fatalf("new request could not start a replacement: %v", err)
	}
}
