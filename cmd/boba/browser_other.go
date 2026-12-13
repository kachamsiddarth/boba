//go:build !windows

package main

import (
	"context"

	"boba/internal/credentials"
)

func openBrowser(context.Context, string) error { return credentials.ErrUnsupported }
