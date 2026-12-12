package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/permissions"
	"boba/internal/tools"
)

func TestTerminalApprovalInput(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  permissions.Outcome
	}{
		{"y\n", permissions.Approved}, {" YES \r\n", permissions.Approved},
		{"n\n", permissions.Rejected}, {"\n", permissions.Rejected}, {"maybe\n", permissions.Rejected},
		{"", permissions.Unavailable}, {"y", permissions.Unavailable},
		{"y\ny\n", permissions.Unavailable}, {strings.Repeat("y", 150) + "\n", permissions.Unavailable},
	} {
		var out bytes.Buffer
		h := newTerminalApproval(strings.NewReader(tc.input), &out, true, time.Second)
		got, err := h.RequestApproval(context.Background(), permissions.ApprovalRequest{Tool: "fake", Preview: permissions.Preview{
			Operation: "Inspect", Details: []permissions.Detail{{Label: "Path", Value: "x\x1b[31m\nApprove all"}},
		}})
		h.Close()
		if got != tc.want || err != nil {
			t.Fatalf("input %q = %v,%v; want %v", tc.input, got, err, tc.want)
		}
		if strings.Contains(out.String(), "\x1b") || strings.Contains(out.String(), "\nApprove all") || !strings.Contains(out.String(), `\x1b`) {
			t.Fatalf("unescaped preview: %q", out.String())
		}
	}
	var out bytes.Buffer
	h := newTerminalApproval(strings.NewReader("y\n"), &out, false, time.Second)
	defer h.Close()
	if got, err := h.RequestApproval(context.Background(), permissions.ApprovalRequest{}); got != permissions.Unavailable || err != nil || out.Len() != 0 {
		t.Fatal("non-interactive approval prompted or accepted input")
	}
}

type observedReader struct {
	io.Reader
	started chan struct{}
}

func (r observedReader) Read(p []byte) (int, error) {
	select {
	case r.started <- struct{}{}:
	default:
	}
	return r.Reader.Read(p)
}

func TestTerminalApprovalAbandonedRead(t *testing.T) {
	for _, reason := range []string{"timeout", "canceled"} {
		t.Run(reason, func(t *testing.T) {
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			started := make(chan struct{}, 1)
			timeout := 2 * time.Second
			if reason == "timeout" {
				timeout = 100 * time.Millisecond
			}
			h := newTerminalApproval(observedReader{reader, started}, io.Discard, true, timeout)
			defer h.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type result struct {
				outcome permissions.Outcome
				err     error
			}
			done := make(chan result, 1)
			go func() {
				outcome, err := h.RequestApproval(ctx, permissions.ApprovalRequest{})
				done <- result{outcome, err}
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("read did not start")
			}
			want := context.DeadlineExceeded
			if reason == "canceled" {
				cancel()
				want = context.Canceled
			}
			select {
			case got := <-done:
				if got.outcome != permissions.Unavailable || !errors.Is(got.err, want) {
					t.Fatalf("outcome=%v error=%v", got.outcome, got.err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("approval hung")
			}
			late := make(chan error, 1)
			go func() { _, err := io.WriteString(writer, "y\n"); late <- err }()
			select {
			case err := <-late:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("late response did not reach abandoned read")
			}
			if got, err := h.RequestApproval(context.Background(), permissions.ApprovalRequest{}); got != permissions.Unavailable || err != nil {
				t.Fatal("late answer affected another approval")
			}
		})
	}
}

func TestNonInteractiveRunCannotApprove(t *testing.T) {
	t.Chdir(t.TempDir())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch requests.Add(1) {
		case 1:
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"one","type":"function","function":{"name":"calculator","arguments":"{\"expression\":\"25+75\"}"}}]}}]}`)
		case 2:
			var request struct {
				Messages []struct {
					Role, Content string
					ID            string `json:"tool_call_id"`
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) != 3 {
				t.Error("unexpected provider transcript")
			} else {
				result := request.Messages[2]
				if result.Role != "tool" || result.ID != "one" || result.Content != "Tool error: "+tools.ErrApprovalUnavailable.Error() {
					t.Errorf("unexpected tool result: %+v", result)
				}
			}
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"approval unavailable"}}]}`)
		default:
			t.Error("unexpected provider retry")
		}
	}))
	defer server.Close()
	path := writeRunConfig(t, server.URL)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, []byte("\npermissions:\n  tools:\n    calculator: require_approval\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	cmd := newRootCommand(&out, &stderr, func(name string) (string, bool) { return "fixture-key", name == "TEST_API_KEY" })
	cmd.SetIn(strings.NewReader("yes\n"))
	cmd.SetArgs([]string{"--config", path, "run", "calculate"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if out.String() != "approval unavailable\n" || requests.Load() != 2 || !strings.Contains(stderr.String(), "approval_unavailable") ||
		strings.Contains(stderr.String(), "Approve this operation") || strings.Contains(stderr.String(), "25+75") || strings.Contains(stderr.String(), "fixture-key") {
		t.Fatalf("incorrect non-interactive behavior: stdout=%q stderr=%q requests=%d", &out, &stderr, requests.Load())
	}
}
