package main

import (
	"bytes"
	"encoding/json"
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

	"boba/internal/sessions"
)

func sessionCommand(t *testing.T, cfg string, lookup func(string) (string, bool), args ...string) (string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	root := newRootCommand(&out, &stderr, lookup)
	root.SetArgs(append([]string{"--config", cfg}, args...))
	err := root.Execute()
	return out.String(), err
}

func TestSessionManagementCLI(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := filepath.Join(t.TempDir(), "boba.yaml")
	db := filepath.Join(filepath.Dir(cfg), "sessions.db")
	if err := os.WriteFile(cfg, []byte("storage: {path: sessions.db}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".env", []byte("invalid file ignored by session commands"), 0600); err != nil {
		t.Fatal(err)
	}
	lookup := func(name string) (string, bool) {
		if name != "BOBA_LOG_LEVEL" {
			t.Errorf("management looked up %q", name)
		}
		return "", false
	}
	for _, tc := range []struct {
		args     []string
		contains string
		want     error
	}{
		{[]string{"sessions", "list"}, "No sessions.", nil},
		{[]string{"sessions", "new", "work"}, "Created session work", nil},
		{[]string{"sessions", "new", "work"}, "", sessions.ErrExists},
		{[]string{"sessions", "show", "work"}, "Session work (0 messages)", nil},
		{[]string{"sessions", "list"}, "work", nil},
		{[]string{"sessions", "delete", "work", "--yes"}, "Deleted session work", nil},
		{[]string{"sessions", "show", "work"}, "", sessions.ErrNotFound},
	} {
		if tc.args[1] == "delete" {
			if _, err := sessionCommand(t, cfg, lookup, "sessions", "delete", "work"); err == nil || !strings.Contains(err.Error(), "--yes") {
				t.Fatalf("unconfirmed deletion: %v", err)
			}
		}
		out, err := sessionCommand(t, cfg, lookup, tc.args...)
		if !errors.Is(err, tc.want) || !strings.Contains(out, tc.contains) {
			t.Fatalf("%v: stdout=%q error=%v", tc.args, out, err)
		}
		if tc.contains == "No sessions." {
			if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("list initialized storage: %v", err)
			}
		}
	}
}

func TestRunSessionCLI(t *testing.T) {
	t.Chdir(t.TempDir())
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		switch count := calls.Add(1); count {
		case 1, 2:
			if len(request.Messages) != 1 {
				t.Errorf("new run has %d messages", len(request.Messages))
			}
		case 3:
			if len(request.Messages) != 3 || request.Messages[0].Content != "remember this" || request.Messages[1].Content != "saved" ||
				request.Messages[2].Content != "continue" {
				t.Errorf("unexpected resumed request: %+v", request.Messages)
			}
		default:
			t.Error("unexpected provider request")
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"saved"}}]}`)
	}))
	defer server.Close()
	cfg := writeRunConfig(t, server.URL)
	db := filepath.Join(filepath.Dir(cfg), "sessions.db")
	file, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(file, "\nstorage: {path: sessions.db}\n"); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	lookup := func(name string) (string, bool) { return "test-key", name == "TEST_API_KEY" }
	for _, tc := range []struct {
		args     []string
		contains string
		want     error
	}{
		{[]string{"run", "--session", "missing", "x"}, "", sessions.ErrNotFound},
		{[]string{"run", "one-off"}, "saved", nil},
		{[]string{"sessions", "new", "work"}, "Created", nil},
		{[]string{"run", "--session", "work", "remember this"}, "saved", nil},
		{[]string{"run", "--session", "work", "continue"}, "saved", nil},
		{[]string{"sessions", "show", "work"}, "Session work (4 messages)", nil},
	} {
		out, err := sessionCommand(t, cfg, lookup, tc.args...)
		if !errors.Is(err, tc.want) || !strings.Contains(out, tc.contains) {
			t.Fatalf("%v: stdout=%q error=%v", tc.args, out, err)
		}
		if len(tc.args) == 2 && tc.args[0] == "run" {
			if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("plain run initialized storage: %v", err)
			}
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("provider called %d times", calls.Load())
	}
	contents, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(contents, []byte("test-key")) {
		t.Fatal("provider credential was saved to the session database")
	}
}
