package credentials

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	genericCredential = 1
	persistLocal      = 2
)

type windowsVault struct{}

// OpenLocal uses the current Windows user's credential vault and CNG provider.
func OpenLocal() (*Store, error) {
	return &Store{vault: windowsVault{}, keys: windowsKeys{}, lock: windowsProfileLock, protector: windowsDPAPI{}}, nil
}

// winCredential mirrors CREDENTIALW, including native pointer alignment.
type winCredential struct {
	flags, kind              uint32
	target, comment          *uint16
	lastWritten              windows.Filetime
	blobSize                 uint32
	blob                     *byte
	persist, attributesCount uint32
	attributes               unsafe.Pointer
	targetAlias, userName    *uint16
}

var (
	advapi     = windows.NewLazySystemDLL("advapi32.dll")
	credRead   = advapi.NewProc("CredReadW")
	credWrite  = advapi.NewProc("CredWriteW")
	credDelete = advapi.NewProc("CredDeleteW")
	credFree   = advapi.NewProc("CredFree")
)

func (windowsVault) read(name string) ([]byte, error) {
	target := windows.StringToUTF16Ptr(name)
	var entry *winCredential
	ok, _, err := credRead.Call(uintptr(unsafe.Pointer(target)), genericCredential, 0, uintptr(unsafe.Pointer(&entry)))
	if ok == 0 {
		if errors.Is(err, windows.ERROR_NOT_FOUND) {
			return nil, ErrNotFound
		}
		return nil, ErrVaultUnavailable
	}
	if entry == nil {
		return nil, ErrVaultUnavailable
	}
	defer func() { credFree.Call(uintptr(unsafe.Pointer(entry))) }()
	if entry.kind != genericCredential || entry.blobSize == 0 || entry.blobSize > maxBlob || entry.blob == nil {
		return nil, ErrCorrupt
	}
	data := unsafe.Slice(entry.blob, int(entry.blobSize))
	result := append([]byte(nil), data...)
	clear(data)
	return result, nil
}

func (windowsVault) replace(name string, data []byte) error {
	if len(data) == 0 || len(data) > maxBlob {
		return ErrInvalidProfile
	}
	entry := winCredential{
		kind: genericCredential, target: windows.StringToUTF16Ptr(name),
		blobSize: uint32(len(data)), blob: &data[0], persist: persistLocal,
	}
	ok, _, _ := credWrite.Call(uintptr(unsafe.Pointer(&entry)), 0)
	runtime.KeepAlive(entry)
	if ok == 0 {
		return ErrVaultUnavailable
	}
	return nil
}

func (windowsVault) delete(name string) error {
	target := windows.StringToUTF16Ptr(name)
	ok, _, err := credDelete.Call(uintptr(unsafe.Pointer(target)), genericCredential, 0)
	if ok == 0 && !errors.Is(err, windows.ERROR_NOT_FOUND) {
		return ErrVaultUnavailable
	}
	return nil
}

func openProfileMutex(name string) (windows.Handle, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, ErrLockUnavailable
	}
	sid := user.User.Sid.String()
	hash := sha256.Sum256([]byte(sid + ":" + name))
	nativeName := windows.StringToUTF16Ptr(fmt.Sprintf(`Global\Boba.Credentials.%x`, hash))
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + sid + ")(A;;GA;;;SY)")
	if err != nil {
		return 0, ErrLockUnavailable
	}
	attributes := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: descriptor}
	handle, err := windows.CreateMutex(&attributes, false, nativeName)
	if handle == 0 || (err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS)) {
		return 0, ErrLockUnavailable
	}
	return handle, nil
}

func windowsProfileLock(ctx context.Context, name string, update func() error) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	handle, err := openProfileMutex(name)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	// Win32 mutex ownership follows the native thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for ctx.Err() == nil {
		event, waitErr := windows.WaitForSingleObject(handle, 100)
		if waitErr != nil {
			return ErrLockUnavailable
		}
		switch event {
		case windows.WAIT_OBJECT_0, windows.WAIT_ABANDONED:
			defer func() {
				if windows.ReleaseMutex(handle) != nil {
					err = errors.Join(err, ErrLockUnavailable)
				}
			}()
			if err := ctx.Err(); err != nil {
				return err
			}
			// The caller reads the committed record inside update, even when
			// the previous process abandoned the mutex.
			return update()
		case uint32(windows.WAIT_TIMEOUT):
		default:
			return ErrLockUnavailable
		}
	}
	return ctx.Err()
}
