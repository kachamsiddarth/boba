package sidecar

import "context"

const CandidateCeiling = 24

type RetrievalFilter struct {
	Path          *string `json:"path,omitempty"`
	Language      *string `json:"language,omitempty"`
	DocumentID    *string `json:"documentId,omitempty"`
	OmitDismissed bool    `json:"omitDismissed,omitempty"`
}

type PinPage struct {
	References []Candidate `json:"references"`
	More       bool        `json:"more"`
}

type RepositoryStat struct {
	RepositoryID string `json:"repositoryId"`
	Files        int    `json:"files"`
}

func (k *Knowledge) RepositoryStats(ctx context.Context, repositories []string) ([]RepositoryStat, error) {
	type request struct {
		Repositories []string `json:"repositories"`
	}
	type response struct {
		Repositories []RepositoryStat `json:"repositories"`
	}
	result, err := invoke[request, response](ctx, k, "index.repos", request{repositories})
	return result.Repositories, err
}

func (k *Knowledge) SetPreference(ctx context.Context, action string, candidate Candidate) error {
	type request struct {
		Action    string    `json:"action"`
		Candidate Candidate `json:"candidate"`
	}
	_, err := invoke[request, healthResult](ctx, k, "index.preference", request{action, candidate})
	return err
}

func (k *Knowledge) Pins(ctx context.Context, repositories []string, offset int) (PinPage, error) {
	type request struct {
		Repositories []string `json:"repositories"`
		Offset       int      `json:"offset"`
	}
	return invoke[request, PinPage](ctx, k, "index.pins", request{repositories, offset})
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
