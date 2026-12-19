package indexing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"boba/internal/radar/sidecar"
)

type searchBackend struct {
	memoryIndex
	ranked       sidecar.RankedCandidates
	bodies       map[string]*sidecar.CandidateBody
	repositories []string
}

func (b *searchBackend) Rank(_ context.Context, repositories []string, _ string, _ sidecar.RetrievalFilter) (sidecar.RankedCandidates, error) {
	b.repositories = repositories
	return b.ranked, nil
}

func (b *searchBackend) CandidateBodies(_ context.Context, keys []sidecar.CandidateKey) ([]*sidecar.CandidateBody, error) {
	out := make([]*sidecar.CandidateBody, len(keys))
	for i, key := range keys {
		out[i] = b.bodies[key.ChunkID]
	}
	return out, nil
}

func searchFixture(t *testing.T) (*Service, *searchBackend, []Repository) {
	t.Helper()
	root := t.TempDir()
	for _, repo := range []string{"one", "two"} {
		writeFixture(t, root, repo+"/.git/HEAD", "ref: refs/heads/main")
	}
	backend := &searchBackend{bodies: make(map[string]*sidecar.CandidateBody)}
	service, err := New([]string{root}, backend)
	if err != nil {
		t.Fatal(err)
	}
	return service, backend, approveAll(t, service, 2)
}

func (b *searchBackend) candidate(repo Repository, path, source, body string, line int, score float64) {
	id := sum([]byte(fmt.Sprintf("%s:%s:%d", repo.ID, path, line)))
	b.ranked.Candidates = append(b.ranked.Candidates, sidecar.Candidate{
		CandidateKey: sidecar.CandidateKey{RepositoryID: repo.ID, ChunkID: id, Fingerprint: sum([]byte(source))},
		Path:         path, Language: language(path), StartLine: line, EndLine: line, Score: score,
	})
	b.bodies[id] = &sidecar.CandidateBody{Content: body, ContentHash: sum([]byte(body))}
}

func TestSearchOverfetchesStaleCandidatesAtCeiling(t *testing.T) {
	service, b, repos := searchFixture(t)
	first, second := repos[0], repos[1]
	for i := 0; i < sidecar.CandidateCeiling-2; i++ {
		path := fmt.Sprintf("stale-%02d.go", i)
		b.candidate(first, path, "original\n", "original\n", 1, 0.99-float64(i)/100)
		switch i % 3 {
		case 0: // Deleted.
		case 1:
			writeFixture(t, first.Path, path, "modified\n")
		case 2:
			writeFixture(t, first.Path, path, "original\n")
		}
	}
	writeFixture(t, first.Path, ".gitignore", "stale-02.go\nstale-05.go\nstale-08.go\nstale-11.go\nstale-14.go\nstale-17.go\nstale-20.go\n")
	for i, repo := range repos {
		source := fmt.Sprintf("package repo%d\n", i)
		writeFixture(t, repo.Path, "current.go", source)
		b.candidate(repo, "current.go", source, source, 1, 0.60-float64(i)/10)
	}
	result, err := service.Search(t.Context(), SearchRequest{Query: "find source", Limit: 2})
	if err != nil || len(result.Matches) != 2 || result.StaleOmitted != 22 ||
		!result.CandidateCeilingReached || result.CandidatesExamined != sidecar.CandidateCeiling ||
		len(b.repositories) != 2 {
		t.Fatalf("search result %+v, %v", result, err)
	}
	for i, repo := range []Repository{first, second} {
		m := result.Matches[i]
		if m.RepositoryID != repo.ID || m.Path != "current.go" || m.Language != "go" ||
			m.StartLine != 1 || m.EndLine != 1 || m.Score != 0.60-float64(i)/10 ||
			m.Fingerprint != sum([]byte(m.Content)) || !digestString(m.ChunkID) {
			t.Fatalf("invalid provenance: %+v", m)
		}
	}
}

func TestSearchBudgetDiversityAndConservativeDuplicates(t *testing.T) {
	source := "return a + b\nreturn a - b\nreturn a * b\n"
	service, b, repos := searchFixture(t)
	repo := repos[0]
	writeFixture(t, repo.Path, "math.go", source)
	for i, line := range strings.SplitAfter(strings.TrimSuffix(source, "\n"), "\n") {
		if i == 0 {
			line = strings.TrimSuffix(line, "\n")
		}
		b.candidate(repo, "math.go", source, line, i+1, 0.9-float64(i)/10)
	}
	other := "return a / b\n"
	writeFixture(t, repo.Path, "other.go", other)
	b.candidate(repo, "other.go", other, other, 1, 0.60)
	duplicated := "return a + b\n"
	writeFixture(t, repo.Path, "duplicate.go", duplicated)
	b.candidate(repo, "duplicate.go", duplicated, duplicated, 1, 0.50)
	writeFixture(t, repo.Path, "exact.go", duplicated)
	b.candidate(repo, "exact.go", duplicated, strings.TrimSuffix(duplicated, "\n"), 1, 0.49)
	result, err := service.Search(t.Context(), SearchRequest{Query: "arithmetic", Limit: 3})
	if err != nil || len(result.Matches) != 3 || result.Matches[1].Content != "return a - b\n" ||
		result.Matches[2].Path != "other.go" {
		t.Fatalf("diversity %+v %v", result, err)
	}
	result, err = service.Search(t.Context(), SearchRequest{Query: "arithmetic", Limit: 8})
	if err != nil || len(result.Matches) != 4 || result.DuplicateOmitted != 2 {
		t.Fatalf("deduplication %+v %v", result, err)
	}

	b.ranked.Candidates = nil
	large := strings.Repeat("é", 20) + "\n"
	writeFixture(t, repo.Path, "big.md", large)
	writeFixture(t, repo.Path, "small.md", "é\n")
	b.candidate(repo, "big.md", large, large, 1, 0.9)
	b.candidate(repo, "small.md", "é\n", "é\n", 1, 0.8)
	result, err = service.Search(t.Context(), SearchRequest{Query: "unicode", ByteBudget: 3})
	if err != nil || result.BudgetOmitted != 1 || result.BytesUsed != 3 ||
		len(result.Matches) != 1 || result.Matches[0].Content != "é\n" {
		t.Fatalf("budget %+v %v", result, err)
	}
}

func TestSearchRejectsUnsafePathsAndInvalidFilters(t *testing.T) {
	service, b, repos := searchFixture(t)
	for _, path := range []string{"", "../other.md", "a/../other.md", "/absolute.md", `C:\absolute.md`} {
		_, err := service.Search(t.Context(), SearchRequest{Query: "test", Filter: sidecar.RetrievalFilter{Path: &path}})
		if !errors.Is(err, ErrSearchInput) {
			t.Fatalf("filter %q: %v", path, err)
		}
	}
	if _, err := service.Search(t.Context(), SearchRequest{Query: "test", RepositoryIDs: []string{strings.Repeat("a", 64)}}); !errors.Is(err, ErrUnreviewed) {
		t.Fatalf("unregistered repository: %v", err)
	}
	b.candidate(repos[0], "../outside.md", "content", "content", 1, 0.8)
	if _, err := service.Search(t.Context(), SearchRequest{Query: "test"}); !errors.Is(err, sidecar.ErrProtocol) {
		t.Fatalf("unsafe result: %v", err)
	}
	b.ranked.Candidates = nil
	if result, err := service.Search(t.Context(), SearchRequest{Query: "test"}); err != nil || len(result.Matches) != 0 {
		t.Fatalf("empty index: %+v %v", result, err)
	}
}

func TestSearchRejectsSymlinkEscapes(t *testing.T) {
	service, b, repos := searchFixture(t)
	external := t.TempDir()
	writeFixture(t, external, "outside.md", "content\n")
	if err := os.Symlink(external, filepath.Join(repos[0].Path, "linked")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	b.candidate(repos[0], "linked/outside.md", "content\n", "content\n", 1, 0.9)
	result, err := service.Search(t.Context(), SearchRequest{Query: "escape"})
	if err != nil || len(result.Matches) != 0 || result.StaleOmitted != 1 {
		t.Fatalf("symlink result: %+v %v", result, err)
	}
}
