package config

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestSkillRoots(t *testing.T) {
	cfg := Default()
	cfg.Workspace.Root = t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if roots, err := cfg.SkillRoots(); err != nil || len(roots) != 0 {
		t.Fatalf("%v, %v", roots, err)
	}
	cfg.Skills = Skills{Enabled: true, Directories: []string{"examples", "~/shared", "examples"}}
	want := []string{filepath.Join(cfg.Workspace.Root, ".agents", "skills"), filepath.Join(cfg.Workspace.Root, "examples"),
		filepath.Join(home, "shared"), filepath.Join(home, ".agents", "skills")}
	if roots, err := cfg.SkillRoots(); err != nil || !slices.Equal(roots, want) {
		t.Fatalf("%v, %v", roots, err)
	}
	cfg.Skills.Directories = []string{"~other/skills"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("unsupported home expansion passed validation")
	}
}
