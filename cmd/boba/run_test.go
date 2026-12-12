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
	"testing"

	"boba/internal/llm"
)

func writeRunConfig(t *testing.T, base string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boba.yaml")
	data := fmt.Sprintf("logging:\n  level: debug\nllm:\n  provider: openai-compatible\n  base_url: %s\n  model: test-model\n  api_key_env: TEST_API_KEY\n  timeout: 2s\n", base)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunCommand(t *testing.T) {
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
			cmd := newRootCommand(&out, &stderr, func(name string) string {
				if name == "TEST_API_KEY" {
					return "credential-sentinel"
				}
				return ""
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
	path := writeRunConfig(t, "https://example.invalid/v1")
	for _, command := range []string{"run", "version"} {
		var out, stderr bytes.Buffer
		cmd := newRootCommand(&out, &stderr, func(name string) string {
			if name == "TEST_API_KEY" && command == "version" {
				t.Fatal("version read API key")
			}
			return ""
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"answer"}}]}`)
	}))
	defer server.Close()
	path := writeRunConfig(t, server.URL)
	want := errors.New("output unavailable")
	for _, canceled := range []bool{false, true} {
		var stderr bytes.Buffer
		cmd := newRootCommand(failingWriter{want}, &stderr, func(string) string { return "test-key" })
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
