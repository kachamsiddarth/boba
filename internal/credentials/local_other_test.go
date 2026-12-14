//go:build !windows

package credentials

import (
	"context"
	"errors"
	"testing"
)

func TestUnsupportedPlatform(t *testing.T) {
	if store, err := OpenLocal(); store != nil || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unsupported platform did not fail closed: %v", err)
	}
	var store *Store
	if _, err := store.NewOperationKey(); !errors.Is(err, ErrUnsupported) {
		t.Fatal("operation keys must fail closed")
	}
	if _, err := store.OperationKeyExists(context.Background(), OperationKeyBinding{}); !errors.Is(err, ErrUnsupported) {
		t.Fatal("operation keys must fail closed")
	}
}
