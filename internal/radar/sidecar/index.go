package sidecar

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"time"
)

const (
	indexPollInterval = 150 * time.Millisecond
	indexIdleTimeout  = 60 * time.Second
	indexStopGrace    = 5 * time.Second
)

var ErrIndexStalled = errors.New("Radar file indexing stopped making progress")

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
	_, err := invokeIndex[scanRequest, profileResult](ctx, k, "index.ensure", scanRequest{collectionRequest{repository}, generation})
	return err
}

type inventoryRequest struct {
	collectionRequest
	After string `json:"after"`
}

func (k *Knowledge) Inventory(ctx context.Context, repository, after string) ([]IndexRecord, error) {
	result, err := invokeIndex[inventoryRequest, struct {
		Files []IndexRecord `json:"files"`
	}](ctx, k, "index.inventory", inventoryRequest{collectionRequest{repository}, after})
	return result.Files, err
}

// A short scan RPC can still be waiting on model readiness or SQLite. Losing
// its response leaves that child's serial knowledge slot in an unknown state.
func invokeIndex[In, Out any](ctx context.Context, k *Knowledge, method string, params In) (Out, error) {
	return invokeKnowledge[In, Out](ctx, k, method, params, true)
}

type replaceRequest struct {
	scanRequest
	IndexFile
	Operation string `json:"operation"`
}

type changedChunks struct {
	Chunks int `json:"chunks"`
}

func (k *Knowledge) ReplaceFile(ctx context.Context, repository, generation string, file IndexFile) error {
	return k.ReplaceFileWithProgress(ctx, repository, generation, file, nil)
}

type indexOperation struct {
	Operation string `json:"operation"`
}

type indexStatus struct {
	State string `json:"state"`
	Done  int    `json:"done"`
	Total int    `json:"total"`
	Code  int    `json:"code"`
}

// ReplaceFileWithProgress waits for a single file job on its original child.
// A restart is handled by a later scan using the durable file inventory.
func (k *Knowledge) ReplaceFileWithProgress(ctx context.Context, repository, generation string, file IndexFile, report func(done, total int)) error {
	if file.Boundaries == nil {
		file.Boundaries = []int{}
	}
	operation := indexOperation{rand.Text()}
	start, err := json.Marshal(replaceRequest{scanRequest{collectionRequest{repository}, generation}, file, operation.Operation})
	if err != nil || len(start) > maxFrame-256 {
		return &RemoteError{Code: -32602}
	}
	child, err := k.manager.ready(ctx)
	if err != nil {
		return err
	}
	control, _ := json.Marshal(operation)
	// Keep the normal RPC budget. A stuck child must also respond promptly to controls.
	requestTimeout := min(k.manager.cfg.RequestTimeout, indexStopGrace)
	call := func(parent context.Context, method string, body json.RawMessage) (indexStatus, error) {
		rpc, cancel := context.WithTimeout(parent, requestTimeout)
		defer cancel()
		var status indexStatus
		err := child.call(rpc, method, body, &status)
		return status, err
	}
	status, err := call(ctx, "index.start", start)
	if err != nil {
		var remote *RemoteError
		if errors.As(err, &remote) && (remote.Code == -32002 || remote.Code == -32602) {
			return err // The request was rejected before a job was created.
		}
	}
	drained := false
	defer func() {
		if drained {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), indexStopGrace)
		defer cancel()
		stopped, stopErr := call(cleanup, "index.cancel", control)
		for stopErr == nil && stopped.State == "running" && waitIndexPoll(cleanup) == nil {
			stopped, stopErr = call(cleanup, "index.status", control)
		}
		switch stopped.State {
		case "missing", "complete", "failed", "canceled":
			if stopErr == nil {
				return
			}
		}
		select {
		case <-child.done:
			// Shutdown or a transport failure already ended this child.
		default:
			// A native inference call may not return after cancellation.
			child.fail(ErrExited, true)
		}
	}()
	idleUntil := time.Now().Add(indexIdleTimeout)
	lastDone, lastTotal := -1, -1
	for err == nil {
		if status.Total < 0 || status.Total > 64 || status.Done < 0 || status.Done > status.Total ||
			status.Done < lastDone || (lastTotal > 0 && status.Total != lastTotal) {
			return ErrProtocol
		}
		if status.Done != lastDone || status.Total != lastTotal {
			lastDone, lastTotal = status.Done, status.Total
			idleUntil = time.Now().Add(indexIdleTimeout)
			if report != nil {
				report(lastDone, lastTotal)
			}
		}
		switch status.State {
		case "complete":
			drained = true
			if status.Done != status.Total {
				return ErrProtocol
			}
			return nil
		case "failed":
			drained = true
			return &RemoteError{Code: status.Code}
		case "canceled":
			drained = true
			return context.Canceled
		case "running":
		default:
			return ErrProtocol
		}
		if time.Now().After(idleUntil) {
			return ErrIndexStalled
		}
		if err = waitIndexPoll(ctx); err == nil {
			status, err = call(ctx, "index.status", control)
		}
	}
	return err
}

func waitIndexPoll(ctx context.Context) error {
	timer := time.NewTimer(indexPollInterval)
	defer timer.Stop()
	return wait(ctx, timer.C)
}

type removeFileRequest struct {
	scanRequest
	DocumentID   string             `json:"documentId"`
	Expected     string             `json:"expected"`
	Root         string             `json:"root"`
	Observations []PruneObservation `json:"observations"`
}

func (k *Knowledge) RemoveFile(ctx context.Context, repository, generation, root string, file IndexedFile, observations []PruneObservation) error {
	_, err := invokeIndex[removeFileRequest, changedChunks](ctx, k, "index.remove",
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
