//go:build !windows && !linux && !darwin

package credentials

import "context"

func WithDeviceProfileLock(context.Context, string, func() error) error { return ErrUnsupported }
