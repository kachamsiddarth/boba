package indexing

import (
	"os"

	"golang.org/x/sys/windows"
)

func openRead(root *os.Root, path string) (*os.File, error) {
	return root.Open(path)
}

func singleLink(file *os.File, _ os.FileInfo) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info) == nil && info.NumberOfLinks == 1
}
