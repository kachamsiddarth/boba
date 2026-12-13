package main

import (
	"context"
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

var shellOpen = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteW")

func openBrowser(ctx context.Context, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := shellOpen.Find(); err != nil {
		return errors.New("default browser launch unavailable")
	}
	action := windows.StringToUTF16Ptr("open")
	address, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	status, _, _ := shellOpen.Call(0, uintptr(unsafe.Pointer(action)), uintptr(unsafe.Pointer(address)), 0, 0, 1)
	if status <= 32 {
		return errors.New("default browser launch failed")
	}
	return nil
}
