package credentials

import "context"

func WithDeviceProfileLock(ctx context.Context, key string, run func() error) error {
	return windowsProfileLock(ctx, "github-device-v1/"+key, run)
}
