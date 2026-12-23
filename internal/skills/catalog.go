// Package skills discovers and reads local Agent Skills packages.
package skills

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	LoadTool     = "load_skill"
	ResourceTool = "read_skill_resource"
	maxFile      = 48 << 10
	maxHeader    = 12 << 10
	maxEntries   = 256
	maxSkills    = 64
)

type Skill struct {
	Metadata
	Directory               string
	root                    string
	rootInfo, directoryInfo fs.FileInfo
}

type Diagnostic struct{ Location, Problem string }

type Catalog struct {
	entries     []Skill
	diagnostics []Diagnostic
}

func (c Catalog) Entries() []Skill {
	out := make([]Skill, len(c.entries))
	for i, skill := range c.entries {
		skill.Metadata = skill.Metadata.clone()
		out[i] = skill
	}
	return out
}

func (c Catalog) Diagnostics() []Diagnostic { return append([]Diagnostic(nil), c.diagnostics...) }

// Restrict selects exact names. Nil inherits all configured skills.
func (c Catalog) Restrict(names []string) Catalog {
	if names == nil {
		return c
	}
	var result Catalog
	for _, skill := range c.entries {
		for _, name := range names {
			if skill.Name == name {
				result.entries = append(result.entries, skill)
				break
			}
		}
	}
	return result
}

func (c Catalog) find(name string) (Skill, bool) {
	for _, skill := range c.entries {
		if skill.Name == name {
			return skill, true
		}
	}
	return Skill{}, false
}

func Discover(ctx context.Context, roots []string) (Catalog, error) {
	var catalog Catalog
	seen := make(map[string]bool)
	for _, path := range roots {
		if err := ctx.Err(); err != nil {
			return Catalog{}, err
		}
		if err := catalog.scan(ctx, path, seen); err != nil {
			catalog.diagnostics = append(catalog.diagnostics, Diagnostic{path, err.Error()})
		}
	}
	if err := ctx.Err(); err != nil {
		return Catalog{}, err
	}
	return catalog, nil
}

func (c *Catalog) scan(ctx context.Context, path string, seen map[string]bool) error {
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("cannot resolve discovery root")
	}
	if resolved != path && !(runtime.GOOS == "windows" && strings.EqualFold(resolved, path)) {
		return errors.New("discovery root contains a symlink or junction")
	}
	root, err := os.OpenRoot(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("cannot open discovery root")
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil {
		return errors.New("cannot identify discovery root")
	}
	dir, err := root.Open(".")
	if err != nil {
		return errors.New("cannot enumerate discovery root")
	}
	defer dir.Close()
	items, err := dir.ReadDir(maxEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return errors.New("cannot enumerate discovery root")
	}
	if len(items) > maxEntries {
		return errors.New("discovery root exceeds entry limit")
	}
	// ReadDir(n) returns filesystem order. Sort to make precedence and limits reproducible.
	sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !item.IsDir() && item.Type()&os.ModeSymlink == 0 {
			continue
		}
		name := item.Name()
		location := filepath.Join(path, name)
		diagnose := func(err error) { c.diagnostics = append(c.diagnostics, Diagnostic{location, err.Error()}) }
		if !ValidName(name) {
			diagnose(errors.New("invalid skill directory name"))
			continue
		}
		skill := Skill{Directory: location, root: path, rootInfo: info}
		skill.directoryInfo, err = root.Lstat(name)
		if err != nil || !skill.directoryInfo.IsDir() {
			diagnose(errors.New("skill directory must be a real directory"))
			continue
		}
		dir, err := skill.openDirectory(root, name)
		if err != nil {
			diagnose(err)
			continue
		}
		metadata, _, err := readSkill(dir, name, false)
		dir.Close()
		if err != nil {
			diagnose(err)
			continue
		}
		if seen[name] {
			diagnose(errors.New("duplicate skill name; earlier root takes precedence"))
			continue
		}
		if len(c.entries) == maxSkills {
			return errors.New("skill catalog exceeds package limit")
		}
		seen[name] = true
		skill.Metadata = metadata
		c.entries = append(c.entries, skill)
	}
	return nil
}

func (s Skill) openDirectory(root *os.Root, name string) (*os.Root, error) {
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, errors.New("cannot open skill directory")
	}
	info, err := dir.Stat(".")
	if err != nil || !os.SameFile(s.directoryInfo, info) {
		dir.Close()
		return nil, errors.New("skill directory changed; reload the catalog")
	}
	return dir, nil
}

func (s Skill) open() (*os.Root, error) {
	root, err := os.OpenRoot(s.root)
	if err != nil {
		return nil, errors.New("skill discovery root is unavailable")
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(s.rootInfo, info) {
		return nil, errors.New("skill discovery root changed; reload the catalog")
	}
	return s.openDirectory(root, s.Name)
}

func (c Catalog) Load(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	skill, ok := c.find(name)
	if !ok {
		return "", errors.New("unknown skill; select a name from the catalog")
	}
	dir, err := skill.open()
	if err != nil {
		return "", err
	}
	defer dir.Close()
	metadata, body, err := readSkill(dir, name, true)
	if err != nil {
		return "", err
	}
	if metadata.Description != skill.Description {
		return "", errors.New("skill description changed; reload the catalog")
	}
	return body, ctx.Err()
}

func (c Catalog) Resource(ctx context.Context, name, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(path) > 512 || !fs.ValidPath(path) || path == "." || !filepath.IsLocal(filepath.FromSlash(path)) || strings.ContainsAny(path, "\\:") {
		return "", errors.New("resource path must be relative to the skill directory")
	}
	skill, ok := c.find(name)
	if !ok {
		return "", errors.New("unknown skill; select a name from the catalog")
	}
	dir, err := skill.open()
	if err != nil {
		return "", err
	}
	defer dir.Close()
	file, err := openText(dir, filepath.FromSlash(path))
	if err != nil {
		return "", err
	}
	defer file.Close()
	manifest, manifestErr := dir.Stat("SKILL.md")
	info, statErr := file.Stat()
	if manifestErr != nil || statErr != nil {
		return "", errors.New("cannot verify skill resource")
	}
	if os.SameFile(manifest, info) {
		return "", errors.New("use load_skill to read the skill instructions")
	}
	content, err := readText(file, maxFile)
	if err != nil {
		return "", err
	}
	return content, ctx.Err()
}

func openText(root *os.Root, path string) (*os.File, error) {
	prior, err := root.Lstat(path)
	if err != nil || !prior.Mode().IsRegular() || prior.Size() > maxFile {
		return nil, errors.New("expected a regular text file no larger than 48 KiB")
	}
	file, err := root.Open(path)
	if err != nil {
		return nil, errors.New("cannot open skill file")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(prior, info) || info.Size() > maxFile {
		file.Close()
		return nil, errors.New("skill file changed while opening")
	}
	return file, nil
}

func readText(reader io.Reader, limit int64) (string, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil || int64(len(data)) > limit || !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return "", errors.New("skill content must be bounded UTF-8 text")
	}
	return string(data), nil
}

func readSkill(root *os.Root, name string, body bool) (Metadata, string, error) {
	file, err := openText(root, "SKILL.md")
	if err != nil {
		return Metadata{}, "", fmt.Errorf("SKILL.md: %w", err)
	}
	defer file.Close()
	reader := bufio.NewReaderSize(io.LimitReader(file, maxFile+1), maxHeader)
	line, err := reader.ReadSlice('\n')
	if err != nil || strings.TrimRight(string(line), "\r\n") != "---" {
		return Metadata{}, "", errors.New("SKILL.md must begin with YAML frontmatter")
	}
	var header strings.Builder
	var consumed = len(line)
	for {
		line, err = reader.ReadSlice('\n')
		consumed += len(line)
		if consumed > maxHeader || (err != nil && !errors.Is(err, io.EOF)) {
			return Metadata{}, "", errors.New("SKILL.md frontmatter exceeds size limit")
		}
		if strings.TrimRight(string(line), "\r\n") == "---" {
			break
		}
		if err != nil {
			return Metadata{}, "", errors.New("SKILL.md frontmatter has no closing delimiter")
		}
		header.Write(line)
	}
	metadata, err := parseMetadata(header.String(), name)
	if err != nil || !body {
		return metadata, "", err
	}
	instructions, err := readText(reader, int64(maxFile-consumed))
	return metadata, instructions, err
}
