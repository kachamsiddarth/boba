package events

import (
	"errors"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

func privateDirectory(path string, create bool) error {
	volume, err := windows.UTF16PtrFromString(filepath.VolumeName(path) + `\`)
	if err != nil || windows.GetDriveType(volume) != windows.DRIVE_FIXED {
		return ErrStore
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return ErrStore
	}
	sid := user.User.Sid
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return ErrStore
		}
		descriptor, err := windows.SecurityDescriptorFromString("O:" + sid.String() + "D:P(A;OICI;FA;;;" + sid.String() + ")(A;OICI;FA;;;SY)")
		if err != nil {
			return ErrStore
		}
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return ErrStore
		}
		attributes := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: descriptor}
		if err := windows.CreateDirectory(name, &attributes); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return ErrStore
		}
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return ErrStore
	}
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return ErrStore
	}
	owner, _, err := descriptor.Owner()
	if err != nil || owner == nil || !owner.Equals(sid) {
		return ErrStore
	}
	control, _, err := descriptor.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return ErrStore
	}
	acl, _, err := descriptor.DACL()
	if err != nil || acl == nil || acl.AceCount != 2 {
		return ErrStore
	}
	var foundUser, foundSystem bool
	for index := uint32(0); index < 2; index++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, index, &ace) != nil || ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE ||
			ace.Header.AceFlags != windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE {
			return ErrStore
		}
		subject := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		foundUser = foundUser || subject.Equals(sid)
		foundSystem = foundSystem || subject.IsWellKnown(windows.WinLocalSystemSid)
	}
	if !foundUser || !foundSystem {
		return ErrStore
	}
	return nil
}
