//go:build windows

package infra

import "path/filepath"

// chownIfSupported is a documented no-op on Windows, which has no POSIX
// ownership.
//
// This is not a silent degradation: the only deployment target that matters is a
// Linux VPS, and Windows exists here purely as a developer/test environment. The
// POSIX behaviour is compiled into the Linux binary and is exercised by the
// cross-compiled build in CI.
func chownIfSupported(_ string, _, _ int) error {
	return nil
}

// joinPath joins a directory and a child name with the platform separator.
func joinPath(dir, name string) string {
	return filepath.Join(dir, name)
}
