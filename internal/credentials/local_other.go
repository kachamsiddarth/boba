//go:build !windows

package credentials

// OpenLocal opens the operating system's protected credential storage.
func OpenLocal() (*Store, error) { return nil, ErrUnsupported }
