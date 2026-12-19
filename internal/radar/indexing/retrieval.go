package indexing

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"boba/internal/radar/sidecar"
)

const (
	maxResults      = 12
	maxContextBytes = 8192
)

var ErrSearchInput = errors.New("invalid Radar search query, filter, or limit")

type SearchRequest struct {
	Query             string
	RepositoryIDs     []string
	Filter            sidecar.RetrievalFilter
	Limit, ByteBudget int // Zero uses the default.
}

type Match struct {
	sidecar.Candidate
	Content string
}

type SearchResult struct {
	Matches                                                                      []Match
	BytesUsed, CandidatesExamined, StaleOmitted, BudgetOmitted, DuplicateOmitted int
	CandidateCeilingReached                                                      bool
}

type retrievalBackend interface {
	Rank(context.Context, []string, string, sidecar.RetrievalFilter) (sidecar.RankedCandidates, error)
	CandidateBodies(context.Context, []sidecar.CandidateKey) ([]*sidecar.CandidateBody, error)
}

func digestString(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) == 64 && err == nil && s == strings.ToLower(s)
}

func (r *SearchRequest) validate() error {
	if r.Limit == 0 {
		r.Limit = 8
	}
	if r.ByteBudget == 0 {
		r.ByteBudget = 3072
	}
	f := r.Filter
	if !utf8.ValidString(r.Query) || strings.TrimSpace(r.Query) == "" || len(r.Query) > 3000 ||
		strings.ContainsRune(r.Query, 0) || r.Limit < 1 || r.Limit > maxResults ||
		r.ByteBudget < 1 || r.ByteBudget > maxContextBytes || len(r.RepositoryIDs) > maxRepositories ||
		(f.Path != nil && (!portablePath(*f.Path) || strings.Count(*f.Path, "/") > maxDepth)) ||
		(f.DocumentID != nil && !digestString(*f.DocumentID)) ||
		(f.Language != nil && *f.Language != "go" && *f.Language != "markdown" && *f.Language != "text") {
		return ErrSearchInput
	}
	return nil
}

func (s *Service) searchRepositories(ids []string) (map[string]checkout, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repositories := make(map[string]checkout)
	if len(ids) == 0 {
		for id, repo := range s.registered {
			repositories[id] = repo
		}
		return repositories, nil
	}
	for _, id := range ids {
		if _, repeated := repositories[id]; repeated || !digestString(id) {
			return nil, ErrSearchInput
		}
		repo, exists := s.registered[id]
		if !exists {
			return nil, ErrUnreviewed
		}
		repositories[id] = repo
	}
	return repositories, nil
}

// Search is an explicit local operation. It returns only indexed snippets
// whose stored fingerprint and current checkout policy still agree.
func (s *Service) Search(ctx context.Context, request SearchRequest) (SearchResult, error) {
	result := SearchResult{Matches: []Match{}}
	if err := request.validate(); err != nil {
		return result, err
	}
	repos, err := s.searchRepositories(request.RepositoryIDs)
	if err != nil || len(repos) == 0 {
		return result, err
	}
	backend, ok := s.backend.(retrievalBackend)
	if !ok {
		return result, sidecar.ErrKnowledgeDisabled
	}
	ids := make([]string, 0, len(repos))
	for id := range repos {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	ranked, err := backend.Rank(ctx, ids, request.Query, request.Filter)
	if err != nil {
		return result, err
	}
	if len(ranked.Candidates) > sidecar.CandidateCeiling {
		return result, sidecar.ErrProtocol
	}
	result.CandidatesExamined = len(ranked.Candidates)
	result.CandidateCeilingReached = ranked.CandidateCeilingReached || len(ranked.Candidates) == sidecar.CandidateCeiling
	for _, c := range ranked.Candidates {
		_, registered := repos[c.RepositoryID]
		if !registered || !portablePath(c.Path) || strings.Count(c.Path, "/") > maxDepth ||
			!digestString(c.ChunkID) || !digestString(c.Fingerprint) || c.StartLine < 1 || c.EndLine < c.StartLine ||
			math.IsNaN(c.Score) || c.Score < -1 || c.Score > 1 || language(c.Path) != c.Language ||
			(request.Filter.Path != nil && *request.Filter.Path != c.Path) ||
			(request.Filter.Language != nil && *request.Filter.Language != c.Language) ||
			(request.Filter.DocumentID != nil && *request.Filter.DocumentID != sum([]byte(c.Path))) {
			return SearchResult{}, sidecar.ErrProtocol
		}
	}
	bodies := make([]*sidecar.CandidateBody, 0, len(ranked.Candidates))
	for batch := 0; batch < len(ranked.Candidates); batch += 6 {
		candidates := ranked.Candidates[batch:min(batch+6, len(ranked.Candidates))]
		keys := make([]sidecar.CandidateKey, len(candidates))
		for i, c := range candidates {
			keys[i] = c.CandidateKey
		}
		page, err := backend.CandidateBodies(ctx, keys)
		if err != nil {
			return SearchResult{}, err
		}
		if len(page) != len(keys) {
			return SearchResult{}, sidecar.ErrProtocol
		}
		bodies = append(bodies, page...)
	}
	// Finish talking to the sidecar before taking filesystem observations.
	type fileKey struct{ repo, path, fingerprint string }
	current := make(map[fileKey][]string)
	fresh := make([]Match, 0, len(ranked.Candidates))
	for i, c := range ranked.Candidates {
		if err := ctx.Err(); err != nil {
			return SearchResult{}, err
		}
		body := bodies[i]
		if body == nil {
			result.StaleOmitted++
			continue
		}
		if len(body.Content) == 0 || len(body.Content) > 448 || !utf8.ValidString(body.Content) ||
			sum([]byte(body.Content)) != body.ContentHash {
			return SearchResult{}, sidecar.ErrProtocol
		}
		key := fileKey{c.RepositoryID, c.Path, c.Fingerprint}
		lines, exists := current[key]
		if !exists {
			lines = liveLines(ctx, repos[c.RepositoryID], c)
			current[key] = lines
		}
		if !matchesSource(lines, c, body.Content) {
			result.StaleOmitted++
			continue
		}
		fresh = append(fresh, Match{c, body.Content})
	}
	if err := ctx.Err(); err != nil {
		return SearchResult{}, err
	}
	result.selectMatches(fresh, request)
	return result, nil
}

func matchesSource(lines []string, candidate sidecar.Candidate, content string) bool {
	if candidate.EndLine > len(lines) {
		return false
	}
	source := strings.Join(lines[candidate.StartLine-1:candidate.EndLine], "\n")
	if candidate.EndLine < len(lines) {
		source += "\n"
	}
	return strings.Contains(source, content)
}

func liveLines(ctx context.Context, repo checkout, c sidecar.Candidate) []string {
	lines, _ := currentSourceLines(ctx, repo, c)
	return lines
}

func currentSourceLines(ctx context.Context, repo checkout, c sidecar.Candidate) ([]string, string) {
	root, err := repo.root.Open()
	if err != nil {
		return nil, "repository unavailable"
	}
	defer root.Close()
	if ok, err := gitMarker(root, "."); err != nil || !ok {
		return nil, "repository identity unavailable"
	}
	checked, err := inspectIndexedPath(ctx, root, c.Path)
	switch {
	case err != nil:
		return nil, "source could not be safely verified"
	case checked.missing:
		return nil, "source file is missing"
	case checked.data == nil:
		return nil, "source excluded by current file policy or unsafe to read"
	case sum(checked.data) != c.Fingerprint:
		return nil, "source fingerprint changed"
	}
	return strings.Split(strings.ReplaceAll(string(checked.data), "\r\n", "\n"), "\n"), ""
}

func (result *SearchResult) selectMatches(fresh []Match, request SearchRequest) {
	type fileKey struct{ repo, path string }
	byFile := make(map[fileKey]int)
	exact := make(map[string]bool)
	near := make(map[string]bool)
	var selected, deferred []int
	take := func(i int, diversify bool) {
		match := fresh[i]
		key := fileKey{match.RepositoryID, match.Path}
		hash := sum([]byte(match.Content))
		// Only ignore blank lines at chunk boundaries. Indentation, literals,
		// operators, and every nonempty line keep their original bytes.
		normalized := match.Language + "\x00" + strings.Trim(match.Content, "\n")
		if exact[hash] || near[normalized] {
			result.DuplicateOmitted++
			return
		}
		if diversify && byFile[key] >= 2 {
			deferred = append(deferred, i)
			return
		}
		if len(match.Content) > request.ByteBudget-result.BytesUsed {
			result.BudgetOmitted++
			return
		}
		byFile[key]++
		exact[hash], near[normalized] = true, true
		result.BytesUsed += len(match.Content)
		selected = append(selected, i)
	}
	for i := range fresh {
		if len(selected) == request.Limit {
			break
		}
		take(i, true)
	}
	for _, i := range deferred {
		if len(selected) == request.Limit {
			break
		}
		take(i, false)
	}
	sort.Ints(selected)
	for _, i := range selected {
		result.Matches = append(result.Matches, fresh[i])
	}
}
