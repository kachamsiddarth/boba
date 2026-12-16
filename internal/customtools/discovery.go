package customtools

import (
	"os"
	"path/filepath"
	"slices"
)

// DiscoverProjects checks the supplied directories and their immediate
// children for valid Boba build manifests. It never follows directory links.
func DiscoverProjects(roots []string) []string {
	seen := map[string]bool{}
	var projects []string
	add := func(dir string) {
		absolute, err := filepath.Abs(dir)
		if err != nil || seen[absolute] {
			return
		}
		if _, err := ProjectExecutable(absolute); err == nil {
			seen[absolute] = true
			projects = append(projects, absolute)
		}
	}
	for _, root := range roots {
		add(root)
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for i, entry := range entries {
			if i >= 256 {
				break
			}
			if entry.IsDir() {
				add(filepath.Join(root, entry.Name()))
			}
		}
	}
	slices.Sort(projects)
	return projects
}
