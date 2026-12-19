// Package indexing coordinates read-only repository discovery and indexing.
package indexing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"boba/internal/workspace"
)

const (
	maxRoots        = 8
	maxRepositories = 32
	maxEntries      = 20000
	maxDepth        = 24
)

var (
	ErrRoot       = errors.New("Radar requires bounded, accessible local directories")
	ErrLimit      = errors.New("Radar scan limit reached")
	ErrScan       = errors.New("Radar could not complete a safe filesystem scan")
	ErrUnreviewed = errors.New("discover and review the repository before registering it")
	ErrBusy       = errors.New("Radar indexing is already running")
)

type Repository struct {
	ID, Path string
}

func (s *Service) Repositories() []Repository {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]Repository, 0, len(s.registered))
	for _, repo := range s.registered {
		result = append(result, repo.Repository)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result
}

type checkout struct {
	Repository
	root *workspace.Root
	info os.FileInfo
}

type Service struct {
	roots      []*workspace.Root
	backend    Backend
	mu         sync.Mutex
	found      map[string]checkout
	registered map[string]checkout
	running    bool
	status     Progress
}

func New(roots []string, backend Backend) (*Service, error) {
	if len(roots) == 0 || len(roots) > maxRoots || backend == nil {
		return nil, ErrRoot
	}
	s := &Service{backend: backend, registered: make(map[string]checkout)}
	var identities []os.FileInfo
	for _, path := range roots {
		if !filepath.IsAbs(path) || strings.HasPrefix(path, `\\`) {
			return nil, ErrRoot
		}
		path, err := filepath.EvalSymlinks(path)
		if err != nil || filepath.Dir(path) == path || strings.HasPrefix(path, `\\`) {
			return nil, ErrRoot
		}
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			return nil, ErrRoot
		}
		if sameDirectory(identities, info) {
			continue
		}
		dir, err := workspace.New(path)
		if err != nil {
			return nil, ErrRoot
		}
		identities = append(identities, info)
		s.roots = append(s.roots, dir)
	}
	return s, nil
}

func sum(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func sameDirectory(infos []os.FileInfo, candidate os.FileInfo) bool {
	for _, info := range infos {
		if os.SameFile(info, candidate) {
			return true
		}
	}
	return false
}

// Discover lists checkouts under the configured roots without indexing them.
// Only a successful scan replaces the review list.
func (s *Service) Discover(ctx context.Context) ([]Repository, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	count := 0
	found := make(map[string]checkout)
	var identities []os.FileInfo
	for _, configured := range s.roots {
		root, err := configured.Open()
		if err != nil {
			return nil, ErrRoot
		}
		err = walk(ctx, root, ".", 0, &count, func(path string, info os.FileInfo) (bool, error) {
			if !info.IsDir() {
				return false, nil
			}
			if path != "." && excludedDirectory(filepath.Base(path)) {
				return false, nil
			}
			ok, err := gitMarker(root, path)
			if err != nil {
				return false, err
			}
			if ok && !sameDirectory(identities, info) {
				if len(found) >= maxRepositories {
					return false, ErrLimit
				}
				full := filepath.Join(configured.Path(), path)
				dir, err := workspace.New(full)
				if err != nil {
					return false, ErrScan
				}
				opened, err := dir.Open()
				if err != nil {
					return false, ErrScan
				}
				actual, err := opened.Stat(".")
				opened.Close()
				if err != nil || !os.SameFile(info, actual) {
					return false, ErrScan
				}
				id := sum([]byte(filepath.ToSlash(full)))
				found[id] = checkout{Repository{id, full}, dir, info}
				identities = append(identities, info)
			}
			return true, nil
		})
		root.Close()
		if err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	s.found = found
	s.mu.Unlock()
	result := make([]Repository, 0, len(found))
	for _, item := range found {
		result = append(result, item.Repository)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	return result, nil
}

// Register approves one reviewed checkout for this service. Repeated approval
// of the same filesystem identity is idempotent.
func (s *Service) Register(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.found[id]
	if !ok {
		return ErrUnreviewed
	}
	for _, previous := range s.registered {
		if os.SameFile(previous.info, item.info) {
			return nil
		}
	}
	if len(s.registered) >= maxRepositories {
		return ErrLimit
	}
	if _, ok := s.registered[id]; ok {
		return ErrUnreviewed
	}
	root, err := item.root.Open()
	if err != nil {
		return ErrUnreviewed
	}
	root.Close()
	s.registered[id] = item
	return nil
}

func gitMarker(root *os.Root, path string) (bool, error) {
	marker := filepath.Join(path, ".git")
	info, err := root.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, ErrScan
	}
	if info.IsDir() {
		head, err := root.Lstat(filepath.Join(marker, "HEAD"))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, ErrScan
		}
		return head.Mode().IsRegular(), nil
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return false, nil
	}
	data, err := readRegular(root, marker, info, 4096)
	if err != nil {
		return false, err
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	return ok && target != "" && !strings.ContainsAny(target, "\r\n\x00"), nil
}
