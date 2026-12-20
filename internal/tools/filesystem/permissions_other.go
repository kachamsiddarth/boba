//go:build !unix && !windows

package filesystem

import (
	"errors"
	"os"
)

func preservePermissions(_ *os.Root, _ string, _ os.FileInfo, _ *os.File) error {
	return errors.New("safe file replacement is unsupported on this platform")
}
