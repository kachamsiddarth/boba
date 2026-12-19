package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"boba/internal/radar/indexing"
	"boba/internal/radar/sidecar"
)

func TestRadarSourceLaunchRequiresExplicitEntrypoint(t *testing.T) {
	if os.Getenv("BOBA_TEST_RADAR_NODE") != "1" {
		t.Skip("set BOBA_TEST_RADAR_NODE=1 to verify the compiled local sidecar")
	}
	if _, err := tuiRadarSidecar("", sidecar.ProviderOllama, ""); !errors.Is(err, sidecar.ErrBundle) ||
		!errors.Is(err, sidecar.ErrNodeExecutable) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("root-only go test launch did not preserve the missing bundled executable error: %v", err)
	}
	entry := filepath.Join("..", "..", "radar-sidecar", "dist", "index.js")
	manager, err := tuiRadarSidecar(entry, sidecar.ProviderOllama, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
	knowledge, err := manager.Knowledge()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	service, err := indexing.New([]string{root}, knowledge)
	if err != nil {
		t.Fatal(err)
	}
	if repos, err := service.Discover(t.Context()); err != nil || len(repos) != 1 {
		t.Fatalf("local checkout discovery failed: %v", err)
	}
	if capabilities, err := knowledge.Capabilities(t.Context()); err != nil || capabilities.Active != sidecar.ProviderOllama {
		t.Fatalf("explicit entrypoint did not complete the handshake and knowledge RPC: %v", err)
	}
}
