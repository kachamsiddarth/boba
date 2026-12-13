package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoragePath(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(project, "boba.yaml")
	if err := os.WriteFile(cfgPath, []byte("workspace: {root: .}\nstorage: {path: ../private/session.db}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(base, "private", "session.db")
	if cfg.Storage.Path != want {
		t.Fatalf("path=%q want=%q", cfg.Storage.Path, want)
	}
	got, err := cfg.Storage.Resolve(cfg.Workspace)
	canonical, canonicalErr := filepath.EvalSymlinks(base)
	if err != nil || canonicalErr != nil || got != filepath.Join(canonical, "private", "session.db") {
		t.Fatalf("resolved=%q error=%v", got, err)
	}
	for _, path := range []string{filepath.Join(project, "sessions.db"), "file:session.db", "bad.sqlite"} {
		if _, err := (Storage{Path: path}).Resolve(cfg.Workspace); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
	// If the user-selected workspace contains the normal default directory,
	// reject the default instead of putting state inside that workspace.
	userDir, err := os.UserConfigDir()
	if err == nil {
		if _, err := (Storage{}).Resolve(Workspace{Root: userDir}); err == nil {
			t.Fatal("default storage accepted inside workspace")
		}
	}
	t.Run("symlink parent", func(t *testing.T) {
		link := filepath.Join(base, "link")
		if err := os.Symlink(project, link); err != nil {
			t.Skip("symlinks unavailable")
		}
		if _, err := (Storage{Path: filepath.Join(link, "sessions.db")}).Resolve(cfg.Workspace); err == nil {
			t.Fatal("linked path bypassed containment")
		}
	})
}
