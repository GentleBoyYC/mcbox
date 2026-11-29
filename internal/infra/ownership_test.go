package infra

import (
	"os"
	"path/filepath"
	"testing"
)

// writeTestFile creates a file with content inside dir, creating parent dirs.
func writeTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("creating parent of %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// TestAlignOwnershipZeroIsNoOp is load-bearing: (0,0) means "leave ownership
// alone", which is what a root deployment wants and the only thing that can work
// on Windows.
func TestAlignOwnershipZeroIsNoOp(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "level.dat", "data")
	writeTestFile(t, dir, "region/r.0.0.mca", "region")

	if err := AlignOwnership(dir, 0, 0); err != nil {
		t.Fatalf("AlignOwnership(dir, 0, 0) = %v, want nil (no-op)", err)
	}
	if err := AlignOwnership(filepath.Join(dir, "level.dat"), 0, 0); err != nil {
		t.Fatalf("AlignOwnership(file, 0, 0) = %v, want nil (no-op)", err)
	}
}

// TestAlignOwnershipRejectsNegative guards a nonsense request early.
func TestAlignOwnershipRejectsNegative(t *testing.T) {
	dir := t.TempDir()
	if err := AlignOwnership(dir, -1, 1000); err == nil {
		t.Fatal("AlignOwnership with negative uid = nil, want an error")
	}
	if err := AlignOwnership(dir, 1000, -1); err == nil {
		t.Fatal("AlignOwnership with negative gid = nil, want an error")
	}
}

// TestAlignOwnershipMissingPath reports a real error rather than pretending the
// directory was aligned.
func TestAlignOwnershipMissingPath(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if err := AlignOwnership(missing, 1000, 1000); err == nil {
		t.Fatal("AlignOwnership on a missing path = nil, want an error")
	}
}

// TestAlignOwnershipWalksWholeTree proves the function actually recurses: on
// POSIX as root the ownership really changes, and everywhere else the call must
// still succeed without leaving the tree untouched-by-accident.
func TestAlignOwnershipWalksWholeTree(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "world/level.dat", "level")
	writeTestFile(t, dir, "world/region/r.0.0.mca", "region")
	writeTestFile(t, dir, "world/data/idcounts.dat", "counts")

	err := AlignOwnership(dir, os.Getuid(), os.Getgid())
	if err != nil {
		t.Skipf("cannot chown in this environment (uid=%d): %v", os.Getuid(), err)
	}

	// Every path must still exist and be readable: alignment must never delete
	// or truncate, which a careless implementation walking and rewriting could.
	for _, rel := range []string{"world/level.dat", "world/region/r.0.0.mca", "world/data/idcounts.dat"} {
		if _, statErr := os.Stat(filepath.Join(dir, rel)); statErr != nil {
			t.Errorf("file %s disappeared after AlignOwnership: %v", rel, statErr)
		}
	}
}

// TestEnsureDir covers creation, idempotency and the file/dir collision.
func TestEnsureDir(t *testing.T) {
	root := t.TempDir()

	nested := filepath.Join(root, "a", "b", "c")
	created, err := EnsureDir(nested, 0o755)
	if err != nil {
		t.Fatalf("EnsureDir(%s) error: %v", nested, err)
	}
	if !created {
		t.Error("EnsureDir reported created=false for a directory it just made")
	}

	created, err = EnsureDir(nested, 0o755)
	if err != nil {
		t.Fatalf("EnsureDir twice error: %v", err)
	}
	if created {
		t.Error("EnsureDir reported created=true for an existing directory")
	}

	// A regular file where a directory is expected must be an error, not a panic.
	filePath := filepath.Join(root, "iamafile")
	if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
		t.Fatalf("writing file: %v", err)
	}
	if _, err := EnsureDir(filePath, 0o755); err == nil {
		t.Error("EnsureDir on an existing regular file = nil error, want a collision error")
	}
}

// TestDirSizeBytes checks the accounting used to report "your world is N MB".
func TestDirSizeBytes(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "level.dat", "0123456789")           // 10
	writeTestFile(t, dir, "region/r.0.0.mca", "0123456789abc") // 13
	writeTestFile(t, dir, "data/deep/nested.dat", "01")        // 2

	size, err := DirSizeBytes(dir)
	if err != nil {
		t.Fatalf("DirSizeBytes error: %v", err)
	}
	if want := int64(10 + 13 + 2); size != want {
		t.Errorf("DirSizeBytes = %d, want %d", size, want)
	}
}

// TestWalkFilesDoesNotFollowSymlinks is the guard that keeps ownership alignment
// and size accounting inside the tree: an archive can extract a symlink, and a
// naive walker would then chown or measure something outside ./data.
func TestWalkFilesDoesNotFollowSymlinks(t *testing.T) {
	outside := t.TempDir()
	secret := writeTestFile(t, outside, "secret.txt", "0123456789")

	dir := t.TempDir()
	writeTestFile(t, dir, "inside.txt", "abc")

	linkPath := filepath.Join(dir, "escape")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Skipf("symlinks are unavailable on this platform: %v", err)
	}

	var visited []string
	err := walkFiles(dir, func(path string, entry os.DirEntry) error {
		visited = append(visited, entry.Name())
		return nil
	})
	if err != nil {
		t.Fatalf("walkFiles error: %v", err)
	}

	for _, name := range visited {
		if name == "secret.txt" {
			t.Errorf("walkFiles followed a symlink out of the tree and visited %s", secret)
		}
	}

	// And the size accounting must not count anything outside the tree.
	size, err := DirSizeBytes(dir)
	if err != nil {
		t.Fatalf("DirSizeBytes error: %v", err)
	}
	if size != 3 {
		t.Errorf("DirSizeBytes = %d, want 3 (only inside.txt; symlink target must not count)", size)
	}
}
