package indexing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIgnorePatternsKeepExcludedContentsOutOfBackend(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, ".git/HEAD", "ref: refs/heads/main")
	writeFixture(t, root, ".gitignore", "**/samples/private.md\n**/a/a/b.md\nx/**/y/**/z.md\n"+
		"/root-only.md\nblocked/\n!blocked/keep.md\n*.txt\n!keep.txt\n\\!literal.md\nwith\\ space.md\n")
	writeFixture(t, root, "inner/.gitignore", "/local.md\n")
	for _, path := range []string{
		"samples/nested/samples/private.md", "prefix/a/a/b.md", "x/y/z.md", "x/one/y/two/y/z.md",
		"root-only.md", "blocked/keep.md", "drop.txt", "inner/local.md", "!literal.md", "with space.md",
	} {
		writeFixture(t, root, path, "excluded fixture marker")
	}
	for _, path := range []string{"inner/root-only.md", "inner/folder/local.md", "keep.txt", "inner/blocked.md"} {
		writeFixture(t, root, path, "included fixture marker")
	}
	backend := &memoryIndex{}
	index, err := New([]string{root}, backend)
	if err != nil {
		t.Fatal(err)
	}
	repo := approveAll(t, index, 1)[0]
	if result, err := index.Run(t.Context(), nil); err != nil || result.FilesIndexed != 4 {
		t.Fatalf("result=%+v, err=%v", result, err)
	}
	for _, file := range backend.files[repo.ID] {
		if string(file.Content) != "included fixture marker" {
			t.Fatalf("excluded content reached backend for %q", file.Path)
		}
	}
}

func TestPruningPreservesFileRestoredAfterDirectoryScan(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, ".git/HEAD", "ref: refs/heads/main")
	writeFixture(t, root, "a/marker.md", "marker")
	writeFixture(t, root, "a/retained.md", "retained content")
	writeFixture(t, root, "z-trigger.md", "original")
	backend := &memoryIndex{}
	index, err := New([]string{root}, backend)
	if err != nil {
		t.Fatal(err)
	}
	repo := approveAll(t, index, 1)[0]
	if _, err := index.Run(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "a", "retained.md")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, root, "z-trigger.md", "changed")
	visited := false
	restored := false
	if result, err := index.Run(t.Context(), func(p Progress) {
		if p.Path == "a/marker.md" && p.Unchanged != 0 {
			visited = true
		}
		if p.Path == "" && visited && !restored {
			restored = true
			writeFixture(t, root, "a/retained.md", "retained content")
		}
	}); err != nil || result.Removed != 0 {
		t.Fatalf("result=%+v, err=%v", result, err)
	}
	if !restored {
		t.Fatal("the fixture did not restore the file before pruning")
	}
	if _, ok := backend.files[repo.ID][sum([]byte("a/retained.md"))]; !ok {
		t.Fatal("restored file lost its indexed chunks")
	}
}

func TestPruneRechecksRecreatedDirectoriesAndCurrentRules(t *testing.T) {
	root := t.TempDir()
	handle, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	path := "recreated/work.md"
	if proof, err := revalidatePrune(t.Context(), handle, path); err != nil || len(proof) == 0 {
		t.Fatalf("missing directory was not recorded: %v", err)
	}
	writeFixture(t, root, path, "ordinary content")
	if proof, err := revalidatePrune(t.Context(), handle, path); err != nil || len(proof) != 0 {
		t.Fatalf("recreated directory was eligible for pruning: %v", err)
	}
	writeFixture(t, root, ".gitignore", "recreated/\n!recreated/work.md\n")
	if proof, err := revalidatePrune(t.Context(), handle, path); err != nil || len(proof) == 0 {
		t.Fatalf("excluded parent was not recorded: %v", err)
	}
	writeFixture(t, root, ".gitignore", "recreated/*.txt\n")
	if proof, err := revalidatePrune(t.Context(), handle, path); err != nil || len(proof) != 0 {
		t.Fatalf("previous ignore rules were reused: %v", err)
	}
}

func TestIncompleteScanDoesNotPrune(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, ".git/HEAD", "ref: refs/heads/main")
	writeFixture(t, root, "previous.md", "body")
	backend := &memoryIndex{}
	index, err := New([]string{root}, backend)
	if err != nil {
		t.Fatal(err)
	}
	repo := approveAll(t, index, 1)[0]
	if _, err := index.Run(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "previous.md")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, root, "unreadable/.gitignore", strings.Repeat("a", 32769))
	if result, err := index.Run(t.Context(), nil); !errors.Is(err, ErrPartial) || result.Removed != 0 {
		t.Fatalf("incomplete run pruned: %+v %v", result, err)
	}
	if _, ok := backend.files[repo.ID][sum([]byte("previous.md"))]; !ok {
		t.Fatal("incomplete scan pruned existing data")
	}
	if err := os.Remove(filepath.Join(root, "unreadable", ".gitignore")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, root, "new.md", "new file")
	backend.replaceErr = errors.New("injected write failure")
	if result, err := index.Run(t.Context(), nil); !errors.Is(err, ErrPartial) || result.Removed != 0 || result.Failures != 1 {
		t.Fatalf("failed run pruned: %+v %v", result, err)
	}
	if _, ok := backend.files[repo.ID][sum([]byte("previous.md"))]; !ok {
		t.Fatal("failed run pruned existing data")
	}
}

func TestCanceledPruneDoesNotAuthorizeDeletion(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if proof, err := revalidatePrune(ctx, root, "missing.md"); !errors.Is(err, context.Canceled) || len(proof) != 0 {
		t.Fatalf("canceled revalidation returned proof: %v, %v", proof, err)
	}
}
