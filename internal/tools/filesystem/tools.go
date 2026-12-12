package filesystem

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"boba/internal/tools"
	"boba/internal/workspace"
)

const (
	maxMatches   = 100
	maxDepth     = 10
	maxEntries   = 4000
	maxScanBytes = 2 << 20
)

type options struct {
	Path     string `json:"path"`
	Pattern  string `json:"pattern"`
	Contains string `json:"contains"`
}

type operation struct {
	root                      *workspace.Root
	name, description, schema string
	run                       func(context.Context, *os.Root, string, fs.FileInfo, options) (string, error)
}

func (o operation) Name() string                 { return o.name }
func (o operation) Description() string          { return o.description }
func (o operation) InputSchema() json.RawMessage { return json.RawMessage(o.schema) }

func (o operation) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var input options
	if err := json.Unmarshal(raw, &input); err != nil {
		return "", err
	}
	path, err := localPath(input.Path)
	if err != nil {
		return "", err
	}
	root, err := o.root.Open()
	if err != nil {
		return "", safePathError(err)
	}
	defer root.Close()
	info, err := inspect(root, path)
	if err != nil {
		return "", err
	}
	return o.run(ctx, root, path, info, input)
}

// NewTools creates read-only operations for a validated workspace root.
func NewTools(root *workspace.Root) []tools.Tool {
	const pathSchema = `{"type":"object","required":["path"],"properties":{"path":{"type":"string","minLength":1,"maxLength":1024}},"additionalProperties":false}`
	const searchSchema = `{"type":"object","required":["path","pattern"],"properties":{"path":{"type":"string","minLength":1,"maxLength":1024},"pattern":{"type":"string","minLength":1,"maxLength":128},"contains":{"type":"string","maxLength":256}},"additionalProperties":false}`
	return []tools.Tool{
		operation{root, "list_directory", "List up to 100 entries in a workspace directory.", pathSchema, list},
		operation{root, "read_file", "Read a workspace UTF-8 text file up to 48 KiB.", pathSchema,
			func(ctx context.Context, root *os.Root, path string, info fs.FileInfo, _ options) (string, error) {
				return read(ctx, root, path, info)
			}},
		operation{root, "file_info", "Return type, size and modification time of a workspace path.", pathSchema, metadata},
		operation{root, "search_files", "Find workspace files by basename glob and optional literal text.", searchSchema, search},
	}
}

type entries struct {
	Paths     []string `json:"paths"`
	Truncated bool     `json:"truncated"`
	bytes     int
}

func (e *entries) add(path string) bool {
	encoded, _ := json.Marshal(path)
	if len(e.Paths) == maxMatches || e.bytes+len(encoded)+1 > maxReadBytes {
		e.Truncated = true
		return false
	}
	e.Paths = append(e.Paths, path)
	e.bytes += len(encoded) + 1
	return true
}

func (e *entries) output() (string, error) {
	slices.Sort(e.Paths)
	if e.Paths == nil {
		e.Paths = []string{}
	}
	data, err := json.Marshal(e)
	return string(data), err
}

func directory(root *os.Root, path string, expected fs.FileInfo) (*os.File, error) {
	if !expected.IsDir() {
		return nil, errors.New("expected a workspace directory")
	}
	file, err := openRead(root, path)
	if err != nil {
		return nil, safePathError(err)
	}
	got, err := file.Stat()
	if err != nil || !got.IsDir() || !os.SameFile(expected, got) {
		file.Close()
		return nil, errors.New("workspace directory changed during open")
	}
	return file, nil
}

func list(ctx context.Context, root *os.Root, path string, info fs.FileInfo, _ options) (string, error) {
	file, err := directory(root, path, info)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var result entries
	for visited := 0; visited < maxEntries; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		batch, err := file.ReadDir(32)
		visited += len(batch)
		for _, entry := range batch {
			if !hidden(entry.Name()) && (entry.IsDir() || entry.Type().IsRegular()) && !result.add(entry.Name()) {
				return result.output()
			}
		}
		if errors.Is(err, io.EOF) {
			return result.output()
		}
		if err != nil {
			return "", safePathError(err)
		}
	}
	result.Truncated = true
	return result.output()
}

func metadata(ctx context.Context, _ *os.Root, _ string, info fs.FileInfo, _ options) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	kind := "file"
	if info.IsDir() {
		kind = "directory"
	}
	data, err := json.Marshal(struct {
		Name     string    `json:"name"`
		Type     string    `json:"type"`
		Size     int64     `json:"size"`
		Modified time.Time `json:"modified"`
	}{info.Name(), kind, info.Size(), info.ModTime().UTC()})
	return string(data), err
}

type walker struct {
	options options
	result  entries
	visited int
	scanned int64
	stopped bool
}

func search(ctx context.Context, root *os.Root, path string, info fs.FileInfo, input options) (string, error) {
	if input.Pattern == "" || len(input.Pattern) > 128 || len(input.Contains) > 256 || strings.ContainsAny(input.Pattern, "/\\") {
		return "", errors.New("expected a basename glob and a bounded literal query")
	}
	if _, err := filepath.Match(input.Pattern, ""); err != nil {
		return "", errors.New("invalid filename glob")
	}
	w := walker{options: input}
	if err := w.walk(ctx, root, path, info, 0); err != nil {
		return "", err
	}
	return w.result.output()
}

func (w *walker) walk(ctx context.Context, root *os.Root, path string, info fs.FileInfo, depth int) error {
	file, err := directory(root, path, info)
	if err != nil {
		return err
	}
	defer file.Close()
	for !w.stopped {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch, err := file.ReadDir(32)
		for _, item := range batch {
			if w.visited >= maxEntries {
				w.stop()
				return nil
			}
			w.visited++
			if err := w.visit(ctx, root, path, item, depth); err != nil {
				return err
			}
			if w.stopped {
				return nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return safePathError(err)
		}
	}
	return nil
}

func (w *walker) stop() {
	w.result.Truncated = true
	w.stopped = true
}

func (w *walker) visit(ctx context.Context, root *os.Root, parent string, item fs.DirEntry, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if hidden(item.Name()) || (!item.IsDir() && !item.Type().IsRegular()) {
		return nil
	}
	path := filepath.Join(parent, item.Name())
	match, _ := filepath.Match(w.options.Pattern, item.Name())
	if !item.IsDir() && !match {
		return nil
	}
	if item.IsDir() && depth >= maxDepth {
		w.result.Truncated = true
		return nil
	}
	info, err := inspect(root, path)
	if err != nil {
		w.result.Truncated = true
		return nil
	}
	if item.IsDir() {
		if err := w.walk(ctx, root, path, info, depth+1); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			w.result.Truncated = true
		}
		return nil
	}
	if w.options.Contains != "" {
		if info.Size() > maxReadBytes {
			w.result.Truncated = true
			return nil
		}
		// Charge the maximum possible read to account for concurrent file growth.
		if w.scanned+maxReadBytes > maxScanBytes {
			w.stop()
			return nil
		}
		w.scanned += maxReadBytes
		content, err := read(ctx, root, path, info)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			w.result.Truncated = true
			return nil
		}
		if !strings.Contains(content, w.options.Contains) {
			return nil
		}
	}
	if !w.result.add(filepath.ToSlash(path)) {
		w.stop()
	}
	return nil
}
