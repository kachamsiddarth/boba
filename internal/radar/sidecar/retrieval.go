package sidecar

import "context"

const CandidateCeiling = 24

type RetrievalFilter struct {
	Path       *string `json:"path,omitempty"`
	Language   *string `json:"language,omitempty"`
	DocumentID *string `json:"documentId,omitempty"`
}

type CandidateKey struct {
	RepositoryID string `json:"repositoryId"`
	ChunkID      string `json:"chunkId"`
	Fingerprint  string `json:"fingerprint"`
}

type Candidate struct {
	CandidateKey
	Path      string  `json:"path"`
	Language  string  `json:"language"`
	StartLine int     `json:"startLine"`
	EndLine   int     `json:"endLine"`
	Score     float64 `json:"score"`
}

type RankedCandidates struct {
	Candidates              []Candidate `json:"candidates"`
	CandidateCeilingReached bool        `json:"candidateCeilingReached"`
}

type CandidateBody struct {
	Content     string `json:"content"`
	ContentHash string `json:"contentHash"`
}

func (k *Knowledge) Rank(ctx context.Context, repositories []string, query string, filters RetrievalFilter) (RankedCandidates, error) {
	type request struct {
		Repositories []string        `json:"repositories"`
		Query        string          `json:"query"`
		Filters      RetrievalFilter `json:"filters"`
	}
	return invoke[request, RankedCandidates](ctx, k, "index.rank", request{repositories, query, filters})
}

func (k *Knowledge) CandidateBodies(ctx context.Context, keys []CandidateKey) ([]*CandidateBody, error) {
	type request struct {
		Keys []CandidateKey `json:"keys"`
	}
	type response struct {
		Bodies []*CandidateBody `json:"bodies"`
	}
	result, err := invoke[request, response](ctx, k, "index.bodies", request{keys})
	return result.Bodies, err
}
