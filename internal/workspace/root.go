// Package workspace anchors read operations to a selected directory identity.
package workspace

import (
	"errors"
	"os"
)

// Root identifies a canonical workspace directory selected by configuration.
type Root struct {
	path     string
	identity os.FileInfo
}

// New snapshots the identity of a resolved workspace directory.
func New(path string) (*Root, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, errors.New("workspace directory is unavailable")
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil || !info.IsDir() {
		return nil, errors.New("workspace directory is unavailable")
	}
	return &Root{path: path, identity: info}, nil
}

// Path returns the canonical path for processes limited to trusted workspaces.
func (r *Root) Path() string { return r.path }

// Open returns a traversal-resistant handle to the same directory.
func (r *Root) Open() (*os.Root, error) {
	root, err := os.OpenRoot(r.path)
	if err != nil {
		return nil, errors.New("workspace directory is unavailable")
	}
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(r.identity, info) {
		root.Close()
		return nil, errors.New("workspace directory changed after initialization")
	}
	return root, nil
}
