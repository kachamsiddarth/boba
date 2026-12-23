package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type Skills struct {
	Enabled     bool     `yaml:"enabled,omitempty"`
	Directories []string `yaml:"directories,omitempty"`
}

func (s Skills) validate() error {
	if len(s.Directories) > 8 {
		return errors.New("skills.directories supports at most eight additional roots")
	}
	for _, path := range s.Directories {
		if strings.TrimSpace(path) == "" || strings.ContainsAny(path, "\x00\r\n") ||
			(strings.HasPrefix(path, "~") && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, "~\\")) ||
			(!filepath.IsAbs(path) && (filepath.VolumeName(path) != "" || strings.HasPrefix(path, "\\"))) {
			return errors.New("skills.directories requires absolute, workspace-relative, or ~/ paths")
		}
	}
	return nil
}

// SkillRoots lists workspace, explicit and user roots in precedence order.
func (c Config) SkillRoots() ([]string, error) {
	if !c.Skills.Enabled {
		return nil, nil
	}
	if err := c.Skills.validate(); err != nil {
		return nil, err
	}
	workspace, err := c.Workspace.ResolveRoot()
	if err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	var roots []string
	seen := make(map[string]bool)
	add := func(path string) error {
		path, err := filepath.Abs(path)
		if err != nil || filepath.Dir(path) == path {
			return errors.New("skills root must be a directory below the filesystem root")
		}
		if !seen[path] {
			roots = append(roots, path)
			seen[path] = true
		}
		return nil
	}
	if workspace != "" {
		if err := add(filepath.Join(workspace, ".agents", "skills")); err != nil {
			return nil, err
		}
	}
	for _, path := range c.Skills.Directories {
		switch {
		case strings.HasPrefix(path, "~"):
			if home == "" {
				return nil, errors.New("cannot expand skills directory without a home directory")
			}
			path = filepath.Join(home, path[2:])
		case !filepath.IsAbs(path):
			if workspace == "" {
				return nil, errors.New("relative skills directories require workspace.root")
			}
			path = filepath.Join(workspace, path)
		}
		if err := add(path); err != nil {
			return nil, err
		}
	}
	if home != "" {
		if err := add(filepath.Join(home, ".agents", "skills")); err != nil {
			return nil, err
		}
	}
	return roots, nil
}
