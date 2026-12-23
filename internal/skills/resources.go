package skills

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
)

// Resources lists bounded relative file names for local inspection.
func (s Skill) Resources() (files []string, limited bool, err error) {
	root, err := s.open()
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	remaining := maxEntries
	var walk func(string, int) error
	walk = func(relative string, depth int) error {
		if remaining == 0 || depth > 8 {
			limited = true
			return nil
		}
		dir, err := root.Open(filepath.FromSlash(relative))
		if err != nil {
			return errors.New("cannot enumerate skill resources")
		}
		items, err := dir.ReadDir(remaining + 1)
		dir.Close()
		if err != nil && !errors.Is(err, io.EOF) {
			return errors.New("cannot enumerate skill resources")
		}
		if len(items) > remaining {
			limited = true
			return nil
		}
		remaining -= len(items)
		sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
		for _, item := range items {
			name := path.Join(relative, item.Name())
			if item.Type()&os.ModeSymlink != 0 {
				continue
			}
			if item.IsDir() {
				if err := walk(name, depth+1); err != nil {
					return err
				}
			} else if item.Type().IsRegular() && name != "SKILL.md" && fs.ValidPath(name) {
				files = append(files, name)
			}
		}
		return nil
	}
	err = walk(".", 0)
	return files, limited, err
}
