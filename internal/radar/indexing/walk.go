package indexing

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
)

var errLinkedFile = errors.New("Radar excludes multiply linked files")

// walk reads directory entries in bounded batches, never follows entries
// reported as links, and anchors all opens to the approved os.Root.
func walk(ctx context.Context, root *os.Root, path string, depth int, count *int,
	visit func(string, os.FileInfo) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	*count++
	if *count > maxEntries {
		return ErrLimit
	}
	info, err := root.Lstat(path)
	if err != nil {
		return ErrScan
	}
	descend, err := visit(path, info)
	if err != nil || !descend || !info.IsDir() {
		return err
	}
	if depth > maxDepth {
		return ErrLimit
	}
	dir, err := openRead(root, path)
	if err != nil {
		return ErrScan
	}
	defer dir.Close()
	actual, err := dir.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return ErrScan
	}
	for {
		items, err := dir.ReadDir(128)
		if err != nil && !errors.Is(err, io.EOF) {
			return ErrScan
		}
		for _, entry := range items {
			if err := walk(ctx, root, filepath.Join(path, entry.Name()), depth+1, count, visit); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			current, statErr := root.Lstat(path)
			if statErr != nil || !os.SameFile(info, current) || !current.ModTime().Equal(info.ModTime()) {
				return ErrScan
			}
			return nil
		}
	}
}

func readRegular(root *os.Root, path string, before os.FileInfo, limit int64) ([]byte, error) {
	if !before.Mode().IsRegular() || before.Size() > limit {
		return nil, ErrScan
	}
	file, err := openRead(root, path)
	if err != nil {
		return nil, ErrScan
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) || info.Size() > limit ||
		info.Size() != before.Size() || !info.ModTime().Equal(before.ModTime()) {
		return nil, ErrScan
	}
	if !singleLink(file, info) {
		return nil, errLinkedFile
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	after, statErr := file.Stat()
	pathInfo, pathErr := root.Lstat(path)
	if err != nil || statErr != nil || pathErr != nil || int64(len(data)) != info.Size() || !os.SameFile(info, pathInfo) ||
		after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) || !pathInfo.ModTime().Equal(info.ModTime()) {
		return nil, ErrScan
	}
	if !singleLink(file, after) {
		return nil, errLinkedFile
	}
	return data, nil
}
