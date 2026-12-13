package credentials

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func nativeFixture(t *testing.T) (*Store, ProfileID, Profile) {
	t.Helper()
	if os.Getenv("BOBA_TEST_WINDOWS_CREDENTIALS") != "1" {
		t.Skip("set BOBA_TEST_WINDOWS_CREDENTIALS=1 to exercise disposable Windows vault and CNG entries")
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	id := ProfileID{"github", "test/native-credentials", hex.EncodeToString(random[:])}
	s, err := OpenLocal()
	if err != nil {
		t.Fatal(err)
	}
	p := setupProfile(t, s, id)
	t.Cleanup(func() {
		if err := s.WithProfile(context.Background(), id, func(e *Edit) error { e.Delete(); return nil }); err != nil {
			t.Errorf("could not clean up temporary profile: %v", err)
			return
		}
		if err := s.keys.delete(p.SigningKey); err != nil {
			t.Errorf("could not clean up temporary key: %v", err)
		}
	})
	return s, id, p
}

func TestWindowsCredentialVaultAndSigning(t *testing.T) {
	_, id, original := nativeFixture(t)
	ctx := context.Background()
	reopened, err := OpenLocal()
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Read(ctx, id)
	if err != nil || got.SigningKey != original.SigningKey || got.Generation != original.Generation ||
		got.AccessToken != original.AccessToken || got.RefreshToken != original.RefreshToken {
		t.Fatalf("Windows vault round trip failed: %v", err)
	}
	key, err := reopened.OpenSigningKey(ctx, got.SigningKey)
	if err != nil {
		t.Fatal(err)
	}
	public, err := key.PublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("Boba CNG test message"))
	signature, err := key.SignDigest(ctx, digest[:])
	if err != nil || !ecdsa.VerifyASN1(public, digest[:], signature) {
		t.Fatalf("CNG signature failed verification: %v", err)
	}
	if err := withSigningKey(got.SigningKey, func(handle uintptr) error {
		blobType := windows.StringToUTF16Ptr("ECCPRIVATEBLOB")
		var size uint32
		status, _, _ := ncryptExport.Call(handle, 0, uintptr(unsafe.Pointer(blobType)), 0, 0, 0,
			uintptr(unsafe.Pointer(&size)), ncryptSilentFlag)
		if status == 0 {
			return errors.New("CNG allowed querying a private key export")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	shared := id
	shared.Name += "-shared"
	if err := reopened.WithProfile(ctx, shared, func(edit *Edit) error { edit.Replace(got); return nil }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Delete(ctx, shared); err != nil {
			t.Errorf("remove shared test profile: %v", err)
		}
	})
	if err := reopened.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Read(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("profile was not deleted: %v", err)
	}
	if _, err := reopened.OpenSigningKey(ctx, got.SigningKey); err != nil {
		t.Fatalf("profile deletion removed the independently managed key: %v", err)
	}
	if saved, err := reopened.Read(ctx, shared); err != nil || saved.SigningKey != got.SigningKey {
		t.Fatalf("disconnect affected a profile sharing the signing key: %v", err)
	}
	if err := reopened.keys.delete(got.SigningKey); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.OpenSigningKey(ctx, got.SigningKey); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("native missing key was not classified: %v", err)
	}
}

func TestWindowsProfileLockCancellation(t *testing.T) {
	s, id, _ := nativeFixture(t)
	held, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- s.WithProfile(context.Background(), id, func(*Edit) error {
			close(held)
			<-release
			return nil
		})
	}()
	defer close(release)
	select {
	case <-held:
	case err := <-finished:
		t.Fatalf("could not hold profile lock: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for test lock holder")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	err := s.WithProfile(ctx, id, func(*Edit) error {
		t.Error("waiting process entered a locked profile")
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cancellable lock wait, got %v", err)
	}
}

func TestWindowsAbandonedMutexRereadsProfile(t *testing.T) {
	s, id, original := nativeFixture(t)
	name, err := target(id)
	if err != nil {
		t.Fatal(err)
	}
	// Retain an open handle while the child exits so the named mutex object
	// survives and the next waiter observes WAIT_ABANDONED.
	handle, err := openProfileMutex(name)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsAbandonMutexHelper$")
	cmd.Env = []string{"SYSTEMROOT=" + os.Getenv("SYSTEMROOT"), "BOBA_TEST_ABANDON_PROFILE=" + id.Name}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Run(); err != nil {
		t.Fatalf("child failed to exercise abandonment: %v", err)
	}
	if err := s.WithProfile(ctx, id, func(edit *Edit) error {
		current, err := edit.Current()
		if err != nil {
			return err
		}
		if current.Generation != original.Generation+1 {
			t.Fatal("reader missed profile committed by the process that abandoned the mutex")
		}
		current.Generation++
		edit.Replace(current)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if final, err := s.Read(ctx, id); err != nil || final.Generation != original.Generation+2 {
		t.Fatalf("post-abandonment replacement did not commit: %v", err)
	}
}

func TestWindowsAbandonMutexHelper(t *testing.T) {
	profile := os.Getenv("BOBA_TEST_ABANDON_PROFILE")
	if profile == "" {
		t.Skip("subprocess helper")
	}
	if !keyPattern.MatchString(profile) {
		t.Fatal("invalid disposable profile name")
	}
	name, err := target(ProfileID{"github", "test/native-credentials", profile})
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenLocal()
	if err != nil {
		t.Fatal(err)
	}
	err = s.lock(context.Background(), name, func() error {
		current, err := s.read(name)
		if err != nil {
			return err
		}
		current.Generation++
		data, err := encodeProfile(current)
		if err != nil {
			return err
		}
		if err := s.vault.replace(name, data); err != nil {
			return err
		}
		clear(data)
		os.Exit(0) // Intentionally exit while owning the native mutex.
		return nil
	})
	t.Fatalf("mutex helper did not abandon its mutex: %v", err)
}
