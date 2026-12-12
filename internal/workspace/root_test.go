package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRejectsReplacedDirectory(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "workspace")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := root.Open()
	if err != nil {
		t.Fatal(err)
	}
	opened.Close()
	if err := os.Rename(path, filepath.Join(parent, "original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if opened, err := root.Open(); err == nil {
		opened.Close()
		t.Fatal("accepted a replacement for the initialized workspace")
	}
}
