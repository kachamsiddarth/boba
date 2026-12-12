//go:build unix

package filesystem

import (
	"os"
	"syscall"
)

func openRead(root *os.Root, path string) (*os.File, error) {
	// A FIFO substituted between Lstat and open must not block the run.
	return root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
