package sidecar

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWindowsKnowledgeProviders(t *testing.T) {
	for _, tc := range []struct {
		provider, assets string
		enabled          bool
	}{
		{ProviderOllama, "", os.Getenv("BOBA_TEST_RADAR_OLLAMA") == "1"},
		{ProviderTransformers, os.Getenv("BOBA_RADAR_MODEL_DIR"), os.Getenv("BOBA_RADAR_MODEL_DIR") != ""},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			if !tc.enabled {
				t.Skip("enable a local Ollama model or provide the pinned ONNX directory")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			command, err := Development("", filepath.Join("..", "..", "..", "radar-sidecar", "dist", "index.js"))
			if err != nil {
				t.Fatal(err)
			}
			command, err = command.WithKnowledge(KnowledgeConfig{Provider: tc.provider, DataDir: t.TempDir(), ModelDir: tc.assets})
			if err != nil {
				t.Fatal(err)
			}
			start := func() (*Manager, *Knowledge) {
				manager, err := New(Config{Command: command, RequestTimeout: 55 * time.Second})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
				knowledge, err := manager.Knowledge()
				if err != nil {
					t.Fatal(err)
				}
				if err := manager.Health(ctx); err != nil {
					t.Fatal(err)
				}
				return manager, knowledge
			}
			manager, knowledge := start()
			caps, err := knowledge.Capabilities(ctx)
			if err != nil || caps.Active != tc.provider || caps.Dimensions != 768 {
				t.Fatalf("capabilities %v %v", caps, err)
			}
			if err := knowledge.StorageHealth(ctx); err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			active, err := knowledge.EmbeddingHealth(ctx)
			if err != nil || active.Dimensions != 768 || len(active.ID) != 64 {
				t.Fatalf("embedding health: %v", err)
			}
			t.Logf("Windows provider verified, revision %s, health plus initial inference %s", active.Revision, time.Since(began).Round(time.Millisecond))
			const collection = "synthetic"
			if initial, err := knowledge.EnsureCollection(ctx, collection); err != nil || initial.ID != active.ID {
				t.Fatalf("ensure: %v", err)
			}
			texts := []string{"A red bicycle with two wheels and a chain.", "A whale swimming in the deep ocean."}
			if vectors, err := knowledge.EmbedDocuments(ctx, texts); err != nil || len(vectors.Vectors) != 2 {
				t.Fatalf("batch: %v", err)
			}
			for i, item := range []string{"bicycle", "whale"} {
				info, err := knowledge.PutChunk(ctx, collection, Chunk{ChunkMetadata: ChunkMetadata{ID: item, DocumentID: item, Label: item}, Content: texts[i]})
				if err != nil || len(info.ContentHash) != 64 || info.ProfileID != active.ID {
					t.Fatalf("put: %v", err)
				}
			}
			if err := manager.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
			_, knowledge = start()
			if info, err := knowledge.GetChunk(ctx, collection, "bicycle"); err != nil || info.ID != "bicycle" {
				t.Fatalf("reopen: %v", err)
			}
			if _, err := knowledge.EmbedQuery(ctx, "red bike chain and wheels"); err != nil {
				t.Fatal(err)
			}
			if results, err := knowledge.Search(ctx, collection, "red bicycle chain and wheels", 2, Filter{}); err != nil || len(results) != 2 || results[0].Chunk.ID != "bicycle" {
				t.Fatalf("search: %v, %v", results, err)
			}
			whale := "whale"
			if results, err := knowledge.Search(ctx, collection, "red bicycle", 2, Filter{Label: &whale}); err != nil || len(results) != 1 || results[0].Chunk.ID != "whale" {
				t.Fatalf("filter: %v, %v", results, err)
			}
			if deleted, err := knowledge.DeleteDocument(ctx, collection, "bicycle"); err != nil || deleted != 1 {
				t.Fatalf("delete: %d, %v", deleted, err)
			}
			_, err = knowledge.GetChunk(ctx, collection, "bicycle")
			var remote *RemoteError
			if !errors.As(err, &remote) || remote.Code != -32107 {
				t.Fatalf("deleted chunk still available: %v", err)
			}
		})
	}
}
