//go:build !windows

package main

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"time"
)

func openBrowser(ctx context.Context, target string) error {
	var launcher string
	switch runtime.GOOS {
	case "darwin":
		launcher = "open"
	case "linux":
		launcher = "xdg-open"
	default:
		return errors.New("default browser launch unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, launcher, target).Run(); err != nil {
		return errors.New("default browser launch failed")
	}
	return nil
}
