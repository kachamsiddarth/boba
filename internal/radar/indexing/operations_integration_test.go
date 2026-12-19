package indexing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/radar/sidecar"
)

func TestFileIndexOperationLifecycle(t *testing.T) {
	if os.Getenv("BOBA_TEST_RADAR_NODE") != "1" {
		t.Skip("build radar-sidecar and set BOBA_TEST_RADAR_NODE=1")
	}
	for _, scenario := range []string{"slow", "cancel", "deadline", "restart", "unresponsive", "readiness_timeout", "provider_failure"} {
		t.Run(scenario, func(t *testing.T) {
			const rpcTimeout = time.Second
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			root := t.TempDir()
			writeFixture(t, root, ".git/HEAD", "ref: refs/heads/main\n")
			writeFixture(t, root, "baseline.md", "# Baseline\nAlready committed.\n")
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			var attempt atomic.Int32
			var inject atomic.Bool
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/tags":
					if scenario == "readiness_timeout" && inject.Load() {
						select {
						case <-r.Context().Done():
						case <-ctx.Done():
						}
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]any{
						"name": "nomic-embed-text:latest", "digest": strings.Repeat("a", 64),
						"details": map[string]string{"format": "gguf"},
					}}})
				case "/api/embed":
					var input struct{ Input []string }
					if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.Input) == 0 {
						http.Error(w, "invalid request", http.StatusBadRequest)
						return
					}
					if inject.Load() && attempt.Add(1) == 2 {
						started <- struct{}{}
						if scenario == "provider_failure" {
							http.Error(w, "synthetic provider failure", http.StatusServiceUnavailable)
							return
						}
						select {
						case <-release:
						case <-r.Context().Done():
							return
						case <-ctx.Done():
							return
						}
					}
					vectors := make([][768]float32, len(input.Input))
					for i := range vectors {
						vectors[i][0] = 1
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"model": "nomic-embed-text:latest", "embeddings": vectors})
				default:
					http.NotFound(w, r)
				}
			}))
			defer fake.Close()
			defer cancel()
			entry := filepath.Join("..", "..", "..", "radar-sidecar", "dist", "index.js")
			if scenario == "unresponsive" {
				absolute, err := filepath.Abs(entry)
				if err != nil {
					t.Fatal(err)
				}
				encoded, _ := json.Marshal(absolute)
				wrapper := `import { pathToFileURL } from "node:url";
const fetchWithSignal = globalThis.fetch;
globalThis.fetch = (url, { signal, ...options }) => fetchWithSignal(url, options);
await import(pathToFileURL(` + string(encoded) + `).href);
`
				// Simulate native inference that does not settle after abort.
				entry = filepath.Join(t.TempDir(), "index.js")
				if err := os.WriteFile(entry, []byte(wrapper), 0600); err != nil {
					t.Fatal(err)
				}
			}
			command, err := sidecar.Development("", entry)
			if err != nil {
				t.Fatal(err)
			}
			command, err = command.WithKnowledge(sidecar.KnowledgeConfig{
				Provider: sidecar.ProviderOllama, OllamaEndpoint: fake.URL, DataDir: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			start := func() (*sidecar.Manager, *sidecar.Knowledge, *Service) {
				t.Helper()
				manager, err := sidecar.New(sidecar.Config{Command: command, RequestTimeout: rpcTimeout,
					Restart: sidecar.RestartPolicy{MaxRestarts: 1, Backoff: time.Millisecond}})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
				knowledge, err := manager.Knowledge()
				if err != nil {
					t.Fatal(err)
				}
				index, err := New([]string{root}, knowledge)
				if err != nil {
					t.Fatal(err)
				}
				approveAll(t, index, 1)
				return manager, knowledge, index
			}
			manager, knowledge, index := start()
			if p, err := index.Run(ctx, nil); err != nil || p.FilesIndexed != 1 {
				t.Fatalf("baseline: %+v %v", p, err)
			}
			content := "# One\nFirst\n## Two\nSecond\n## Three\nThird\n"
			writeFixture(t, root, "pending.md", content)
			inject.Store(true)
			if scenario == "readiness_timeout" {
				p, err := index.Run(ctx, nil)
				if !errors.Is(err, context.DeadlineExceeded) || p.ErrorCode != "sidecar_request_timed_out" {
					t.Fatalf("readiness did not time out: %+v %v", p, err)
				}
				inject.Store(false)
				p, err = index.Run(ctx, nil)
				if err != nil || p.Unchanged != 1 || p.FilesIndexed != 1 {
					t.Fatalf("resume after readiness timeout: %+v %v", p, err)
				}
				return
			}
			runContext, abort := context.WithCancel(ctx)
			defer abort()
			if scenario == "deadline" {
				deadline, stop := context.WithTimeout(runContext, 4*time.Second)
				defer stop()
				runContext = deadline
			}
			type outcome struct {
				progress Progress
				err      error
			}
			completed := make(chan outcome, 1)
			inFlight := make(chan Progress, 8)
			go func() {
				p, err := index.Run(runContext, func(p Progress) {
					if p.FileChunksDone > 0 && p.FileChunksDone < p.FileChunksTotal {
						select {
						case inFlight <- p:
						default:
						}
					}
				})
				completed <- outcome{p, err}
			}()
			select {
			case <-started:
			case outcome := <-completed:
				t.Fatalf("never reached second batch: %+v", outcome)
			case <-ctx.Done():
				t.Fatal("second batch did not start")
			}
			if scenario != "provider_failure" {
				select {
				case p := <-inFlight:
					if p.Path != "pending.md" || p.FileChunksDone != 2 || p.FileChunksTotal != 3 {
						t.Fatalf("unexpected intermediate progress: %+v", p)
					}
				case <-ctx.Done():
					t.Fatal("no progress while awaiting inference")
				}
				if _, err := index.Run(ctx, nil); !errors.Is(err, ErrBusy) {
					t.Fatalf("overlapping refresh: %v", err)
				}
				// Even another caller using the same sidecar cannot start a file job.
				err = knowledge.ReplaceFile(ctx, index.Repositories()[0].ID, strings.Repeat("A", 26), sidecar.IndexFile{})
				var busy *sidecar.RemoteError
				if !errors.As(err, &busy) || busy.Code != -32002 {
					t.Fatalf("overlapping job: %v", err)
				}
			}
			interrupted := time.Now()
			switch scenario {
			case "slow":
				select {
				case result := <-completed:
					t.Fatalf("job ended before fake inference was released: %+v", result)
				case <-time.After(2 * rpcTimeout):
					close(release)
				}
			case "cancel", "unresponsive":
				abort()
			case "restart":
				if err := manager.Shutdown(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var result outcome
			select {
			case result = <-completed:
			case <-ctx.Done():
				t.Fatal("index operation did not stop")
			}
			t.Logf("first scan: %d indexed, %d failed, %v", result.progress.FilesIndexed, result.progress.Failures, result.err)
			inject.Store(false)
			wantUnchanged, wantIndexed := 1, 1
			switch scenario {
			case "slow":
				if result.err != nil || result.progress.FilesIndexed != 1 {
					t.Fatalf("slow file did not finish: %+v", result)
				}
				wantUnchanged, wantIndexed = 2, 0
			case "cancel", "deadline", "unresponsive":
				want := context.Canceled
				if scenario == "deadline" {
					want = context.DeadlineExceeded
				}
				if !errors.Is(result.err, want) || result.progress.FilesIndexed != 0 || result.progress.Failures != 0 {
					t.Fatalf("interrupted operation: %+v", result)
				}
				if scenario == "unresponsive" && time.Since(interrupted) < 4*time.Second {
					t.Fatal("non-cooperative provider did not exercise the drain deadline")
				}
			case "restart":
				if !errors.Is(result.err, ErrPartial) || result.progress.FilesIndexed != 0 {
					t.Fatalf("interrupted operation: %+v", result)
				}
				_, _, index = start()
			case "provider_failure":
				if !errors.Is(result.err, ErrPartial) || result.progress.FilesIndexed != 0 || result.progress.Failures != 1 ||
					!strings.Contains(result.progress.ErrorCode, "Ollama could not run the model") {
					t.Fatalf("provider failure: %+v", result)
				}
			}
			p, err := index.Run(ctx, nil)
			if err != nil || p.Unchanged != wantUnchanged || p.FilesIndexed != wantIndexed {
				t.Fatalf("resume: %+v %v", p, err)
			}
		})
	}
}
