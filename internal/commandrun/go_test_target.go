package commandrun

import (
	"path/filepath"
	"strings"
)

const MaxGoTestTargetBytes = 1024

// GoTestDirectory validates a single local go test argument and returns its
// workspace-relative directory in slash form. Callers must check it on disk.
func GoTestDirectory(target string) (string, bool) {
	if target == "." || target == "./..." {
		return ".", true
	}
	path, local := strings.CutPrefix(target, "./")
	if !local || len(target) > MaxGoTestTargetBytes {
		return "", false
	}
	path = strings.TrimSuffix(path, "/...")
	for part := range strings.SplitSeq(path, "/") {
		if part == "" || part[0] == '.' || part[0] == '-' || strings.HasSuffix(part, ".") ||
			strings.Contains(part, "...") || strings.Trim(part, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-") != "" ||
			!filepath.IsLocal(part) {
			return "", false
		}
	}
	return path, true
}
