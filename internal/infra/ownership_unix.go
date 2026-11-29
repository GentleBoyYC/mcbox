//go:build !windows

package infra

import (
	"fmt"
	"os"
	"path/filepath"
)

// chownIfSupported changes the ownership of path to uid/gid.
//
// This build sees the real POSIX implementation. Callers get a real error when
// the chown fails, because a container that cannot write its own world directory
// is the exact failure this project exists to prevent.
func chownIfSupported(path string, uid, gid int) error {
	if err := os.Chown(path, uid, gid); err != nil {
		return fmt.Errorf("setting ownership of %s to %d:%d: %w (is mcbox running as root? "+
			"chown to another UID requires privileges)", path, uid, gid, err)
	}
	return nil
}

// joinPath joins a directory and a child name with the platform separator.
func joinPath(dir, name string) string {
	return filepath.Join(dir, name)
}
