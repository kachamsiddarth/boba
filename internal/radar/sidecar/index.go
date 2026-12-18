package sidecar

import "context"

type IndexedFile struct {
	DocumentID  string `json:"documentId"`
	Fingerprint string `json:"fingerprint"`
}

type IndexRecord struct {
	IndexedFile
	Path string `json:"path"`
}

// PruneObservation contains filesystem metadata only. A nil stamp records absence.
type PruneObservation struct {
	Path  string      `json:"path"`
	Stamp *PruneStamp `json:"stamp"`
}

type PruneStamp struct {
	Mode           string `json:"mode"`
	ModifiedMillis int64  `json:"modifiedMillis"`
	Size           int64  `json:"size"`
}

// IndexFile carries a bounded snapshot. Content is encoded as base64 by JSON.
// The sidecar makes all chunk writes and the fingerprint commit atomic.
type IndexFile struct {
	IndexedFile
	Expected   string `json:"expected"`
	Path       string `json:"path"`
	Language   string `json:"language"`
	Content    []byte `json:"content"`
	Boundaries []int  `json:"boundaries"`
}

type IndexedSpan struct {
	SourcePath   string `json:"sourcePath"`
	Language     string `json:"language"`
	RepositoryID string `json:"repositoryId"`
	StartLine    int    `json:"startLine"`
	EndLine      int    `json:"endLine"`
}

type scanRequest struct {
	collectionRequest
	Generation string `json:"generation"`
}

func (k *Knowledge) EnsureIndex(ctx context.Context, repository, generation string) error {
	_, err := invoke[scanRequest, profileResult](ctx, k, "index.ensure", scanRequest{collectionRequest{repository}, generation})
	return err
}

type inventoryRequest struct {
	collectionRequest
	After string `json:"after"`
}

func (k *Knowledge) Inventory(ctx context.Context, repository, after string) ([]IndexRecord, error) {
	result, err := invoke[inventoryRequest, struct {
		Files []IndexRecord `json:"files"`
	}](ctx, k, "index.inventory", inventoryRequest{collectionRequest{repository}, after})
	return result.Files, err
}

type replaceRequest struct {
	scanRequest
	IndexFile
}

type changedChunks struct {
	Chunks int `json:"chunks"`
}

func (k *Knowledge) ReplaceFile(ctx context.Context, repository, generation string, file IndexFile) error {
	if file.Boundaries == nil {
		file.Boundaries = []int{}
	}
	_, err := invoke[replaceRequest, changedChunks](ctx, k, "index.replace", replaceRequest{scanRequest{collectionRequest{repository}, generation}, file})
	return err
}

type removeFileRequest struct {
	scanRequest
	DocumentID   string             `json:"documentId"`
	Expected     string             `json:"expected"`
	Root         string             `json:"root"`
	Observations []PruneObservation `json:"observations"`
}

func (k *Knowledge) RemoveFile(ctx context.Context, repository, generation, root string, file IndexedFile, observations []PruneObservation) error {
	_, err := invoke[removeFileRequest, changedChunks](ctx, k, "index.remove",
		removeFileRequest{scanRequest{collectionRequest{repository}, generation}, file.DocumentID, file.Fingerprint, root, observations})
	return err
}

func (k *Knowledge) IndexSpans(ctx context.Context, repository, document string) ([]IndexedSpan, error) {
	result, err := invoke[deleteRequest, struct {
		RepositoryID string `json:"repositoryId"`
		SourcePath   string `json:"sourcePath"`
		Language     string `json:"language"`
		Spans        []struct {
			StartLine int `json:"startLine"`
			EndLine   int `json:"endLine"`
		} `json:"spans"`
	}](ctx, k, "index.spans", deleteRequest{collectionRequest{repository}, document})
	if err != nil {
		return nil, err
	}
	spans := make([]IndexedSpan, len(result.Spans))
	for i, span := range result.Spans {
		spans[i] = IndexedSpan{result.SourcePath, result.Language, result.RepositoryID, span.StartLine, span.EndLine}
	}
	return spans, nil
}
