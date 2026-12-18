//go:build !unix && !windows

package indexing

import "os"

func openRead(root *os.Root, path string) (*os.File, error) {
	return root.Open(path)
}

func singleLink(*os.File, os.FileInfo) bool { return false }
