package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"boba/internal/llm"
)

func writeRunConfig(t *testing.T, base string) string {
	return writeRunProviderConfig(t, base, "openai-compatible", "TEST_API_KEY")
}

func writeRunProviderConfig(t *testing.T, base, provider, keyEnv string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boba.yaml")
	data := fmt.Sprintf("logging:\n  level: debug\nllm:\n  provider: %s\n  base_url: %s\n  model: test-model\n  api_key_env: %s\n  timeout: 2s\n", provider, base, keyEnv)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunCommand(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, status := range []int{200, 401} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				if status == 200 {
					io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"An interface defines methods."}}]}`)
				} else {
					io.WriteString(w, "credential-sentinel")
				}
			}))
			defer server.Close()
			var out, stderr bytes.Buffer
			cmd := newRootCommand(&out, &stderr, func(name string) (string, bool) {
				if name == "TEST_API_KEY" {
					return "credential-sentinel", true
				}
				return "", false
			})
			cmd.SetArgs([]string{"--config", writeRunConfig(t, server.URL), "run", "prompt-sentinel"})
			err := cmd.Execute()
			if status == 200 {
				if err != nil || out.String() != "An interface defines methods.\n" {
					t.Fatalf("stdout=%q error=%v", &out, err)
				}
			} else if !errors.Is(err, llm.ErrAuthentication) || out.Len() != 0 {
				t.Fatalf("stdout=%q error=%v", &out, err)
			}
			text := stderr.String()
			if err != nil {
				text += err.Error()
			}
			if strings.Contains(text, "credential-sentinel") || strings.Contains(text, "prompt-sentinel") || strings.Contains(text, "Authorization") {
				t.Fatal("sensitive data leaked")
			}
		})
	}
}

func TestRunMissingKeyAndVersionWithoutKey(t *testing.T) {
	t.Chdir(t.TempDir())
	path := writeRunConfig(t, "https://example.invalid/v1")
	for _, command := range []string{"run", "version"} {
		var out, stderr bytes.Buffer
		cmd := newRootCommand(&out, &stderr, func(name string) (string, bool) {
			if name == "TEST_API_KEY" && command == "version" {
				t.Fatal("version read API key")
			}
			return "", false
		})
		args := []string{"--config", path, command}
		if command == "run" {
			args = append(args, "hello")
		}
		cmd.SetArgs(args)
		err := cmd.Execute()
		if command == "version" {
			if err != nil || out.String() != "boba dev\n" {
				t.Fatalf("error = %v", err)
			}
		} else if !errors.Is(err, llm.ErrAuthentication) || !strings.Contains(err.Error(), "TEST_API_KEY") {
			t.Fatalf("error = %v", err)
		}
	}
}

func TestRunOutputFailureAndCanceledContext(t *testing.T) {
	t.Chdir(t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"answer"}}]}`)
	}))
	defer server.Close()
	path := writeRunConfig(t, server.URL)
	want := errors.New("output unavailable")
	for _, canceled := range []bool{false, true} {
		var stderr bytes.Buffer
		cmd := newRootCommand(failingWriter{want}, &stderr, func(string) (string, bool) { return "test-key", true })
		cmd.SetArgs([]string{"--config", path, "--log-level", "info", "run", "hello"})
		ctx, cancel := context.WithCancel(context.Background())
		if canceled {
			cancel()
		}
		err := cmd.ExecuteContext(ctx)
		cancel()
		if canceled {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v", err)
			}
		} else if !errors.Is(err, want) {
			t.Fatalf("error = %v", err)
		}
	}
}

func TestRunDotEnvCredential(t *testing.T) {
	for _, tt := range []struct {
		name             string
		provider, keyEnv string
		process          string
		present          bool
		want             string
	}{
		{"file fallback", "openai-compatible", "TEST_API_KEY", "", false, "dotenv-secret"},
		{"process wins", "openai-compatible", "TEST_API_KEY", "process-secret", true, "process-secret"},
		{"empty process wins", "openai-compatible", "TEST_API_KEY", "", true, ""},
		{"OpenRouter file fallback", "openrouter", "OPENROUTER_API_KEY", "", false, "dotenv-secret"},
		{"OpenRouter process wins", "openrouter", "OPENROUTER_API_KEY", "process-secret", true, "process-secret"},
		{"OpenRouter empty process wins", "openrouter", "OPENROUTER_API_KEY", "", true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			data := fmt.Sprintf("%s='stale-secret'\n%s=\"dotenv-secret\"\n", tt.keyEnv, tt.keyEnv)
			if err := os.WriteFile(".env", []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(tt.keyEnv, tt.process)
			if !tt.present {
				if err := os.Unsetenv(tt.keyEnv); err != nil {
					t.Fatal(err)
				}
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				if req.Header.Get("Authorization") != "Bearer "+tt.want || tt.want == "" {
					t.Error("unexpected provider authorization")
				}
				io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"answer"}}]}`)
			}))
			defer server.Close()
			var out, stderr bytes.Buffer
			cmd := newRootCommand(&out, &stderr, os.LookupEnv)
			// Keep YAML outside cwd to verify that dotenv is resolved from cwd.
			cmd.SetArgs([]string{"--config", writeRunProviderConfig(t, server.URL, tt.provider, tt.keyEnv), "run", "example"})
			err := cmd.Execute()
			if tt.want == "" {
				if !errors.Is(err, llm.ErrAuthentication) || calls.Load() != 0 || out.Len() != 0 {
					t.Fatalf("empty override: error=%v calls=%d", err, calls.Load())
				}
			} else if err != nil || calls.Load() != 1 || out.String() != "answer\n" || !strings.Contains(stderr.String(), "DEBUG") {
				t.Fatalf("run failed or debug logging inactive: error=%v calls=%d", err, calls.Load())
			}
			diagnostics := out.String() + stderr.String() + fmt.Sprint(err)
			for _, secret := range []string{"stale-secret", "dotenv-secret", "process-secret"} {
				if strings.Contains(diagnostics, secret) {
					t.Fatal("credential was exposed in command output")
				}
			}
			if value, ok := os.LookupEnv(tt.keyEnv); value != tt.process || ok != tt.present {
				t.Fatal("process environment changed")
			}
		})
	}
}

func TestMalformedDotEnvOnlyAffectsRun(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile(".env", []byte("# comment\nTEST_API_KEY=\"private-marker"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"--help"}, {"run", "--help"}, {"version"}, {"run", "example"}} {
		var out, stderr bytes.Buffer
		cmd := newRootCommand(&out, &stderr, nil)
		cmd.SetArgs(append([]string{}, args...))
		err := cmd.Execute()
		executesRun := len(args) == 2 && args[1] == "example"
		if executesRun {
			if err == nil || !strings.Contains(err.Error(), ".env line 2:") {
				t.Fatalf("run error = %v", err)
			}
		} else if err != nil {
			t.Fatalf("%v should bypass .env: %v", args, err)
		}
		if strings.Contains(out.String()+stderr.String()+fmt.Sprint(err), "private-marker") {
			t.Fatal("dotenv contents leaked")
		}
	}
}
