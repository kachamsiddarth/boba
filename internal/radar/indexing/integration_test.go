package indexing

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boba/internal/radar/sidecar"
)

func TestIndexWithLocalProviders(t *testing.T) {
	for _, tc := range []struct {
		provider, assets string
		enabled          bool
	}{
		{sidecar.ProviderOllama, "", os.Getenv("BOBA_TEST_RADAR_OLLAMA") == "1"},
		{sidecar.ProviderTransformers, os.Getenv("BOBA_RADAR_MODEL_DIR"), os.Getenv("BOBA_RADAR_MODEL_DIR") != ""},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			if !tc.enabled {
				t.Skip("enable local Ollama or provide the verified local ONNX directory")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			root := t.TempDir()
			writeFixture(t, root, ".git/HEAD", "ref: refs/heads/main\n")
			writeFixture(t, root, "src/demo.go", "package demo\n\nfunc Bicycle() {}\n\nfunc Chain() {}\n")
			const ocean = "# Ocean\nA whale swims in the sea.\n\n## Depth\nWhales dive.\n"
			path, lang := "docs/ocean.md", "markdown"
			writeFixture(t, root, "docs/ocean.md", ocean)
			command, err := sidecar.Development("", filepath.Join("..", "..", "..", "radar-sidecar", "dist", "index.js"))
			if err != nil {
				t.Fatal(err)
			}
			command, err = command.WithKnowledge(sidecar.KnowledgeConfig{Provider: tc.provider, ModelDir: tc.assets, DataDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			start := func() (*sidecar.Manager, *sidecar.Knowledge, *Service, Repository) {
				manager, err := sidecar.New(sidecar.Config{Command: command, RequestTimeout: 55 * time.Second})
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
				repo := approveAll(t, index, 1)[0]
				return manager, knowledge, index, repo
			}
			manager, knowledge, index, repo := start()
			initial := time.Now()
			if progress, err := index.Run(ctx, nil); err != nil || progress.FilesIndexed != 2 {
				t.Fatalf("initial index %+v %v", progress, err)
			}
			t.Logf("two-file cold index: %v", time.Since(initial).Round(time.Millisecond))
			fileID := sum([]byte("src/demo.go"))
			spans, err := knowledge.IndexSpans(ctx, repo.ID, fileID)
			if err != nil || len(spans) != 3 || spans[1].StartLine != 3 || spans[2].StartLine != 5 ||
				spans[1].SourcePath != "src/demo.go" || spans[1].Language != "go" || spans[1].RepositoryID != repo.ID {
				t.Fatalf("Go provenance %+v %v", spans, err)
			}
			request := SearchRequest{Query: "a whale swims in the ocean", RepositoryIDs: []string{repo.ID},
				Filter: sidecar.RetrievalFilter{Path: &path, Language: &lang}, Limit: 2}
			before, err := index.Search(ctx, request)
			if err != nil || len(before.Matches) != 2 {
				t.Fatalf("search before pin: %+v %v", before, err)
			}
			pin := before.Matches[0].Candidate
			if err := index.SetPreference(ctx, "pin", pin); err != nil {
				t.Fatal(err)
			}
			if err := manager.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
			_, knowledge, index, repo = start()
			pins, err := index.Pins(ctx, 0)
			if err != nil || len(pins.References) != 1 || pins.References[0] != pin {
				t.Fatalf("persisted pin: %+v %v", pins, err)
			}
			if inspected, err := index.Inspect(ctx, pin); err != nil || inspected.Content != before.Matches[0].Content {
				t.Fatalf("inspect after restart: %+v %v", inspected, err)
			}
			writeFixture(t, root, ".gitignore", "docs/ocean.md\n")
			if _, err := index.Inspect(ctx, pin); !errors.Is(err, ErrStaleResult) || !strings.Contains(err.Error(), "excluded") {
				t.Fatalf("newly ignored pin was eligible: %v", err)
			}
			if err := os.Remove(filepath.Join(root, ".gitignore")); err != nil {
				t.Fatal(err)
			}
			if err := index.SetPreference(ctx, "dismiss", pin); err != nil {
				t.Fatal(err)
			}
			if page, err := index.Pins(ctx, 0); err != nil || len(page.References) != 0 {
				t.Fatalf("dismissed pin was listed: %+v %v", page, err)
			}
			if err := index.SetPreference(ctx, "pin", pin); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(root, "docs", "ocean.md")); err != nil || string(data) != ocean {
				t.Fatalf("Radar preferences changed the repository source: %v", err)
			}
			matches, err := index.Search(ctx, request)
			if err != nil || len(matches.Matches) != 2 || matches.Matches[0].RepositoryID != repo.ID ||
				matches.Matches[0].Path != path || matches.Matches[0].Fingerprint != sum([]byte(ocean)) {
				t.Fatalf("retrieval after restart: %+v %v", matches, err)
			}
			incremental := time.Now()
			if progress, err := index.Run(ctx, nil); err != nil || progress.Unchanged != 2 || progress.FilesIndexed != 0 {
				t.Fatalf("restart index %+v %v", progress, err)
			}
			t.Logf("two-file warm unchanged scan: %v", time.Since(incremental).Round(time.Millisecond))
			if matches, err := knowledge.Search(ctx, repo.ID, "a whale swims in the ocean", 1, sidecar.Filter{}); err != nil || len(matches) != 1 ||
				matches[0].Chunk.SourcePath != "docs/ocean.md" {
				t.Fatalf("persistent vector search %v %v", matches, err)
			}
			writeFixture(t, root, path, "# Replaced content\n")
			if _, err := index.Inspect(ctx, pin); !errors.Is(err, ErrStaleResult) {
				t.Fatalf("expected stale pin, got %v", err)
			}
			if err := index.SetPreference(ctx, "unpin", pin); err != nil {
				t.Fatal(err)
			}
			if page, err := index.Pins(ctx, 0); err != nil || len(page.References) != 0 {
				t.Fatalf("removed pin was listed: %+v %v", page, err)
			}
			if stale, err := index.Search(ctx, request); err != nil || stale.StaleOmitted != 2 || len(stale.Matches) != 0 {
				t.Fatalf("modified source was treated as current: %+v %v", stale, err)
			}
			if err := os.Remove(filepath.Join(root, "docs", "ocean.md")); err != nil {
				t.Fatal(err)
			}
			if _, err := index.Inspect(ctx, pin); !errors.Is(err, ErrStaleResult) || !strings.Contains(err.Error(), "missing") {
				t.Fatalf("expected unavailable pin for deleted source, got %v", err)
			}
			handle, err := os.OpenRoot(root)
			if err != nil {
				t.Fatal(err)
			}
			proof, err := revalidatePrune(ctx, handle, "docs/ocean.md")
			handle.Close()
			if err != nil || len(proof) == 0 {
				t.Fatalf("prune proof: %v", err)
			}
			writeFixture(t, root, "docs/ocean.md", ocean)
			generation := rand.Text()
			if err := knowledge.EnsureIndex(ctx, repo.ID, generation); err != nil {
				t.Fatal(err)
			}
			record := sidecar.IndexedFile{DocumentID: sum([]byte("docs/ocean.md")), Fingerprint: sum([]byte(ocean))}
			var conflict *sidecar.RemoteError
			if err := knowledge.RemoveFile(ctx, repo.ID, generation, repo.Path, record, proof); !errors.As(err, &conflict) || conflict.Code != -32113 {
				t.Fatalf("stale proof was not rejected: %v", err)
			}
			if spans, err := knowledge.IndexSpans(ctx, repo.ID, record.DocumentID); err != nil || len(spans) != 2 {
				t.Fatalf("stale proof affected stored chunks: %v %v", spans, err)
			}
			if err := os.Remove(filepath.Join(root, "docs", "ocean.md")); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, root, "src/demo.go", "package demo\nfunc Bike() {}\n")
			if progress, err := index.Run(ctx, nil); err != nil || progress.Removed != 1 || progress.FilesIndexed != 1 {
				t.Fatalf("incremental index %+v %v", progress, err)
			}
			spans, err = knowledge.IndexSpans(ctx, repo.ID, fileID)
			if err != nil || len(spans) != 2 || spans[1].StartLine != 2 {
				t.Fatalf("stale spans remained %+v %v", spans, err)
			}
		})
	}
}
