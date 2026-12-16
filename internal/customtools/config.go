// Package customtools manages explicitly registered local MCP executables.
package customtools

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

var identifier = regexp.MustCompile(`^[a-z][a-z0-9_]{0,23}$`)
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ServerConfig contains references to environment variables, never their values.
type ServerConfig struct {
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Timeout string            `json:"timeout"`
	Env     map[string]string `json:"env,omitempty"`
}

func ValidName(name string) bool {
	return identifier.MatchString(name) && !strings.Contains(name, "__")
}

func (s ServerConfig) Validate() error {
	if !filepath.IsAbs(s.Command) {
		return errors.New("custom server command must be an absolute path")
	}
	path, err := filepath.EvalSymlinks(s.Command)
	if err != nil || filepath.Clean(path) != filepath.Clean(s.Command) {
		return errors.New("custom server command must be a canonical existing path")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(path), ".exe")) || (runtime.GOOS != "windows" && info.Mode()&0111 == 0) {
		return errors.New("custom server command must be an executable file")
	}
	d, err := time.ParseDuration(s.Timeout)
	if err != nil || d <= 0 || d > 2*time.Minute {
		return errors.New("custom server timeout must be between 1ns and 2m")
	}
	for key, value := range s.Env {
		if !envName.MatchString(key) || !envName.MatchString(value) {
			return errors.New("custom server environment must map names to environment variable names")
		}
	}
	return nil
}

// Store is the local user configuration for explicitly registered servers.
type Store struct{ Path string }

func DefaultStore() (Store, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return Store{}, errors.New("user configuration directory unavailable")
	}
	return Store{filepath.Join(dir, "boba", "custom-tools.json")}, nil
}

func (s Store) Load() (map[string]ServerConfig, error) {
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]ServerConfig{}, nil
	}
	if err != nil || len(data) > 1<<20 {
		return nil, errors.New("could not read custom tool registry")
	}
	var entries map[string]ServerConfig
	if json.Unmarshal(data, &entries) != nil || entries == nil {
		return nil, errors.New("invalid custom tool registry")
	}
	for name := range entries {
		if !ValidName(name) {
			return nil, errors.New("invalid custom server name")
		}
	}
	return entries, nil
}

// Update serializes local changes within the process and replaces the file atomically.
func (s Store) Update(name string, entry *ServerConfig) error {
	if !ValidName(name) {
		return errors.New("server name must match [a-z][a-z0-9_]{0,23} without double underscores")
	}
	if entry != nil {
		if err := entry.Validate(); err != nil {
			return err
		}
	}
	unlock, err := lockStore(s.Path)
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := s.Load()
	if err != nil {
		return err
	}
	_, exists := entries[name]
	if entry == nil {
		if !exists {
			return errors.New("custom server not registered")
		}
		delete(entries, name)
	} else {
		if exists {
			return errors.New("custom server already registered; remove it first")
		}
		entries[name] = *entry
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil || len(data) > 1<<20 {
		return errors.New("could not encode custom tool registry")
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0700); err != nil {
		return errors.New("could not create custom tool directory")
	}
	f, err := os.CreateTemp(filepath.Dir(s.Path), ".custom-tools-*")
	if err != nil {
		return errors.New("could not write custom tool registry")
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.New("could not save custom tool registry")
	}
	if err := os.Rename(f.Name(), s.Path); err != nil {
		return errors.New("could not replace custom tool registry")
	}
	return nil
}

func Names(entries map[string]ServerConfig) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func NameError(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid custom server name")
	}
	return nil
}
