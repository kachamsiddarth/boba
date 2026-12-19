package sidecar

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var knowledgeMethods = [...]string{"knowledge.capabilities", "embedding.profile", "embedding.health", "embedding.documents", "embedding.query",
	"storage.health", "storage.ensure", "storage.put", "storage.get", "storage.search", "storage.deleteDocument",
	"index.ensure", "index.inventory", "index.remove", "index.spans", "index.rank", "index.bodies",
	"index.preference", "index.pins", "index.repos", "index.start", "index.status", "index.cancel"}

var (
	ErrKnowledgeDisabled = errors.New("Radar knowledge engine has not been configured")
	ErrKnowledgeConfig   = errors.New("invalid Radar knowledge configuration")
)

var knowledgeErrors = map[int]string{
	-32002: "Radar knowledge engine busy",
	-32100: "Radar knowledge engine unavailable",
	-32101: "local Ollama unavailable",
	-32102: "Ollama model missing; run ollama pull nomic-embed-text explicitly",
	-32103: "invalid embedding provider response",
	-32104: "local model assets unavailable or failed integrity or loading checks",
	-32105: "embedding profile mismatch; use another collection or reindex",
	-32106: "Radar storage unavailable or corrupt",
	-32107: "collection or chunk not found",
	-32108: "chunk ID already exists",
	-32109: "Radar storage capacity reached",
	-32110: "embedding request deadline exceeded",
	-32111: "embedding input exceeds provider limits",
	-32112: "Ollama could not run the model; check the local Ollama server and runner installation",
	-32113: "indexed file changed in another session; rescan before writing",
}

const (
	ProviderOllama       = "ollama"
	ProviderTransformers = "transformers"
	CodeProfileMismatch  = -32105
)

// KnowledgeConfig is trusted launch configuration. The RPC API never accepts
// database paths or model directories.
type KnowledgeConfig struct {
	Provider       string `json:"provider"`
	DataDir        string `json:"dataDir"`
	ModelDir       string `json:"modelDir"`
	OllamaEndpoint string `json:"ollamaEndpoint"`
}

func (c Command) WithKnowledge(cfg KnowledgeConfig) (Command, error) {
	if c.executable == "" || c.knowledge {
		return Command{}, ErrStartup
	}
	if cfg.Provider != ProviderOllama && cfg.Provider != ProviderTransformers {
		return Command{}, errors.New("invalid Radar embedding provider")
	}
	if cfg.DataDir == "" {
		userDir, err := os.UserConfigDir()
		if err != nil {
			return Command{}, errors.New("Radar user data directory unavailable")
		}
		cfg.DataDir = filepath.Join(userDir, "boba", "radar")
	}
	if !filepath.IsAbs(cfg.DataDir) || filepath.Clean(cfg.DataDir) != cfg.DataDir || filepath.Dir(cfg.DataDir) == cfg.DataDir ||
		strings.HasPrefix(cfg.DataDir, `\\`) {
		return Command{}, errors.New("Radar data directory must be an absolute local directory")
	}
	if cfg.Provider == ProviderTransformers {
		if !filepath.IsAbs(cfg.ModelDir) || filepath.Clean(cfg.ModelDir) != cfg.ModelDir {
			return Command{}, errors.New("Radar model directory must be an absolute path")
		}
		if cfg.OllamaEndpoint != "" {
			return Command{}, errors.New("Ollama endpoint requires the Ollama provider")
		}
	} else if cfg.ModelDir != "" {
		return Command{}, errors.New("model directory requires the Transformers provider")
	}
	body, err := json.Marshal(cfg)
	if err != nil || len(body) > 8192 {
		return Command{}, ErrStartup
	}
	c.args = append(slices.Clone(c.args), "--knowledge", string(body))
	c.knowledge = true
	return c, nil
}

type Knowledge struct{ manager *Manager }

// Knowledge exposes typed embedding and storage operations for an opted-in child.
func (m *Manager) Knowledge() (*Knowledge, error) {
	if !m.cfg.Command.knowledge {
		return nil, ErrKnowledgeDisabled
	}
	return &Knowledge{m}, nil
}

type Capabilities struct {
	Providers  []string `json:"providers"`
	Active     string   `json:"active"`
	Dimensions int      `json:"dimensions"`
	MaxBatch   int      `json:"maxBatch"`
}

type Profile struct {
	ID             string `json:"id"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	Revision       string `json:"revision"`
	Dimensions     int    `json:"dimensions"`
	Normalization  string `json:"normalization"`
	DocumentPrefix string `json:"documentPrefix"`
	QueryPrefix    string `json:"queryPrefix"`
	ChunkerVersion int    `json:"chunkerVersion"`
	SchemaVersion  int    `json:"schemaVersion"`
}

type Embeddings struct {
	Profile Profile `json:"profile"`
	// Vectors are base64 little-endian Float32, one vector per input.
	Vectors []string `json:"vectors"`
}

type ChunkMetadata struct {
	ID           string `json:"id"`
	DocumentID   string `json:"documentId"`
	RepositoryID string `json:"repositoryId"`
	SourcePath   string `json:"sourcePath"`
	Index        int    `json:"index"`
	Label        string `json:"label"`
}

type Chunk struct {
	ChunkMetadata
	Content string `json:"content"`
}

type ChunkInfo struct {
	ChunkMetadata
	ProfileID   string    `json:"profileId"`
	ContentHash string    `json:"contentHash"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type Filter struct {
	DocumentID   *string `json:"documentId,omitempty"`
	RepositoryID *string `json:"repositoryId,omitempty"`
	Label        *string `json:"label,omitempty"`
}

type Match struct {
	Chunk ChunkInfo `json:"chunk"`
	Score float64   `json:"score"`
}

func invoke[In, Out any](ctx context.Context, k *Knowledge, method string, params In) (Out, error) {
	return invokeKnowledge[In, Out](ctx, k, method, params, false)
}

func invokeKnowledge[In, Out any](ctx context.Context, k *Knowledge, method string, params In, stopOnTimeout bool) (Out, error) {
	var result Out
	body, err := json.Marshal(params)
	if err != nil || len(body) > maxFrame-256 {
		return result, &RemoteError{Code: -32602}
	}
	child, err := k.manager.ready(ctx)
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(ctx, k.manager.cfg.RequestTimeout)
	defer cancel()
	err = child.call(ctx, method, body, &result)
	if stopOnTimeout && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		child.fail(ErrExited, true)
	}
	return result, err
}

type collectionRequest struct {
	Collection string `json:"collection"`
}
type profileResult struct {
	Profile Profile `json:"profile"`
}
type chunkResult struct {
	Chunk ChunkInfo `json:"chunk"`
}

func (k *Knowledge) Capabilities(ctx context.Context) (Capabilities, error) {
	return invoke[struct{}, Capabilities](ctx, k, "knowledge.capabilities", struct{}{})
}
func (k *Knowledge) Profile(ctx context.Context) (Profile, error) {
	result, err := invoke[struct{}, profileResult](ctx, k, "embedding.profile", struct{}{})
	return result.Profile, err
}
func (k *Knowledge) EmbeddingHealth(ctx context.Context) (Profile, error) {
	result, err := invoke[struct{}, profileResult](ctx, k, "embedding.health", struct{}{})
	return result.Profile, err
}
func (k *Knowledge) StorageHealth(ctx context.Context) error {
	result, err := invoke[struct{}, healthResult](ctx, k, "storage.health", struct{}{})
	if err == nil && result.Status != "ok" {
		return ErrProtocol
	}
	return err
}
func (k *Knowledge) EmbedDocuments(ctx context.Context, texts []string) (Embeddings, error) {
	if len(texts) < 1 || len(texts) > 2 {
		return Embeddings{}, &RemoteError{Code: -32602}
	}
	input := struct {
		Texts []string `json:"texts"`
	}{texts}
	result, err := invoke[struct {
		Texts []string `json:"texts"`
	}, Embeddings](ctx, k, "embedding.documents", input)
	return validateEmbeddings(result, len(texts), err)
}
func (k *Knowledge) EmbedQuery(ctx context.Context, text string) (Embeddings, error) {
	input := struct {
		Text string `json:"text"`
	}{text}
	result, err := invoke[struct {
		Text string `json:"text"`
	}, Embeddings](ctx, k, "embedding.query", input)
	return validateEmbeddings(result, 1, err)
}
func validateEmbeddings(result Embeddings, count int, err error) (Embeddings, error) {
	if err != nil {
		return Embeddings{}, err
	}
	if result.Profile.Dimensions != 768 || len(result.Vectors) != count {
		return Embeddings{}, ErrProtocol
	}
	for _, vector := range result.Vectors {
		if len(vector) != 4096 {
			return Embeddings{}, ErrProtocol
		}
		if _, err := base64.StdEncoding.Strict().DecodeString(vector); err != nil {
			return Embeddings{}, ErrProtocol
		}
	}
	return result, nil
}
func (k *Knowledge) EnsureCollection(ctx context.Context, name string) (Profile, error) {
	result, err := invoke[collectionRequest, profileResult](ctx, k, "storage.ensure", collectionRequest{name})
	return result.Profile, err
}

type putRequest struct {
	collectionRequest
	Chunk Chunk `json:"chunk"`
}

func (k *Knowledge) PutChunk(ctx context.Context, name string, chunk Chunk) (ChunkInfo, error) {
	result, err := invoke[putRequest, chunkResult](ctx, k, "storage.put", putRequest{collectionRequest{name}, chunk})
	return result.Chunk, err
}

type getRequest struct {
	collectionRequest
	ID string `json:"id"`
}

func (k *Knowledge) GetChunk(ctx context.Context, name, id string) (ChunkInfo, error) {
	result, err := invoke[getRequest, chunkResult](ctx, k, "storage.get", getRequest{collectionRequest{name}, id})
	return result.Chunk, err
}

type searchRequest struct {
	collectionRequest
	Text   string `json:"text"`
	Limit  int    `json:"limit"`
	Filter Filter `json:"filter"`
}

func (k *Knowledge) Search(ctx context.Context, name, text string, limit int, filter Filter) ([]Match, error) {
	result, err := invoke[searchRequest, struct {
		Matches []Match `json:"matches"`
	}](ctx, k, "storage.search", searchRequest{collectionRequest{name}, text, limit, filter})
	return result.Matches, err
}

type deleteRequest struct {
	collectionRequest
	DocumentID string `json:"documentId"`
}

func (k *Knowledge) DeleteDocument(ctx context.Context, name, id string) (int, error) {
	result, err := invoke[deleteRequest, struct {
		Deleted int `json:"deleted"`
	}](ctx, k, "storage.deleteDocument", deleteRequest{collectionRequest{name}, id})
	return result.Deleted, err
}
