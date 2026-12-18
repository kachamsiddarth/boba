package indexing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"boba/internal/radar/sidecar"
)

type observation struct {
	path string
	info os.FileInfo
}

// revalidatePrune rereads the policy from the approved root. The sidecar checks
// the recorded metadata again under the SQLite write lock before deleting.
func revalidatePrune(ctx context.Context, root *os.Root, path string) ([]sidecar.PruneObservation, error) {
	var observed []observation
	read := func(name string) (os.FileInfo, error) {
		info, err := root.Lstat(name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, ErrScan
		}
		observed = append(observed, observation{name, info})
		return info, nil
	}
	parts := strings.Split(path, "/")
	if !portablePath(path) || len(parts) > maxDepth+1 {
		return nil, ErrScan
	}
	var rules []ignoreRule
	excluded := false
	for i := 0; i <= len(parts); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := "."
		if i > 0 {
			name = strings.Join(parts[:i], "/")
		}
		info, err := read(name)
		if err != nil {
			return nil, err
		}
		if info == nil {
			excluded = i > 0
			break
		}
		if i > 0 && (ignoredPath(rules, name, info.IsDir()) ||
			(info.IsDir() && excludedDirectory(parts[i-1]))) {
			excluded = true
			break
		}
		if !info.IsDir() {
			// Links and other ambiguous replacements are retained conservatively.
			if !info.Mode().IsRegular() || i == 0 {
				return nil, nil
			}
			excluded = i < len(parts) || language(name) == "" || info.Size() > MaxFileBytes
			if !excluded {
				data, err := readRegular(root, name, info, MaxFileBytes)
				if err != nil && !errors.Is(err, errLinkedFile) {
					return nil, err
				}
				excluded = err != nil || !safeSource(data)
			}
			break
		}
		if i == len(parts) {
			return nil, nil
		}
		if i > 0 {
			marker, err := read(filepath.Join(name, ".git"))
			if err != nil {
				return nil, err
			}
			if marker != nil && marker.IsDir() {
				if _, err := read(filepath.Join(name, ".git", "HEAD")); err != nil {
					return nil, err
				}
			}
			nested, err := gitMarker(root, name)
			if err != nil {
				return nil, err
			}
			if nested {
				excluded = true
				break
			}
		}
		if _, err := read(filepath.Join(name, ".gitignore")); err != nil {
			return nil, err
		}
		own, err := ignorePatterns(root, name)
		if err != nil {
			return nil, err
		}
		if len(rules)+len(own) > 1024 {
			return nil, ErrLimit
		}
		rules = append(rules, own...)
	}
	if !excluded {
		return nil, nil
	}
	proof := make([]sidecar.PruneObservation, 0, len(observed))
	for _, state := range observed {
		current, err := root.Lstat(state.path)
		entry := sidecar.PruneObservation{Path: filepath.ToSlash(state.path)}
		if state.info == nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, ErrScan
			}
		} else {
			if err != nil || !os.SameFile(state.info, current) || state.info.Mode() != current.Mode() ||
				!state.info.ModTime().Equal(current.ModTime()) || state.info.Size() != current.Size() {
				return nil, ErrScan
			}
			mode := "file"
			switch {
			case current.IsDir():
				mode = "directory"
			case current.Mode()&os.ModeSymlink != 0:
				mode = "link"
			case !current.Mode().IsRegular():
				return nil, nil
			}
			entry.Stamp = &sidecar.PruneStamp{Mode: mode, ModifiedMillis: current.ModTime().UnixMilli()}
			if mode == "file" {
				entry.Stamp.Size = current.Size()
			}
		}
		proof = append(proof, entry)
	}
	return proof, ctx.Err()
}
