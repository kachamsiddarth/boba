//go:build linux || darwin

package credentials

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func WithDeviceProfileLock(ctx context.Context, key string, run func() error) error {
	root, err := os.UserConfigDir()
	if err != nil {
		return ErrLockUnavailable
	}
	dir := filepath.Join(root, "boba", "github-device-locks")
	if os.MkdirAll(dir, 0700) != nil {
		return ErrLockUnavailable
	}
	f, err := os.OpenFile(filepath.Join(dir, key+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return ErrLockUnavailable
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return run()
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return ErrLockUnavailable
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
