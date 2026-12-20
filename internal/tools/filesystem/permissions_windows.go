package filesystem

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func preservePermissions(parent *os.Root, name string, info os.FileInfo, dest *os.File) error {
	const security = windows.OWNER_SECURITY_INFORMATION | windows.GROUP_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION
	reject := errors.New("file security differs from the replacement; edit it manually to preserve permissions")
	source, err := openRead(parent, name)
	if err != nil {
		return reject
	}
	defer source.Close()
	actual, err := source.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return reject
	}
	a, err := windows.GetSecurityInfo(windows.Handle(source.Fd()), windows.SE_FILE_OBJECT, security)
	if err != nil {
		return reject
	}
	b, err := windows.GetSecurityInfo(windows.Handle(dest.Fd()), windows.SE_FILE_OBJECT, security)
	if err != nil || a.String() == "" || a.String() != b.String() {
		return reject
	}
	return nil
}
