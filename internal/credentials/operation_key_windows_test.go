package credentials

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"boba/internal/authproto"
)

func TestWindowsOperationKeyDPAPIAndReopen(t *testing.T) {
	if os.Getenv("BOBA_TEST_WINDOWS_CREDENTIALS") != "1" {
		t.Skip("set BOBA_TEST_WINDOWS_CREDENTIALS=1 for native DPAPI and disposable vault entries")
	}
	ctx := context.Background()
	dpapi := windowsDPAPI{}
	plain := []byte("disposable DPAPI fixture")
	defer clear(plain)
	entropy := []byte("operation binding fixture")
	protected, err := dpapi.protect(plain, entropy)
	if err != nil || len(protected) == 0 || bytes.Contains(protected, plain) {
		t.Fatalf("native protection failed: %v", err)
	}
	defer clear(protected)
	opened, err := dpapi.unprotect(protected, entropy)
	defer clear(opened)
	if err != nil || !bytes.Equal(plain, opened) {
		t.Fatalf("native unprotection failed: %v", err)
	}
	if data, err := dpapi.unprotect(protected, []byte("another binding")); !errors.Is(err, ErrOperationProtection) || data != nil {
		t.Fatal("DPAPI opened ciphertext under the wrong binding")
	}
	s, err := OpenLocal()
	if err != nil {
		t.Fatal(err)
	}
	id := ProfileID{"github", "github.com/project-app", authproto.Random()}
	b, candidate := operationFixture(t, s, id)
	profile, err := s.Read(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Delete(ctx, id); err != nil {
			t.Errorf("could not delete disposable token profile: %v", err)
		}
		if err := s.keys.delete(profile.SigningKey); err != nil {
			t.Errorf("could not delete disposable signing key: %v", err)
		}
	})
	allow := func(Profile, error) bool { return true }
	t.Cleanup(func() {
		if err := s.DeleteOperationKey(ctx, b, allow); err != nil {
			t.Errorf("could not delete disposable operation key: %v", err)
		}
	})
	if err := s.CreateOperationKey(ctx, b, candidate); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	childCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestWindowsOperationKeyChild$")
	cmd.Env = append(os.Environ(), "BOBA_TEST_OPERATION_KEY_CHILD="+string(data))
	if err := cmd.Run(); err != nil {
		t.Fatalf("second Windows process could not load the persisted key: %v", err)
	}
	for range 2 {
		if err := s.DeleteOperationKey(ctx, b, allow); err != nil {
			t.Fatal(err)
		}
	}
	if exists, err := s.OperationKeyExists(ctx, b); err != nil || exists {
		t.Fatalf("native deletion did not remove entry: %v", err)
	}
}

func TestWindowsOperationKeyChild(t *testing.T) {
	data := os.Getenv("BOBA_TEST_OPERATION_KEY_CHILD")
	if data == "" {
		return
	}
	var binding OperationKeyBinding
	if err := json.Unmarshal([]byte(data), &binding); err != nil {
		t.Fatal("invalid test binding")
	}
	s, err := OpenLocal()
	if err != nil {
		t.Fatal(err)
	}
	key, err := s.LoadOperationKey(context.Background(), binding)
	if err != nil {
		t.Fatal(err)
	}
	if public, err := key.PublicKey(); err != nil || public != binding.RecipientPublic {
		t.Fatal("second Windows process read the wrong key")
	}
}
