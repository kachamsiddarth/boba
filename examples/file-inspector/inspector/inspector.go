// Package inspector scans bounded source evidence inside an explicit workspace.
package inspector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

type Input struct {
	Workspace string `json:"workspace" jsonschema:"Absolute workspace directory"`
	Module    string `json:"module,omitempty" jsonschema:"Relative directory within the workspace"`
}

type Report struct {
	FilesInspected    int      `json:"files_inspected"`
	EntriesVisited    int      `json:"entries_visited"`
	Truncated         bool     `json:"truncated"`
	Languages         []string `json:"languages"`
	Manifests         []string `json:"manifests"`
	SourceDirectories []string `json:"source_directories"`
	EntryPoints       []string `json:"entry_points"`
}

func Repository(ctx context.Context, in Input) (Report, error) { return scan(ctx, in) }
func Structure(ctx context.Context, in Input) (Report, error) {
	r, err := scan(ctx, in)
	r.EntryPoints = nil
	return r, err
}
func Module(ctx context.Context, in Input) (Report, error) {
	if in.Module == "" {
		return Report{}, errors.New("module is required")
	}
	return scan(ctx, in)
}
func EntryPoints(ctx context.Context, in Input) (Report, error) {
	r, err := scan(ctx, in)
	r.Languages, r.Manifests, r.SourceDirectories = nil, nil, nil
	return r, err
}

func scan(ctx context.Context, in Input) (Report, error) {
	var report Report
	if !filepath.IsAbs(in.Workspace) {
		return report, errors.New("workspace must be absolute")
	}
	workspace, err := filepath.EvalSymlinks(in.Workspace)
	if err != nil || filepath.Clean(workspace) == filepath.Dir(filepath.Clean(workspace)) {
		return report, errors.New("workspace must be a project directory")
	}
	base := "."
	if in.Module != "" {
		if !filepath.IsLocal(in.Module) {
			return report, errors.New("module must be relative to workspace")
		}
		base = filepath.Clean(in.Module)
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return report, errors.New("cannot open workspace")
	}
	defer root.Close()
	info, err := root.Lstat(base)
	if err != nil || !info.IsDir() {
		return report, errors.New("module must be a workspace directory")
	}
	languages, dirs := map[string]bool{}, map[string]bool{}
	stop := errors.New("scan limit")
	err = fs.WalkDir(root.FS(), filepath.ToSlash(base), func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			report.Truncated = true
			return nil
		}
		report.EntriesVisited++
		if report.EntriesVisited > 1500 || report.FilesInspected >= 250 {
			report.Truncated = true
			return stop
		}
		if path != filepath.ToSlash(base) && (ignored(entry.Name()) || strings.Count(path, "/") >= 8) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() || !entry.Type().IsRegular() {
			return nil
		}
		if len(path) > 240 {
			report.Truncated = true
			return nil
		}
		language := languageOf(entry.Name())
		manifest := isManifest(entry.Name())
		if language == "" && !manifest {
			return nil
		}
		expected, err := entry.Info()
		if err != nil || expected.Size() > 32<<10 {
			report.Truncated = true
			return nil
		}
		f, err := root.Open(filepath.FromSlash(path))
		if err != nil {
			report.Truncated = true
			return nil
		}
		actual, statErr := f.Stat()
		if statErr != nil || !os.SameFile(expected, actual) {
			f.Close()
			report.Truncated = true
			return nil
		}
		data, readErr := io.ReadAll(io.LimitReader(f, (32<<10)+1))
		f.Close()
		if readErr != nil || len(data) > 32<<10 || bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
			report.Truncated = true
			return nil
		}
		report.FilesInspected++
		if language != "" {
			languages[language] = true
			dirs[filepath.ToSlash(filepath.Dir(path))] = true
		}
		if manifest {
			report.Manifests = append(report.Manifests, path)
		}
		name := entry.Name()
		if (name == "main.go" && bytes.Contains(data, []byte("package main")) && bytes.Contains(data, []byte("func main("))) ||
			name == "__main__.py" || name == "main.rs" && bytes.Contains(data, []byte("fn main(")) {
			report.EntryPoints = append(report.EntryPoints, path)
		}
		return nil
	})
	if err != nil && !errors.Is(err, stop) {
		return Report{}, err
	}
	for language := range languages {
		report.Languages = append(report.Languages, language)
	}
	for dir := range dirs {
		report.SourceDirectories = append(report.SourceDirectories, dir)
	}
	slices.Sort(report.Languages)
	slices.Sort(report.SourceDirectories)
	slices.Sort(report.Manifests)
	slices.Sort(report.EntryPoints)
	// Bound serialized output as well as the amount of source inspected.
	for {
		data, err := json.Marshal(report)
		if err != nil {
			return Report{}, errors.New("cannot encode report")
		}
		if len(data) <= 48<<10 {
			break
		}
		report.Truncated = true
		switch {
		case len(report.SourceDirectories) > 0:
			report.SourceDirectories = report.SourceDirectories[:len(report.SourceDirectories)-1]
		case len(report.Manifests) > 0:
			report.Manifests = report.Manifests[:len(report.Manifests)-1]
		case len(report.EntryPoints) > 0:
			report.EntryPoints = report.EntryPoints[:len(report.EntryPoints)-1]
		default:
			return Report{}, errors.New("report exceeds output limit")
		}
	}
	return report, nil
}

func ignored(name string) bool {
	n := strings.ToLower(name)
	return strings.HasPrefix(n, ".") || strings.Contains(n, "secret") || strings.Contains(n, "credential") ||
		strings.Contains(n, "private") || strings.HasSuffix(n, ".pem") || strings.HasSuffix(n, ".key") ||
		slices.Contains([]string{"node_modules", "vendor", "dist", "build", "target", "bin", "obj", "__pycache__"}, n)
}

func languageOf(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".go":
		return "Go"
	case ".py":
		return "Python"
	case ".ts", ".tsx":
		return "TypeScript"
	case ".js", ".jsx":
		return "JavaScript"
	case ".rs":
		return "Rust"
	case ".java":
		return "Java"
	}
	return ""
}

func isManifest(name string) bool {
	return slices.Contains([]string{"go.mod", "package.json", "pyproject.toml", "Cargo.toml", "pom.xml"}, name)
}
