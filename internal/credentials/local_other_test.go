//go:build !windows

package credentials

import (
	"errors"
	"testing"
)

func TestUnsupportedPlatform(t *testing.T) {
	if store, err := OpenLocal(); store != nil || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unsupported platform did not fail closed: %v", err)
	}
}
