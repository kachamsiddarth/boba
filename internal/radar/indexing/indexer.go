package indexing

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"boba/internal/radar/sidecar"
)

const maxFilesPerRun = 2000

type Backend interface {
	EnsureIndex(context.Context, string, string) error
	Inventory(context.Context, string, string) ([]sidecar.IndexRecord, error)
	ReplaceFile(context.Context, string, string, sidecar.IndexFile) error
	RemoveFile(context.Context, string, string, string, sidecar.IndexedFile, []sidecar.PruneObservation) error
}

type progressiveBackend interface {
	ReplaceFileWithProgress(context.Context, string, string, sidecar.IndexFile, func(done, total int)) error
}

var ErrPartial = errors.New("Radar indexed only part of the requested repositories")

type Progress struct {
	State                                                                                                   string
	Repositories, RepositoriesScanned, FilesDiscovered, FilesIndexed, Unchanged, Skipped, Removed, Failures int
	RepositoryID, Path, ErrorCode                                                                           string
	FileChunksDone, FileChunksTotal                                                                         int
}

func (s *Service) Status() Progress {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := s.status
	if status.State == "" {
		status.State = "idle"
	}
	return status
}

// Run indexes the explicitly registered repositories sequentially. Notify runs
// on the calling worker and receives aggregate counts and safe metadata only.
func (s *Service) Run(ctx context.Context, notify func(Progress)) (result Progress, err error) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return Progress{}, ErrBusy
	}
	if len(s.registered) == 0 {
		s.mu.Unlock()
		return Progress{}, ErrUnreviewed
	}
	s.running = true
	repos := make([]checkout, 0, len(s.registered))
	for _, repo := range s.registered {
		repos = append(repos, repo)
	}
	s.mu.Unlock()
	sort.Slice(repos, func(i, j int) bool { return repos[i].Path < repos[j].Path })
	result = Progress{State: "running", Repositories: len(repos)}
	publish := func() {
		s.mu.Lock()
		s.status = result
		s.mu.Unlock()
		if notify != nil {
			notify(result)
		}
	}
	defer func() {
		result.State = "complete"
		switch {
		case ctx.Err() != nil:
			result.State = "canceled"
			err = ctx.Err()
		case err != nil || result.Failures > 0:
			result.State = "partial"
			err = errors.Join(ErrPartial, err)
		}
		s.mu.Lock()
		s.status = result
		s.running = false
		s.mu.Unlock()
		if notify != nil {
			notify(result)
		}
	}()
	publish()
	for _, repo := range repos {
		if ctx.Err() != nil {
			break
		}
		result.RepositoryID, result.Path = repo.ID, ""
		publish()
		if scanErr := s.index(ctx, repo, &result, publish); scanErr != nil {
			if ctx.Err() != nil {
				break
			}
			result.Failures++
			result.ErrorCode = errorCode(scanErr)
			err = errors.Join(err, scanErr)
			publish()
		} else {
			result.RepositoriesScanned++
		}
	}
	return
}

func errorCode(err error) string {
	var remote *sidecar.RemoteError
	switch {
	case errors.Is(err, ErrLimit):
		return "limit_reached"
	case errors.Is(err, ErrScan), errors.Is(err, ErrRoot):
		return "unsafe_or_incomplete_scan"
	case errors.Is(err, sidecar.ErrIndexStalled):
		return "file_indexing_stalled"
	case errors.Is(err, context.DeadlineExceeded):
		return "sidecar_request_timed_out"
	case errors.As(err, &remote):
		switch remote.Code {
		case -32105:
			return "incompatible_profile"
		case -32113:
			return "concurrent_change"
		case -32109:
			return "storage_limit"
		case -32110:
			return "embedding_timed_out"
		case -32101, -32102, -32103, -32104, -32111, -32112:
			return remote.Error()
		default:
			return "sidecar_operation_failed"
		}
	default:
		return "sidecar_unavailable"
	}
}

func (s *Service) previous(ctx context.Context, repo string) (map[string]sidecar.IndexRecord, error) {
	files := make(map[string]sidecar.IndexRecord)
	cursor := ""
	for {
		page, err := s.backend.Inventory(ctx, repo, cursor)
		if err != nil {
			return nil, err
		}
		if len(page) > 32 {
			return nil, sidecar.ErrProtocol
		}
		for _, record := range page {
			if len(files) >= 4096 || len(record.Fingerprint) != 64 || record.DocumentID <= cursor ||
				!portablePath(record.Path) || sum([]byte(record.Path)) != record.DocumentID {
				return nil, sidecar.ErrProtocol
			}
			files[record.DocumentID] = record
			cursor = record.DocumentID
		}
		if len(page) < 32 {
			return files, nil
		}
	}
}

func (s *Service) index(ctx context.Context, repo checkout, progress *Progress, publish func()) error {
	root, err := repo.root.Open()
	if err != nil {
		return ErrRoot
	}
	defer root.Close()
	if ok, err := gitMarker(root, "."); err != nil || !ok {
		return ErrScan
	}
	generation := rand.Text()
	if err := s.backend.EnsureIndex(ctx, repo.ID, generation); err != nil {
		return err
	}
	previous, err := s.previous(ctx, repo.ID)
	if err != nil {
		return err
	}
	var scopes [maxDepth + 2][]ignoreRule
	count := 0
	failuresBefore := progress.Failures
	err = walk(ctx, root, ".", 0, &count, func(native string, info os.FileInfo) (bool, error) {
		path := filepath.ToSlash(native)
		progress.Path = path
		depth := 0
		var rules []ignoreRule
		if path != "." {
			depth = strings.Count(path, "/") + 1
			if depth > maxDepth+1 {
				return false, ErrLimit
			}
			rules = scopes[depth-1]
		}
		ignored := path != "." && ignoredPath(rules, path, info.IsDir())
		if info.IsDir() {
			if path != "." {
				if excludedDirectory(filepath.Base(native)) || ignored {
					return false, nil
				}
				if nested, err := gitMarker(root, native); err != nil || nested {
					return false, err
				}
			}
			own, err := ignorePatterns(root, native)
			if err != nil {
				return false, err
			}
			if len(rules)+len(own) > 1024 {
				return false, ErrLimit
			}
			if len(own) > 0 {
				inherited := append([]ignoreRule(nil), rules...)
				rules = append(inherited, own...)
			}
			scopes[depth] = rules
			return true, nil
		}
		progress.FilesDiscovered++
		if progress.FilesDiscovered > maxFilesPerRun {
			return false, ErrLimit
		}
		defer publish()
		lang := language(native)
		if ignored || !info.Mode().IsRegular() || lang == "" || !portablePath(path) || info.Size() > MaxFileBytes {
			progress.Skipped++
			return false, nil
		}
		data, err := readRegular(root, native, info, MaxFileBytes)
		if errors.Is(err, errLinkedFile) {
			progress.Skipped++
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !safeSource(data) {
			progress.Skipped++
			return false, nil
		}
		id, fingerprint := sum([]byte(path)), sum(data)
		expected := previous[id].Fingerprint
		delete(previous, id)
		if expected == fingerprint {
			progress.Unchanged++
			return false, nil
		}
		file := sidecar.IndexFile{IndexedFile: sidecar.IndexedFile{DocumentID: id, Fingerprint: fingerprint},
			Expected: expected, Path: path, Language: lang, Content: data}
		if lang == "go" {
			file.Boundaries = goBoundaries(data)
		}
		var replaceErr error
		if backend, ok := s.backend.(progressiveBackend); ok {
			replaceErr = backend.ReplaceFileWithProgress(ctx, repo.ID, generation, file, func(done, total int) {
				progress.FileChunksDone, progress.FileChunksTotal = done, total
				publish()
			})
		} else {
			replaceErr = s.backend.ReplaceFile(ctx, repo.ID, generation, file)
		}
		progress.FileChunksDone, progress.FileChunksTotal = 0, 0
		if replaceErr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if errors.Is(replaceErr, sidecar.ErrIndexStalled) || errors.Is(replaceErr, context.DeadlineExceeded) ||
				errors.Is(replaceErr, sidecar.ErrExited) || errors.Is(replaceErr, sidecar.ErrClosed) ||
				errors.Is(replaceErr, sidecar.ErrProtocol) || errors.Is(replaceErr, sidecar.ErrRestartLimit) {
				return false, replaceErr
			}
			progress.Failures++
			progress.ErrorCode = errorCode(replaceErr)
			return false, nil
		}
		progress.FilesIndexed++
		return false, nil
	})
	if err != nil {
		return err
	}
	if progress.Failures != failuresBefore {
		// Run reports the recorded write failures. A partial update cannot prune.
		return nil
	}
	ids := make([]string, 0, len(previous))
	for id := range previous {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	progress.Path = ""
	publish()
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		record := previous[id]
		proof, err := revalidatePrune(ctx, root, record.Path)
		if err != nil {
			return err
		}
		if len(proof) == 0 {
			continue
		}
		if err := s.backend.RemoveFile(ctx, repo.ID, generation, repo.Path, record.IndexedFile, proof); err != nil {
			return err
		}
		progress.Removed++
		publish()
	}
	return nil
}
