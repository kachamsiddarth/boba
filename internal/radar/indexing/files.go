package indexing

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/git-lfs/wildmatch/v2"
)

const MaxFileBytes = 8192

func excludedDirectory(name string) bool {
	name = strings.ToLower(name)
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch name {
	case "node_modules", "vendor", "dist", "build", "target", "out", "bin", "obj", "coverage", "cache", "caches", "venv", "__pycache__",
		"generated", "gen", "tmp", "temp", "dependencies", "secrets", "credentials", "certs", "certificates", "keys":
		return true
	}
	return false
}

func language(name string) string {
	base := strings.ToLower(filepath.Base(name))
	if strings.HasPrefix(base, ".") || strings.Contains(base, "credential") || strings.Contains(base, "secret") ||
		strings.Contains(base, "private_key") || strings.Contains(base, "id_rsa") || strings.Contains(base, "id_ed25519") ||
		strings.Contains(base, "min.js") || strings.Contains(base, ".generated.") || strings.Contains(base, "_generated.") ||
		strings.HasSuffix(base, ".pb.go") || strings.HasSuffix(base, "-lock.json") {
		return ""
	}
	switch filepath.Ext(base) {
	case ".go":
		return "go"
	case ".md", ".markdown":
		return "markdown"
	case ".txt", ".rst", ".js", ".jsx", ".ts", ".tsx", ".py", ".rs", ".c", ".h", ".cpp", ".hpp", ".cs", ".java", ".kt",
		".rb", ".php", ".swift", ".sql", ".json", ".yaml", ".yml", ".toml", ".ini", ".html", ".css", ".scss", ".xml":
		return "text"
	}
	return ""
}

func portablePath(path string) bool {
	if len(path) > 240 || !utf8.ValidString(path) {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, `\:<>|"*?`) {
			return false
		}
		for _, r := range part {
			if r < 32 {
				return false
			}
		}
	}
	return true
}

var (
	sensitive = regexp.MustCompile(`(?im)-----BEGIN [^-\r\n]*(?:PRIVATE KEY|CERTIFICATE)-----|\b(?:gh[pousr]_[a-z0-9_]{8,}|github_pat_[a-z0-9_]{8,}|gsk_[a-z0-9_]{8,}|sk-(?:proj-)?[a-z0-9_-]{12,}|AKIA[A-Z0-9]{16}|xox[baprs]-[a-z0-9-]{8,})\b|\b(?:https?|postgres(?:ql)?|mysql|redis|mongodb(?:\+srv)?)://[^\s/@]+:[^\s/@]+@|\b(?:authorization\s*:\s*bearer\s+[a-z0-9._~-]+|(?:[a-z0-9_-]*[-_])?(?:api[-_]?key|client[-_]?secret|password|passwd|access[-_]?token|refresh[-_]?token|private[-_]?key|secret[-_]?access[-_]?key)["']?\s*[:=]\s*["']?[^\s"'${},;]{4,})`)
	generated = regexp.MustCompile(`(?im)^[ \t]*(?://|#|/\*|<!--)[ \t]*(?:code generated\b.*\bdo not edit\b|@generated\b|automatically generated\b)`)
)

func safeSource(data []byte) bool {
	if !utf8.Valid(data) || len(bytes.TrimSpace(data)) == 0 || sensitive.Match(data) || generated.Match(data) {
		return false
	}
	for _, b := range data {
		if b < 32 && b != '\n' && b != '\t' && b != '\r' || b == 127 {
			return false
		}
	}
	return true
}

func goBoundaries(data []byte) []int {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "source.go", data, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	var lines []int
	for _, decl := range file.Decls {
		position := decl.Pos()
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Doc != nil {
				position = d.Doc.Pos()
			}
		case *ast.GenDecl:
			if d.Doc != nil {
				position = d.Doc.Pos()
			}
		}
		line := set.PositionFor(position, false).Line
		if len(lines) == 0 || line > lines[len(lines)-1] {
			lines = append(lines, line)
		}
		if len(lines) > 128 {
			return nil
		}
	}
	return lines
}

type ignoreRule struct {
	prefix                       string
	parts                        []*wildmatch.Wildmatch // nil is a full-component **
	basename, directory, include bool
}

func parseIgnore(line, prefix string) (rule ignoreRule, ok bool, err error) {
	// Abort the scan if the library cannot compile a rule. Guessing could
	// pass content whose exclusion the scanner could not interpret.
	defer func() {
		if recover() != nil {
			ok, err = false, ErrScan
		}
	}()
	rule.prefix = prefix
	line, rule.include = strings.CutPrefix(line, "!")
	for strings.HasSuffix(line, " ") {
		backslashes := len(line[:len(line)-1]) - len(strings.TrimRight(line[:len(line)-1], "\\"))
		if backslashes%2 == 1 {
			break
		}
		line = line[:len(line)-1]
	}
	line, rule.directory = strings.CutSuffix(line, "/")
	rule.basename = !strings.Contains(line, "/")
	line = strings.TrimPrefix(line, "/")
	if line == "" {
		return rule, false, nil
	}
	for _, part := range strings.Split(line, "/") {
		if part == "" {
			return rule, false, nil
		}
		if part == "**" && !rule.basename {
			rule.parts = append(rule.parts, nil)
			continue
		}
		var decoded strings.Builder
		for j := 0; j < len(part); j++ {
			if part[j] == '\\' {
				j++
				if j == len(part) {
					return rule, false, nil
				}
				if strings.ContainsRune(`\[]*?#`, rune(part[j])) {
					decoded.WriteByte('\\')
				}
			}
			decoded.WriteByte(part[j])
		}
		rule.parts = append(rule.parts, wildmatch.NewWildmatch(decoded.String()))
	}
	return rule, true, nil
}

func (rule ignoreRule) matches(path string, directory bool) bool {
	if rule.directory && !directory {
		return false
	}
	path, ok := strings.CutPrefix(path, rule.prefix)
	if !ok || path == "" {
		return false
	}
	if rule.basename {
		return rule.parts[0].Match(filepath.Base(path))
	}
	// Track all reachable component offsets so ** can backtrack across
	// repeated names. A terminal /** matches descendants, not the directory itself.
	components := strings.Split(path, "/")
	var offsets [maxDepth + 3]bool
	offsets[0] = true
	for i, pattern := range rule.parts {
		var next [maxDepth + 3]bool
		if pattern == nil {
			reachable := false
			for j := 0; j <= len(components); j++ {
				next[j] = reachable || (i != len(rule.parts)-1 && offsets[j])
				reachable = reachable || offsets[j]
			}
		} else {
			for j, part := range components {
				next[j+1] = offsets[j] && pattern.Match(part)
			}
		}
		offsets = next
	}
	return offsets[len(components)]
}

func ignoredPath(rules []ignoreRule, path string, directory bool) bool {
	for i := len(rules) - 1; i >= 0; i-- {
		if rules[i].matches(path, directory) {
			return !rules[i].include
		}
	}
	return false
}

func ignorePatterns(root *os.Root, dir string) ([]ignoreRule, error) {
	path := filepath.Join(dir, ".gitignore")
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, ErrScan
	}
	data, err := readRegular(root, path, info, 32768)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, ErrScan
	}
	var prefix string
	if dir != "." {
		prefix = filepath.ToSlash(dir) + "/"
	}
	var patterns []ignoreRule
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(patterns) >= 256 || len(line) > 512 {
			return nil, ErrLimit
		}
		rule, ok, err := parseIgnore(line, prefix)
		if err != nil {
			return nil, err
		}
		if ok {
			patterns = append(patterns, rule)
		}
	}
	return patterns, nil
}
