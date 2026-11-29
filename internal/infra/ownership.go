package infra

// Shared filesystem helpers used by world.go and plugins.go.
//
// They live in their own file for one reason: the itzg/minecraft-server image
// runs as root, chowns /data, then drops to UID/GID 1000. Anything mcbox writes
// into a bind-mounted ./data as the *host* user therefore appears in the
// container with the wrong owner, and the server then fails to write world files
// with a permission error that is extremely hard to trace back to its cause.
// Every path mcbox creates under ./data must be handed to the same UID/GID the
// container runs as.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// AlignOwnership recursively sets the owner of root and everything beneath it to
// uid/gid.
//
// Behaviour:
//   - uid and gid must both be positive; (0, 0) means "leave ownership alone",
//     which is what a root deployment wants and what a non-root developer gets
//     on Windows, where chown does not exist.
//   - On an OS without POSIX ownership (Windows) this is a documented no-op, so
//     that the same code path works on a developer laptop.
//   - Directories are chowned last, after their contents, so a chmod caused by
//     the ownership change cannot lock a still-to-be-visited child out.
//
// A failure to chown is returned as an error, never ignored: a half-reowned
// world directory is exactly the state that produces a server that boots and
// then dies on its first chunk save.
func AlignOwnership(root string, uid, gid int) error {
	if uid == 0 && gid == 0 {
		return nil
	}
	if uid < 0 || gid < 0 {
		return fmt.Errorf("aligning ownership of %s: uid %d and gid %d must not be negative", root, uid, gid)
	}

	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("aligning ownership of %s: %w", root, err)
	}
	if !info.IsDir() {
		if err := chownIfSupported(root, uid, gid); err != nil {
			return err
		}
		return nil
	}

	var dirs []string
	walkErr := walkFiles(root, func(path string, entry fs.DirEntry) error {
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		// Never chown through a symlink: os.Chown follows links, so a link planted
		// inside ./data that points at /etc could hand a container user ownership
		// of a path outside the tree. Archive extraction already rejects links,
		// but a world restored from a hand-made backup could still carry one.
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		return chownIfSupported(path, uid, gid)
	})
	if walkErr != nil {
		return walkErr
	}

	// Deepest-first: a child directory is always chowned before its parent.
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := chownIfSupported(dirs[i], uid, gid); err != nil {
			return err
		}
	}
	return nil
}

// EnsureDir creates dir (and any missing parent) with mode, and reports whether
// it was created.
func EnsureDir(dir string, mode os.FileMode) (created bool, err error) {
	info, statErr := os.Stat(dir)
	if statErr == nil {
		if !info.IsDir() {
			return false, fmt.Errorf("creating directory %s: a file with that name already exists", dir)
		}
		return false, nil
	}
	if !errors.Is(statErr, fs.ErrNotExist) {
		return false, fmt.Errorf("inspecting %s: %w", dir, statErr)
	}
	if mkErr := os.MkdirAll(dir, mode); mkErr != nil {
		return false, fmt.Errorf("creating directory %s: %w (check that the parent is writable)", dir, mkErr)
	}
	return true, nil
}

// DirSizeBytes reports the total size of the regular files under root.
//
// Symbolic links are skipped entirely, for two reasons:
//
//  1. Correctness. `DirEntry.Info()` returns the Lstat of the entry, so a symlink
//     contributes the length of its target *path*, not the size of anything the
//     tree actually contains. Counting it inflates the reported world size and,
//     worse, inflates the decompression-bomb quota that ImportWorldZip checks
//     against this figure.
//  2. Safety. A link pointing outside the tree must never contribute to a total
//     that a caller uses to decide whether an archive is too large.
//
// This matches walkFiles, which does not traverse links either: the size of a
// tree and the set of files a walk visits must agree, or the quota check silently
// disagrees with the extraction it is guarding.
func DirSizeBytes(root string) (int64, error) {
	var total int64
	err := walkFiles(root, func(_ string, entry fs.DirEntry) error {
		if entry.IsDir() {
			return nil
		}
		// A symlink is reported by ReadDir with Type()&ModeSymlink set; skip it
		// before asking for Info(), which would return the link's own Lstat size.
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspecting %s: %w", entry.Name(), err)
		}
		if !info.Mode().IsRegular() {
			// Sockets, devices, FIFOs and other non-regular entries have no
			// meaningful "size" for this purpose.
			return nil
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

// walkFiles visits root and every entry beneath it without following symbolic
// links. The visitor receives the full path and the directory entry.
//
// Symlinked files are passed to the visitor as non-directories but are never
// traversed, which is what keeps ownership alignment and size accounting inside
// the tree even when an archive extracted a link pointing elsewhere.
func walkFiles(root string, visit func(path string, entry fs.DirEntry) error) error {
	return walkDirNoLinks(root, visit)
}

// walkDirNoLinks is the recursive worker behind walkFiles.
func walkDirNoLinks(root string, visit func(path string, entry fs.DirEntry) error) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("reading directory %s: %w", root, err)
	}
	for _, entry := range entries {
		path := joinPath(root, entry.Name())
		if err := visit(path, entry); err != nil {
			return err
		}
		if entry.IsDir() {
			if err := walkDirNoLinks(path, visit); err != nil {
				return err
			}
		}
	}
	return nil
}
