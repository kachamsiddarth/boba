//go:build unix

package filesystem

import (
	"errors"
	"os"
	"syscall"
)

func preservePermissions(_ *os.Root, _ string, info os.FileInfo, dest *os.File) error {
	actual, err := dest.Stat()
	if err != nil {
		return safePathError(err)
	}
	old, oldOK := info.Sys().(*syscall.Stat_t)
	next, nextOK := actual.Sys().(*syscall.Stat_t)
	if !oldOK || !nextOK || old.Uid != next.Uid || old.Gid != next.Gid {
		return errors.New("file owner or group differs from the replacement")
	}
	return writePathError(dest.Chmod(info.Mode().Perm()))
}
