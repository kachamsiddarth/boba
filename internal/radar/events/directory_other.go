//go:build !windows

package events

import "os"

func privateDirectory(path string, create bool) error {
	if create {
		if err := os.MkdirAll(path, 0700); err != nil {
			return ErrStore
		}
	}
	if info, err := os.Lstat(path); err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return ErrStore
	}
	return nil
}
