package credentials

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsDPAPI struct{}

func (windowsDPAPI) protect(plain, entropy []byte) ([]byte, error) {
	if len(plain) == 0 || len(plain) > maxOperationRecord || len(entropy) == 0 {
		return nil, ErrOperationProtection
	}
	in := windows.DataBlob{Size: uint32(len(plain)), Data: &plain[0]}
	binding := windows.DataBlob{Size: uint32(len(entropy)), Data: &entropy[0]}
	var out windows.DataBlob
	err := windows.CryptProtectData(&in, nil, &binding, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	runtime.KeepAlive(plain)
	runtime.KeepAlive(entropy)
	return copyDPAPIResult(out, err, maxBlob, ErrOperationKeySize)
}

func (windowsDPAPI) unprotect(sealed, entropy []byte) ([]byte, error) {
	if len(sealed) == 0 || len(sealed) > maxBlob || len(entropy) == 0 {
		return nil, ErrOperationProtection
	}
	in := windows.DataBlob{Size: uint32(len(sealed)), Data: &sealed[0]}
	binding := windows.DataBlob{Size: uint32(len(entropy)), Data: &entropy[0]}
	var out windows.DataBlob
	err := windows.CryptUnprotectData(&in, nil, &binding, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	runtime.KeepAlive(sealed)
	runtime.KeepAlive(entropy)
	return copyDPAPIResult(out, err, maxOperationRecord, ErrOperationKeyCorrupt)
}

func copyDPAPIResult(out windows.DataBlob, err error, limit uint32, sizeError error) ([]byte, error) {
	if out.Data == nil {
		return nil, ErrOperationProtection
	}
	native := unsafe.Slice(out.Data, out.Size)
	defer func() {
		clear(native)
		_, _ = windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(out.Data))))
	}()
	if err != nil || out.Size == 0 {
		return nil, ErrOperationProtection
	}
	if out.Size > limit {
		return nil, sizeError
	}
	return append([]byte(nil), native...), nil
}
