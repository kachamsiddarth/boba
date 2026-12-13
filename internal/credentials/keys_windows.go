package credentials

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/asn1"
	"encoding/binary"
	"math/big"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	ncryptSilentFlag     = 0x40
	ncryptSigning        = 0x2
	nteBadKeyset         = 0x80090016
	nteNotFound          = 0x80090011
	ecdsaPublicP256Magic = 0x31534345 // ECS1
)

type windowsKeys struct{}

var (
	ncrypt             = windows.NewLazySystemDLL("ncrypt.dll")
	ncryptOpenProvider = ncrypt.NewProc("NCryptOpenStorageProvider")
	ncryptCreateKey    = ncrypt.NewProc("NCryptCreatePersistedKey")
	ncryptOpenKey      = ncrypt.NewProc("NCryptOpenKey")
	ncryptSetProperty  = ncrypt.NewProc("NCryptSetProperty")
	ncryptGetProperty  = ncrypt.NewProc("NCryptGetProperty")
	ncryptFinalizeKey  = ncrypt.NewProc("NCryptFinalizeKey")
	ncryptFree         = ncrypt.NewProc("NCryptFreeObject")
	ncryptDelete       = ncrypt.NewProc("NCryptDeleteKey")
	ncryptExport       = ncrypt.NewProc("NCryptExportKey")
	ncryptSign         = ncrypt.NewProc("NCryptSignHash")
)

func storageProvider() (uintptr, error) {
	name := windows.StringToUTF16Ptr("Microsoft Software Key Storage Provider")
	var handle uintptr
	status, _, _ := ncryptOpenProvider.Call(uintptr(unsafe.Pointer(&handle)), uintptr(unsafe.Pointer(name)), 0)
	return handle, keyStatus(status)
}

func keyStatus(status uintptr) error {
	switch uint32(status) {
	case 0:
		return nil
	case nteBadKeyset, nteNotFound:
		return ErrKeyNotFound
	default:
		return ErrKeyUnavailable
	}
}

func nativeKeyName(ref KeyRef) *uint16 {
	return windows.StringToUTF16Ptr("Boba.Auth.P256." + string(ref))
}

func (windowsKeys) create(ref KeyRef) error {
	provider, err := storageProvider()
	if err != nil {
		return err
	}
	defer ncryptFree.Call(provider)
	algorithm := windows.StringToUTF16Ptr("ECDSA_P256")
	name := nativeKeyName(ref)
	var key uintptr
	status, _, _ := ncryptCreateKey.Call(provider, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(algorithm)), uintptr(unsafe.Pointer(name)), 0, 0)
	if err := keyStatus(status); err != nil {
		return err
	}
	defer ncryptFree.Call(key)
	if err := setKeyDWORD(key, "Export Policy", 0); err != nil {
		return err
	}
	if err := setKeyDWORD(key, "Key Usage", ncryptSigning); err != nil {
		return err
	}
	status, _, _ = ncryptFinalizeKey.Call(key, ncryptSilentFlag)
	return keyStatus(status)
}

func setKeyDWORD(key uintptr, property string, value uint32) error {
	name := windows.StringToUTF16Ptr(property)
	status, _, _ := ncryptSetProperty.Call(key, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&value)), 4, ncryptSilentFlag)
	return keyStatus(status)
}

func keyDWORD(key uintptr, property string) (uint32, error) {
	name := windows.StringToUTF16Ptr(property)
	var value, size uint32
	status, _, _ := ncryptGetProperty.Call(key, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&value)), 4, uintptr(unsafe.Pointer(&size)), ncryptSilentFlag)
	if status != 0 || size != 4 {
		return 0, ErrKeyUnavailable
	}
	return value, nil
}

func openNativeKey(provider uintptr, ref KeyRef) (uintptr, error) {
	name := nativeKeyName(ref)
	var key uintptr
	status, _, _ := ncryptOpenKey.Call(provider, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(name)), 0, ncryptSilentFlag)
	return key, keyStatus(status)
}

func withSigningKey(ref KeyRef, use func(uintptr) error) error {
	provider, err := storageProvider()
	if err != nil {
		return err
	}
	defer ncryptFree.Call(provider)
	key, err := openNativeKey(provider, ref)
	if err != nil {
		return err
	}
	defer ncryptFree.Call(key)
	policy, err := keyDWORD(key, "Export Policy")
	if err != nil || policy != 0 {
		return ErrKeyUnavailable
	}
	usage, err := keyDWORD(key, "Key Usage")
	if err != nil || usage != ncryptSigning {
		return ErrKeyUnavailable
	}
	return use(key)
}

func exportPublicKey(key uintptr) (*ecdsa.PublicKey, error) {
	blobType := windows.StringToUTF16Ptr("ECCPUBLICBLOB")
	var blob [72]byte
	var size uint32
	status, _, _ := ncryptExport.Call(key, 0, uintptr(unsafe.Pointer(blobType)), 0,
		uintptr(unsafe.Pointer(&blob[0])), uintptr(len(blob)), uintptr(unsafe.Pointer(&size)), ncryptSilentFlag)
	if status != 0 || size != uint32(len(blob)) || binary.LittleEndian.Uint32(blob[:4]) != ecdsaPublicP256Magic ||
		binary.LittleEndian.Uint32(blob[4:8]) != 32 {
		return nil, ErrKeyUnavailable
	}
	curve := elliptic.P256()
	x, y := new(big.Int).SetBytes(blob[8:40]), new(big.Int).SetBytes(blob[40:])
	if !curve.IsOnCurve(x, y) {
		return nil, ErrKeyUnavailable
	}
	return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, nil
}

func (windowsKeys) public(ref KeyRef) (public *ecdsa.PublicKey, err error) {
	err = withSigningKey(ref, func(key uintptr) error {
		public, err = exportPublicKey(key)
		return err
	})
	return public, err
}

func (windowsKeys) sign(ref KeyRef, digest []byte) (der []byte, err error) {
	err = withSigningKey(ref, func(key uintptr) error {
		if _, err := exportPublicKey(key); err != nil {
			return err
		}
		var signature [64]byte
		var size uint32
		status, _, _ := ncryptSign.Call(key, 0, uintptr(unsafe.Pointer(&digest[0])), uintptr(len(digest)),
			uintptr(unsafe.Pointer(&signature[0])), uintptr(len(signature)), uintptr(unsafe.Pointer(&size)), ncryptSilentFlag)
		if status != 0 || size != uint32(len(signature)) {
			return ErrKeyUnavailable
		}
		der, err = asn1.Marshal(struct{ R, S *big.Int }{
			new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:]),
		})
		return err
	})
	return der, err
}

func (windowsKeys) delete(ref KeyRef) error {
	provider, err := storageProvider()
	if err != nil {
		return err
	}
	defer ncryptFree.Call(provider)
	key, err := openNativeKey(provider, ref)
	if err == ErrKeyNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	// NCryptDeleteKey releases the key handle on success.
	status, _, _ := ncryptDelete.Call(key, ncryptSilentFlag)
	if status != 0 {
		ncryptFree.Call(key)
	}
	return keyStatus(status)
}
