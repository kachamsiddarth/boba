package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type MCP struct {
	Enabled        bool                 `yaml:"enabled,omitempty"`
	StartupTimeout string               `yaml:"startup_timeout,omitempty"`
	RequestTimeout string               `yaml:"request_timeout,omitempty"`
	Servers        map[string]MCPServer `yaml:"servers,omitempty"`
}

type MCPServer struct {
	Enabled          *bool             `yaml:"enabled,omitempty"`
	Transport        string            `yaml:"transport"`
	Command          string            `yaml:"command,omitempty"`
	Args             []string          `yaml:"args,omitempty"`
	WorkingDirectory string            `yaml:"working_directory,omitempty"`
	Env              map[string]string `yaml:"env,omitempty"`
	URL              string            `yaml:"url,omitempty"`
	BearerTokenEnv   string            `yaml:"bearer_token_env,omitempty"`
}

var mcpServerName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,23}$`)

func ValidMCPServerName(name string) bool { return mcpServerName.MatchString(name) }

func (s MCPServer) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

func (c MCP) Timeouts() (startup, request time.Duration, err error) {
	read := func(raw string, fallback time.Duration) (time.Duration, error) {
		if raw == "" {
			return fallback, nil
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Millisecond || d > 2*time.Minute {
			return 0, errors.New("MCP timeouts must be between 1ms and 2m")
		}
		return d, nil
	}
	startup, err = read(c.StartupTimeout, 10*time.Second)
	if err != nil {
		return
	}
	request, err = read(c.RequestTimeout, 30*time.Second)
	return
}

func (c MCP) Validate() error {
	if _, _, err := c.Timeouts(); err != nil {
		return err
	}
	if len(c.Servers) > 8 {
		return errors.New("mcp.servers supports at most eight servers")
	}
	for name, s := range c.Servers {
		if !ValidMCPServerName(name) {
			return errors.New("invalid MCP server identifier")
		}
		if err := s.validate(); err != nil {
			return fmt.Errorf("mcp server %s: %w", name, err)
		}
	}
	return nil
}

func (s MCPServer) validate() error {
	switch s.Transport {
	case "stdio":
		if strings.TrimSpace(s.Command) == "" || len(s.Command) > 512 || strings.ContainsAny(s.Command, "\x00\r\n") ||
			(!filepath.IsAbs(s.Command) && strings.ContainsAny(s.Command, "/\\:")) || s.URL != "" || s.BearerTokenEnv != "" {
			return errors.New("stdio requires an executable name or absolute path and cannot specify HTTP fields")
		}
		if len(s.Args) > 64 || len(s.Env) > 32 {
			return errors.New("too many STDIO arguments or environment references")
		}
		if s.WorkingDirectory != "" && (!filepath.IsAbs(s.WorkingDirectory) || strings.ContainsAny(s.WorkingDirectory, "\x00\r\n")) {
			return errors.New("working_directory must be absolute")
		}
		for _, arg := range s.Args {
			if len(arg) > 2048 || strings.ContainsRune(arg, 0) {
				return errors.New("invalid STDIO argument")
			}
		}
		seen := map[string]bool{"SYSTEMROOT": true, "WINDIR": true}
		for key, ref := range s.Env {
			canonical := strings.ToUpper(key)
			if !validEnvName(key) || !validEnvName(ref) || seen[canonical] {
				return errors.New("invalid, duplicate, or reserved STDIO environment reference")
			}
			seen[canonical] = true
		}
	case "streamable_http":
		if s.Command != "" || s.WorkingDirectory != "" || len(s.Args) != 0 || len(s.Env) != 0 {
			return errors.New("HTTP cannot specify STDIO fields")
		}
		u, err := url.Parse(s.URL)
		if err != nil || len(s.URL) > 2048 || u == nil || u.Hostname() == "" || u.User != nil ||
			u.Opaque != "" || u.ForceQuery || u.RawQuery != "" || strings.Contains(s.URL, "#") {
			return errors.New("invalid MCP HTTP endpoint")
		}
		if u.Scheme != "https" {
			ip, err := netip.ParseAddr(u.Hostname())
			if u.Scheme != "http" || err != nil || !ip.IsLoopback() || s.BearerTokenEnv != "" {
				return errors.New("MCP requires HTTPS, except unauthenticated numeric loopback")
			}
		}
		if s.BearerTokenEnv != "" && !validEnvName(s.BearerTokenEnv) {
			return errors.New("invalid MCP bearer token environment reference")
		}
	default:
		return errors.New("transport must be stdio or streamable_http")
	}
	return nil
}
