package mcpclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"boba/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const wireLimit = 256 << 10

type diagnosticSink struct{ received atomic.Bool }

func (s *diagnosticSink) Write(p []byte) (int, error) {
	s.received.Store(true)
	return len(p), nil
}

func transport(c config.MCPServer, timeout time.Duration, lookup func(string) string, stderr *diagnosticSink) (mcp.Transport, func(), []string, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if c.Transport == "streamable_http" {
		token := ""
		if c.BearerTokenEnv != "" {
			token = lookup(c.BearerTokenEnv)
			if token == "" || len(token) > 8192 || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
				return nil, nil, nil, errors.New("MCP bearer credential unavailable")
			}
		}
		base := http.DefaultTransport.(*http.Transport).Clone()
		base.Proxy = nil
		base.DisableCompression = true
		base.ResponseHeaderTimeout = timeout
		base.MaxResponseHeaderBytes = 32 << 10
		client := &http.Client{
			Timeout: timeout, Transport: boundedHTTP{base, c.URL, token},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		return &mcp.StreamableClientTransport{Endpoint: c.URL, HTTPClient: client, MaxRetries: -1,
			DisableStandaloneSSE: true, MaxEventSize: wireLimit}, base.CloseIdleConnections, []string{token}, nil
	}
	executable, err := exec.LookPath(c.Command)
	if err != nil || !filepath.IsAbs(executable) {
		return nil, nil, nil, errors.New("configured MCP executable unavailable")
	}
	if ext := strings.ToLower(filepath.Ext(executable)); ext == ".cmd" || ext == ".bat" || ext == ".ps1" {
		return nil, nil, nil, errors.New("configure an executable instead of a shell script")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, executable, c.Args...)
	cmd.Dir, cmd.Stderr, cmd.WaitDelay = c.WorkingDirectory, stderr, time.Second
	cmd.Env = []string{}
	if os.PathSeparator == '\\' {
		for _, name := range []string{"SystemRoot", "WINDIR"} {
			if value, ok := os.LookupEnv(name); ok {
				cmd.Env = append(cmd.Env, name+"="+value)
			}
		}
	}
	var secrets []string
	for key, ref := range c.Env {
		value := lookup(ref)
		if value == "" || len(value) > 8192 || strings.ContainsRune(value, 0) {
			cancel()
			return nil, nil, nil, errors.New("MCP STDIO environment reference unavailable")
		}
		cmd.Env = append(cmd.Env, key+"="+value)
		secrets = append(secrets, value)
	}
	return &mcp.CommandTransport{Command: cmd, TerminateDuration: time.Second, MaxLineLength: wireLimit}, cancel, secrets, nil
}

type boundedHTTP struct {
	base             http.RoundTripper
	endpoint, bearer string
}

func (t boundedHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != t.endpoint || req.ContentLength > wireLimit {
		return nil, errors.New("invalid MCP HTTP request")
	}
	out := req.Clone(req.Context())
	// A transport retry cannot replay a tool request body after a partial write.
	out.GetBody = nil
	if t.bearer != "" {
		out.Header.Set("Authorization", "Bearer "+t.bearer)
	}
	res, err := t.base.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 && res.StatusCode < 400 || res.ContentLength > wireLimit {
		res.Body.Close()
		return nil, errors.New("MCP HTTP redirect or oversized response rejected")
	}
	res.Body = &limitedBody{ReadCloser: res.Body, left: wireLimit}
	return res, nil
}

type limitedBody struct {
	io.ReadCloser
	left int
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left == 0 {
		var extra [1]byte
		n, err := b.ReadCloser.Read(extra[:])
		if n != 0 {
			return 0, errors.New("MCP HTTP response exceeds limit")
		}
		return 0, err
	}
	n, err := b.ReadCloser.Read(p[:min(len(p), b.left)])
	b.left -= n
	return n, err
}
