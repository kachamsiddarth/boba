package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Storage selects a local SQLite database.
type Storage struct {
	Path string `yaml:"path"`
}

func (s Storage) resolveRelative(configPath string) (Storage, error) {
	if s.Path == "" {
		return s, nil
	}
	if err := validateStoragePath(s.Path); err != nil {
		return Storage{}, err
	}
	if !filepath.IsAbs(s.Path) {
		if filepath.VolumeName(s.Path) != "" || strings.HasPrefix(s.Path, "\\") || strings.HasPrefix(s.Path, "/") {
			return Storage{}, errors.New("storage.path must be absolute or relative to the YAML file")
		}
		path, err := filepath.Abs(filepath.Join(filepath.Dir(configPath), s.Path))
		if err != nil {
			return Storage{}, errors.New("could not resolve storage.path")
		}
		s.Path = path
	}
	return s, nil
}

func validateStoragePath(path string) error {
	if !strings.HasSuffix(strings.ToLower(path), ".db") ||
		!filepath.IsLocal(filepath.Base(path)) ||
		strings.HasPrefix(filepath.VolumeName(path), `\\`) ||
		strings.ContainsAny(strings.TrimPrefix(path, filepath.VolumeName(path)), ":\x00") {
		return errors.New("storage.path must name a local .db file")
	}
	return nil
}

// Resolve returns an absolute database path outside the configured workspace.
// It resolves existing parent components before testing containment.
func (s Storage) Resolve(workspace Workspace) (string, error) {
	resolved, err := s.resolveRelative("")
	if err != nil {
		return "", err
	}
	path := resolved.Path
	if path == "" {
		userDir, err := os.UserConfigDir()
		if err != nil || !filepath.IsAbs(userDir) {
			return "", errors.New("could not locate user storage; set storage.path")
		}
		path = filepath.Join(userDir, "boba", "state", "sessions.db")
	}
	if err := validateStoragePath(path); err != nil {
		return "", err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", errors.New("could not resolve storage.path")
	}
	parent, err := resolveStorageParent(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	path = filepath.Join(parent, filepath.Base(path))
	if err := validateStoragePath(path); err != nil {
		return "", err
	}
	if workspace.Root != "" {
		root, err := workspace.ResolveRoot()
		if err != nil {
			return "", err
		}
		rel, err := filepath.Rel(root, path)
		if err == nil && filepath.IsLocal(rel) {
			return "", errors.New("storage.path must be outside the configured workspace")
		}
	}
	return path, nil
}

func resolveStorageParent(path string) (string, error) {
	var missing []string
	for {
		info, err := os.Lstat(path)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(path)
			if err == nil && info.Mode()&os.ModeSymlink != 0 {
				info, err = os.Stat(resolved)
			}
			if err != nil || !info.IsDir() {
				return "", errors.New("storage.path parent must be an accessible directory")
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved, nil
		}
		parent := filepath.Dir(path)
		if !errors.Is(err, os.ErrNotExist) || parent == path {
			return "", errors.New("could not resolve storage.path parent")
		}
		missing = append(missing, filepath.Base(path))
		path = parent
	}
}
