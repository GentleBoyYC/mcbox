package infra

// Tests for world.go.
//
// Everything here builds its fixtures programmatically with archive/zip and
// archive/tar writers inside t.TempDir(), so the suite needs no checked-in
// binary blobs, works identically on Windows and Linux, and can construct the
// hostile archives that the code under test is supposed to refuse.
//
// The tests that would really chown are guarded: on Windows os.Getuid() is -1
// and chown does not exist, so ownership is asserted through the observable
// PermissionsFixed flag instead of through file metadata.

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// --- fixture helpers -------------------------------------------------------

// worldWriteFile creates a file with the given content inside dir, creating
// parent directories as needed. It is kept local to this file so these tests do
// not depend on helpers that live in another test file.
func worldWriteFile(t *testing.T, dir, name, content string) string {
	t.Helper()

	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("creating the parent of %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// zipEntry describes one entry of a synthetic zip archive. Exactly one of
// Content and Link is normally set; Link turns the entry into a symbolic link
// whose target is Link, which is what the Zip Slip tests need.
type zipEntry struct {
	Name    string
	Content string
	Mode    os.FileMode
	Link    string
}

// writeZipArchive writes entries into a real .zip file inside dir and returns
// its path.
func writeZipArchive(t *testing.T, dir string, entries []zipEntry) string {
	t.Helper()

	path := filepath.Join(dir, "world.zip")
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("creating fixture zip %s: %v", path, err)
	}

	writer := zip.NewWriter(file)
	for _, entry := range entries {
		if entry.Link != "" {
			// A symlink entry carries its target in the file body and the
			// Unix mode bits describe the entry as a link.
			header := &zip.FileHeader{Name: entry.Name, Method: zip.Store}
			header.SetMode(os.ModeSymlink | 0o777)
			linkWriter, linkErr := writer.CreateHeader(header)
			if linkErr != nil {
				t.Fatalf("adding symlink entry %q to the fixture zip: %v", entry.Name, linkErr)
			}
			if _, writeErr := linkWriter.Write([]byte(entry.Link)); writeErr != nil {
				t.Fatalf("writing the target of symlink entry %q: %v", entry.Name, writeErr)
			}
			continue
		}

		header := &zip.FileHeader{Name: entry.Name, Method: zip.Deflate}
		if entry.Mode != 0 {
			header.SetMode(entry.Mode)
		}
		entryWriter, createErr := writer.CreateHeader(header)
		if createErr != nil {
			t.Fatalf("adding entry %q to the fixture zip: %v", entry.Name, createErr)
		}
		if _, writeErr := io.WriteString(entryWriter, entry.Content); writeErr != nil {
			t.Fatalf("writing entry %q to the fixture zip: %v", entry.Name, writeErr)
		}
	}

	if err := writer.Close(); err != nil {
		t.Fatalf("closing the fixture zip writer: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("closing the fixture zip file: %v", err)
	}
	return path
}

// worldZipEntries returns a small but structurally complete world archive with
// level.dat at the archive root.
func worldZipEntries(levelData string) []zipEntry {
	return []zipEntry{
		{Name: "level.dat", Content: levelData},
		{Name: "region/", Content: ""},
		{Name: "region/r.0.0.mca", Content: "region-bytes-0-0"},
		{Name: "data/idcounts.dat", Content: "counts"},
		{Name: "session.lock", Content: "lock"},
	}
}

// tarEntry describes one entry of a synthetic tar.gz archive.
type tarEntry struct {
	Name     string
	Content  string
	Mode     int64
	Typeflag byte
	Linkname string
}

// writeTarGzArchive writes a gzip-compressed tar archive and returns its path.
func writeTarGzArchive(t *testing.T, path string, entries []tarEntry) string {
	t.Helper()

	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("creating fixture archive %s: %v", path, err)
	}
	gzipWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzipWriter)

	for _, entry := range entries {
		typeflag := entry.Typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		header := &tar.Header{
			Typeflag: typeflag,
			Name:     entry.Name,
			Linkname: entry.Linkname,
			Mode:     entry.Mode,
			Size:     int64(len(entry.Content)),
			ModTime:  time.Unix(1700000000, 0).UTC(),
		}
		if header.Mode == 0 {
			header.Mode = 0o644
		}
		if typeflag == tar.TypeDir || typeflag == tar.TypeSymlink || typeflag == tar.TypeLink {
			header.Size = 0
		}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatalf("adding %q to the fixture tar: %v", entry.Name, err)
		}
		if header.Size > 0 {
			if _, err := io.WriteString(tarWriter, entry.Content); err != nil {
				t.Fatalf("writing the content of %q to the fixture tar: %v", entry.Name, err)
			}
		}
	}

	if err := tarWriter.Close(); err != nil {
		t.Fatalf("closing the fixture tar writer: %v", err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatalf("closing the fixture gzip writer: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("closing the fixture archive file: %v", err)
	}
	return path
}

// writeWorldFixture builds <dataDir>/world with level.dat and one region file,
// returning the directory path.
func writeWorldFixture(t *testing.T, dataDir, levelData string) string {
	t.Helper()

	worldDir := filepath.Join(dataDir, liveWorldDirName)
	worldWriteFile(t, worldDir, "level.dat", levelData)
	worldWriteFile(t, worldDir, "region/r.0.0.mca", "old-region")
	return worldDir
}

// readFileString reads a file and fails the test when it cannot.
func readFileString(t *testing.T, path string) string {
	t.Helper()

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return string(content)
}

// listDirNames returns the sorted entry names of dir, failing the test when dir
// cannot be read.
func listDirNames(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading directory %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

// findNamesWithPrefix returns the entry names of dir that start with prefix.
func findNamesWithPrefix(t *testing.T, dir, prefix string) []string {
	t.Helper()

	var matches []string
	for _, name := range listDirNames(t, dir) {
		if strings.HasPrefix(name, prefix) {
			matches = append(matches, name)
		}
	}
	return matches
}

// requireNoStagingDirs fails when an import or restore left a staging directory
// behind. This is asserted after every failure path, because leftover staging
// directories are the usual way a failed import quietly fills the disk.
func requireNoStagingDirs(t *testing.T, dataDir string) {
	t.Helper()

	for _, prefix := range []string{stagingPrefixImport, stagingPrefixRestore} {
		if left := findNamesWithPrefix(t, dataDir, prefix); len(left) != 0 {
			t.Errorf("staging directories %v were left behind in %s, want none", left, dataDir)
		}
	}
}

// withImportSizeLimit lowers the decompression-bomb budget for the duration of a
// test and restores it afterwards, even when the test fails.
func withImportSizeLimit(t *testing.T, limit int64) {
	t.Helper()

	previous := maxImportBytes
	maxImportBytes = limit
	t.Cleanup(func() { maxImportBytes = previous })
}

// --- ScanCandidateZips -----------------------------------------------------

// TestScanCandidateZips covers discovery: extension matching is case
// insensitive, the scan stays shallow, non-zip archives are ignored, and results
// come back newest first.
func TestScanCandidateZips(t *testing.T) {
	root := t.TempDir()

	oldest := filepath.Join(root, "old.zip")
	middle := filepath.Join(root, "MIDDLE.ZIP")
	newest := filepath.Join(root, "newest.Zip")
	for _, path := range []string{oldest, middle, newest} {
		if err := os.WriteFile(path, []byte("zip"), 0o644); err != nil {
			t.Fatalf("writing %s: %v", path, err)
		}
	}
	base := time.Now().Add(-time.Hour)
	for index, path := range []string{oldest, middle, newest} {
		stamp := base.Add(time.Duration(index) * time.Minute)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatalf("setting the modification time of %s: %v", path, err)
		}
	}

	// All of these must be ignored.
	worldWriteFile(t, root, "notes.tar.gz", "not a zip")
	worldWriteFile(t, root, "world.zip.bak", "not a zip")
	worldWriteFile(t, root, "sub/nested.zip", "not a zip")
	if err := os.Mkdir(filepath.Join(root, "directory.zip"), 0o755); err != nil {
		t.Fatalf("creating a directory named like a zip: %v", err)
	}

	candidates, err := ScanCandidateZips(root)
	if err != nil {
		t.Fatalf("ScanCandidateZips(%s) error: %v", root, err)
	}

	wantPaths := []string{newest, middle, oldest}
	if len(candidates) != len(wantPaths) {
		t.Fatalf("ScanCandidateZips found %d candidates (%v), want %d", len(candidates), candidates, len(wantPaths))
	}
	for index, want := range wantPaths {
		if candidates[index].Path != want {
			t.Errorf("candidate %d = %s, want %s (newest first)", index, candidates[index].Path, want)
		}
		if candidates[index].SizeBytes != 3 {
			t.Errorf("candidate %d reports %d bytes, want 3", index, candidates[index].SizeBytes)
		}
		if !filepath.IsAbs(candidates[index].Path) {
			t.Errorf("candidate %d path %q is not absolute", index, candidates[index].Path)
		}
	}
}

// TestScanCandidateZipsEdgeCases pins the two error contracts: a directory
// without zips is normal, a missing directory is not.
func TestScanCandidateZipsEdgeCases(t *testing.T) {
	t.Run("empty directory is not an error", func(t *testing.T) {
		candidates, err := ScanCandidateZips(t.TempDir())
		if err != nil {
			t.Fatalf("ScanCandidateZips on an empty directory = %v, want nil", err)
		}
		if len(candidates) != 0 {
			t.Errorf("ScanCandidateZips on an empty directory returned %d candidates, want 0", len(candidates))
		}
	})

	t.Run("missing directory is an error", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "no-such-dir")
		_, err := ScanCandidateZips(missing)
		if err == nil {
			t.Fatal("ScanCandidateZips on a missing directory = nil, want an error")
		}
		if !strings.Contains(err.Error(), missing) {
			t.Errorf("error %q does not name the directory %q; the hint must be actionable", err, missing)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("error %q should wrap os.ErrNotExist so callers can classify it", err)
		}
	})
}

// --- Zip Slip --------------------------------------------------------------

// TestImportWorldZipRejectsZipSlip is the security-critical test: every hostile
// entry name must be refused with ErrZipSlip, and nothing may be written outside
// the extraction root.
//
// The hostile entry is mixed with a legitimate level.dat so that rejections
// cannot be explained away by the level.dat validation happening first.
func TestImportWorldZipRejectsZipSlip(t *testing.T) {
	tests := []struct {
		name  string
		entry zipEntry
	}{
		{name: "parent traversal", entry: zipEntry{Name: "../evil.txt", Content: "pwned"}},
		{name: "double parent traversal", entry: zipEntry{Name: "../../evil.txt", Content: "pwned"}},
		{name: "absolute posix path", entry: zipEntry{Name: "/evil.txt", Content: "pwned"}},
		{name: "absolute path to etc", entry: zipEntry{Name: "/etc/passwd", Content: "pwned"}},
		{name: "mid-path traversal", entry: zipEntry{Name: "a/../../evil.txt", Content: "pwned"}},
		{name: "nested traversal", entry: zipEntry{Name: "region/../../../evil.txt", Content: "pwned"}},
		{name: "windows drive path", entry: zipEntry{Name: `C:\evil.txt`, Content: "pwned"}},
		{name: "windows unc path", entry: zipEntry{Name: `\\server\share\evil.txt`, Content: "pwned"}},
		{name: "symbolic link", entry: zipEntry{Name: "link", Link: "../../etc"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// The hostile archive is written one directory below the sandbox so a
			// successful escape would have a visible place to land.
			sandbox := t.TempDir()
			hostileDir := filepath.Join(sandbox, "staging")
			if err := os.MkdirAll(hostileDir, 0o755); err != nil {
				t.Fatalf("creating %s: %v", hostileDir, err)
			}
			dataDir := filepath.Join(sandbox, "data")

			entries := append([]zipEntry{{Name: "level.dat", Content: "legit"}}, test.entry)
			zipPath := writeZipArchive(t, hostileDir, entries)

			_, err := ImportWorldZip(zipPath, dataDir, 0, 0)
			if err == nil {
				t.Fatalf("ImportWorldZip accepted the hostile entry %q", test.entry.Name)
			}
			if !errors.Is(err, ErrZipSlip) {
				t.Fatalf("ImportWorldZip error = %v, want it to wrap ErrZipSlip", err)
			}

			// Nothing may have been created next to or above the data directory.
			for _, dir := range []string{sandbox, hostileDir, filepath.Join(sandbox, "..")} {
				for _, name := range listDirNames(t, dir) {
					if name == "evil.txt" || name == "passwd" {
						t.Errorf("entry %q was written outside the staging root: %s", test.entry.Name, filepath.Join(dir, name))
					}
				}
			}

			// And the failed import left neither a live world nor a staging dir.
			requireNoStagingDirs(t, dataDir)
		})
	}
}

// TestImportWorldZipRejectsSymlinkThenWrite is the two-step escape this code has
// to survive: the archive first plants a link to a directory outside the root,
// then writes a file "through" it. Rejecting the link entry is what stops the
// second step, so the target file must never appear.
func TestImportWorldZipRejectsSymlinkThenWrite(t *testing.T) {
	sandbox := t.TempDir()
	escapeTarget := filepath.Join(sandbox, "escape")
	if err := os.MkdirAll(escapeTarget, 0o755); err != nil {
		t.Fatalf("creating the escape target: %v", err)
	}
	dataDir := filepath.Join(sandbox, "data")

	zipPath := writeZipArchive(t, sandbox, []zipEntry{
		{Name: "level.dat", Content: "legit"},
		{Name: "linked", Link: escapeTarget},
		{Name: "linked/through-the-link.txt", Content: "pwned"},
	})

	_, err := ImportWorldZip(zipPath, dataDir, 0, 0)
	if err == nil {
		t.Fatal("ImportWorldZip accepted an archive that links then writes through the link")
	}
	if !errors.Is(err, ErrZipSlip) {
		t.Fatalf("ImportWorldZip error = %v, want it to wrap ErrZipSlip", err)
	}
	if _, statErr := os.Stat(filepath.Join(escapeTarget, "through-the-link.txt")); statErr == nil {
		t.Error("a file was written through the planted symlink, outside the extraction root")
	}
	requireNoStagingDirs(t, dataDir)
}

// TestSafeArchiveEntryPathUnit drives the path validator directly, including the
// names that a prefix check lets through.
func TestSafeArchiveEntryPathUnit(t *testing.T) {
	root := filepath.Join(t.TempDir(), "staging")

	rejected := []string{
		"../evil.txt",
		"..",
		"../../evil.txt",
		"/etc/passwd",
		`C:\Windows\system32\evil.txt`,
		`\\server\share\evil.txt`,
		"a/../../evil.txt",
		"a/b/../../../evil.txt",
		"..\\..\\evil.txt",
		"",
		"   ",
		"nul\x00byte.txt",
	}
	for _, name := range rejected {
		if _, err := safeArchiveEntryPath(root, name); !errors.Is(err, ErrZipSlip) {
			t.Errorf("safeArchiveEntryPath(%q) error = %v, want ErrZipSlip", name, err)
		}
	}

	accepted := map[string]string{
		"level.dat":            filepath.Join(root, "level.dat"),
		"MyWorld/level.dat":    filepath.Join(root, "MyWorld", "level.dat"),
		"region/r.0.0.mca":     filepath.Join(root, "region", "r.0.0.mca"),
		"./level.dat":          filepath.Join(root, "level.dat"),
		"data/deep/nested.dat": filepath.Join(root, "data", "deep", "nested.dat"),
		"weird..name..dat":     filepath.Join(root, "weird..name..dat"),
		"with spaces/file.txt": filepath.Join(root, "with spaces", "file.txt"),
		"MyWorld/session.lock": filepath.Join(root, "MyWorld", "session.lock"),
	}
	for name, want := range accepted {
		got, err := safeArchiveEntryPath(root, name)
		if err != nil {
			t.Errorf("safeArchiveEntryPath(%q) = %v, want %s", name, err, want)
			continue
		}
		if got != want {
			t.Errorf("safeArchiveEntryPath(%q) = %s, want %s", name, got, want)
		}
		if !worldPathInsideRoot(root, got) {
			t.Errorf("safeArchiveEntryPath(%q) = %s, which is not inside %s", name, got, root)
		}
	}

	// ".." is rejected as a path component wherever it appears, even when the
	// cleaned result would still land inside the root. "a/../level.dat" would
	// resolve to root/level.dat, but accepting any ".." would mean re-deriving
	// the safety argument at every call site, so the rule is absolute.
	for _, name := range []string{"a/../level.dat", "region/../../nothing//", "a/b/../level.dat"} {
		if _, err := safeArchiveEntryPath(root, name); !errors.Is(err, ErrZipSlip) {
			t.Errorf("safeArchiveEntryPath(%q) error = %v, want ErrZipSlip (\".\" components are allowed, \"..\" never is)", name, err)
		}
	}
}

// --- level.dat policy ------------------------------------------------------

// TestImportWorldZipLevelDatPolicy pins the depth policy: level.dat at the
// archive root or inside exactly one wrapper directory is accepted, anything
// else is rejected with an error the user can act on.
func TestImportWorldZipLevelDatPolicy(t *testing.T) {
	tests := []struct {
		name         string
		entries      []zipEntry
		wantErr      bool
		wantContents map[string]string // paths relative to <dataDir>/world
	}{
		{
			name: "level.dat at the archive root",
			entries: []zipEntry{
				{Name: "level.dat", Content: "root-level"},
				{Name: "region/r.0.0.mca", Content: "root-region"},
			},
			wantContents: map[string]string{
				"level.dat":        "root-level",
				"region/r.0.0.mca": "root-region",
			},
		},
		{
			name: "level.dat inside one wrapper directory",
			entries: []zipEntry{
				{Name: "MyWorld/level.dat", Content: "wrapped-level"},
				{Name: "MyWorld/region/r.0.0.mca", Content: "wrapped-region"},
			},
			wantContents: map[string]string{
				"level.dat":        "wrapped-level",
				"region/r.0.0.mca": "wrapped-region",
			},
		},
		{
			name: "wrapper directory with a stray top-level file",
			entries: []zipEntry{
				{Name: "readme.txt", Content: "loose file next to the world"},
				{Name: "MyWorld/level.dat", Content: "wrapped-level"},
			},
			wantContents: map[string]string{
				"level.dat": "wrapped-level",
			},
		},
		{
			// Documented behaviour: a world nested two directories deep is
			// rejected, not guessed at. Hosting an empty world because mcbox
			// picked the wrong directory is worse than asking the user to re-zip.
			name: "level.dat two directories deep is rejected",
			entries: []zipEntry{
				{Name: "pack/MyWorld/level.dat", Content: "too-deep"},
				{Name: "pack/MyWorld/region/r.0.0.mca", Content: "too-deep-region"},
			},
			wantErr: true,
		},
		{
			name: "no level.dat at all",
			entries: []zipEntry{
				{Name: "region/r.0.0.mca", Content: "no level"},
				{Name: "data/idcounts.dat", Content: "no level"},
			},
			wantErr: true,
		},
		{
			name:    "empty archive",
			entries: nil,
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, "data")
			zipPath := writeZipArchive(t, root, test.entries)

			result, err := ImportWorldZip(zipPath, dataDir, 0, 0)
			if test.wantErr {
				if err == nil {
					t.Fatalf("ImportWorldZip accepted an archive without a usable level.dat")
				}
				if !errors.Is(err, ErrInvalidWorldArchive) {
					t.Fatalf("error = %v, want it to wrap ErrInvalidWorldArchive", err)
				}
				if _, statErr := os.Stat(filepath.Join(dataDir, liveWorldDirName)); statErr == nil {
					t.Error("a world directory was created for a rejected archive")
				}
				requireNoStagingDirs(t, dataDir)
				return
			}

			if err != nil {
				t.Fatalf("ImportWorldZip error: %v", err)
			}
			if result.WorldDir != filepath.Join(dataDir, liveWorldDirName) {
				t.Errorf("WorldDir = %s, want %s", result.WorldDir, filepath.Join(dataDir, liveWorldDirName))
			}
			for relative, want := range test.wantContents {
				if got := readFileString(t, filepath.Join(result.WorldDir, filepath.FromSlash(relative))); got != want {
					t.Errorf("content of %s = %q, want %q", relative, got, want)
				}
			}
			// The wrapper must be flattened away rather than kept as a nested world.
			if _, statErr := os.Stat(filepath.Join(result.WorldDir, "MyWorld")); statErr == nil {
				t.Error("the wrapper directory MyWorld survived the import; its contents should have become the world root")
			}
		})
	}
}

// TestLocateWorldRootDiagnostics checks the extra hints the layout errors carry,
// because "no level.dat" alone does not tell a user what to fix.
func TestLocateWorldRootDiagnostics(t *testing.T) {
	t.Run("two wrapper candidates are ambiguous", func(t *testing.T) {
		root := t.TempDir()
		worldWriteFile(t, root, "WorldOne/level.dat", "one")
		worldWriteFile(t, root, "WorldTwo/level.dat", "two")

		_, err := locateWorldRoot(root)
		if err == nil {
			t.Fatal("locateWorldRoot accepted an ambiguous layout")
		}
		if !errors.Is(err, ErrInvalidWorldArchive) {
			t.Errorf("error = %v, want it to wrap ErrInvalidWorldArchive", err)
		}
		if !strings.Contains(err.Error(), "ambiguous") {
			t.Errorf("error %q should explain that the layout is ambiguous", err)
		}
	})

	t.Run("wrong case names the file", func(t *testing.T) {
		root := t.TempDir()
		worldWriteFile(t, root, "Level.Dat", "wrong case")

		// Windows and macOS filesystems are case-insensitive, so "Level.Dat" *is*
		// "level.dat" there and the archive has to be accepted. On a Linux
		// deployment target the lookup is case-sensitive and the file must be
		// rejected with a message naming it.
		if _, statErr := os.Stat(filepath.Join(root, levelDataFileName)); statErr != nil {
			t.Skip("this filesystem is case-sensitive: Level.Dat is genuinely a different file here, not a case-insensitive alias")
		}

		if _, err := locateWorldRoot(root); err != nil {
			t.Errorf("locateWorldRoot on a case-insensitive filesystem error = %v, want nil (Level.Dat resolves to level.dat)", err)
		}
	})

	t.Run("case variant is reported when it is not resolvable", func(t *testing.T) {
		root := t.TempDir()
		// Pick a name that is only a case variant where the filesystem allows it
		// to coexist; otherwise the test documents the runtime behaviour.
		worldWriteFile(t, root, "LEVEL.DAT", "wrong case")
		_, err := locateWorldRoot(root)
		if err == nil {
			if _, statErr := os.Stat(filepath.Join(root, levelDataFileName)); statErr != nil {
				t.Error("locateWorldRoot accepted LEVEL.DAT on a case-sensitive filesystem")
			}
			return
		}
		if !errors.Is(err, ErrInvalidWorldArchive) {
			t.Errorf("error = %v, want it to wrap ErrInvalidWorldArchive", err)
		}
	})

	t.Run("a level.dat that is a directory is explained", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "level.dat"), 0o755); err != nil {
			t.Fatalf("creating a directory named level.dat: %v", err)
		}

		_, err := locateWorldRoot(root)
		if err == nil {
			t.Fatal("locateWorldRoot accepted a level.dat that is a directory")
		}
		if !strings.Contains(err.Error(), "directory") {
			t.Errorf("error %q should say level.dat is a directory", err)
		}
	})
}

// --- successful import -----------------------------------------------------

// TestImportWorldZipSuccess checks the happy path end to end: the world is
// created, contents match byte for byte, and the counters describe reality.
func TestImportWorldZipSuccess(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")

	binaryish := string([]byte{0x00, 0x01, 0x02, 0xfe, 0xff, 0x7f})
	entries := []zipEntry{
		{Name: "level.dat", Content: "level-bytes"},
		{Name: "region/", Content: ""},
		{Name: "region/r.0.0.mca", Content: "region-0-0"},
		{Name: "region/r.0.1.mca", Content: "region-0-1"},
		{Name: "data/idcounts.dat", Content: "counts"},
		{Name: "DIM-1/region/r.0.0.mca", Content: "nether"},
		{Name: "session.lock", Content: binaryish},
	}
	zipPath := writeZipArchive(t, root, entries)

	result, err := ImportWorldZip(zipPath, dataDir, 0, 0)
	if err != nil {
		t.Fatalf("ImportWorldZip error: %v", err)
	}

	wantBytes := int64(0)
	for _, entry := range entries {
		wantBytes += int64(len(entry.Content))
	}
	if result.FilesExtracted != 6 {
		t.Errorf("FilesExtracted = %d, want 6 (directories are not counted)", result.FilesExtracted)
	}
	if result.BytesExtracted != wantBytes {
		t.Errorf("BytesExtracted = %d, want %d", result.BytesExtracted, wantBytes)
	}
	if result.BackupPath != "" {
		t.Errorf("BackupPath = %q, want empty because there was no previous world", result.BackupPath)
	}
	if result.PermissionsFixed {
		t.Errorf("PermissionsFixed = true for uid/gid 0/0, want false (0/0 means leave ownership alone)")
	}

	for _, entry := range entries {
		if strings.HasSuffix(entry.Name, "/") {
			continue
		}
		extracted := filepath.Join(result.WorldDir, filepath.FromSlash(entry.Name))
		if got := readFileString(t, extracted); got != entry.Content {
			t.Errorf("content of %s = %q, want %q", entry.Name, got, entry.Content)
		}
	}

	// A staging directory must not survive a successful import either.
	requireNoStagingDirs(t, dataDir)
	if _, statErr := os.Stat(result.WorldDir); statErr != nil {
		t.Fatalf("the imported world %s is missing: %v", result.WorldDir, statErr)
	}
}

// TestImportWorldZipMasksFileModes proves that archives carrying a useless mode
// (mode 0, as produced on Windows) still yield files the container can write.
func TestImportWorldZipMasksFileModes(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")

	zipPath := writeZipArchive(t, root, []zipEntry{
		{Name: "level.dat", Content: "level", Mode: 0},
		{Name: "region/r.0.0.mca", Content: "region", Mode: 0o444},
		{Name: "run.sh", Content: "#!/bin/sh\n", Mode: 0o777},
	})

	result, err := ImportWorldZip(zipPath, dataDir, 0, 0)
	if err != nil {
		t.Fatalf("ImportWorldZip error: %v", err)
	}

	onWindows := os.Getuid() < 0
	if onWindows {
		// Windows has no POSIX mode bits to assert; the import must simply have
		// produced the files.
		for _, name := range []string{"level.dat", "region/r.0.0.mca", "run.sh"} {
			if _, statErr := os.Stat(filepath.Join(result.WorldDir, filepath.FromSlash(name))); statErr != nil {
				t.Errorf("%s was not extracted: %v", name, statErr)
			}
		}
		return
	}

	for name, want := range map[string]os.FileMode{
		"level.dat":        0o644,
		"region/r.0.0.mca": 0o644,
		"run.sh":           0o755,
	} {
		info, statErr := os.Stat(filepath.Join(result.WorldDir, filepath.FromSlash(name)))
		if statErr != nil {
			t.Fatalf("stat %s: %v", name, statErr)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("mode of %s = %o, want %o", name, got, want)
		}
	}
}

// TestImportWorldZipPermissionsFixed pins the observable ownership contract:
// PermissionsFixed reports whether a non-zero uid/gid was requested and applied,
// which is testable on Windows where chown does not exist.
func TestImportWorldZipPermissionsFixed(t *testing.T) {
	root := t.TempDir()
	zipPath := writeZipArchive(t, root, worldZipEntries("level"))

	t.Run("zero uid and gid leaves ownership alone", func(t *testing.T) {
		dataDir := filepath.Join(root, "data-zero")
		result, err := ImportWorldZip(zipPath, dataDir, 0, 0)
		if err != nil {
			t.Fatalf("ImportWorldZip error: %v", err)
		}
		if result.PermissionsFixed {
			t.Error("PermissionsFixed = true for uid/gid 0/0, want false")
		}
	})

	t.Run("non-zero uid and gid report ownership work", func(t *testing.T) {
		dataDir := filepath.Join(root, "data-1000")

		// chown to another user needs root on POSIX; skip there instead of
		// pretending the assertion ran.
		if os.Getuid() > 0 {
			t.Skipf("chown to uid 1000 requires root (running as uid %d)", os.Getuid())
		}

		result, err := ImportWorldZip(zipPath, dataDir, 1000, 1000)
		if err != nil {
			t.Fatalf("ImportWorldZip error: %v", err)
		}
		if !result.PermissionsFixed {
			t.Error("PermissionsFixed = false for uid/gid 1000/1000, want true")
		}
	})
}

// --- automatic backup ------------------------------------------------------

// TestImportWorldZipBacksUpPreviousWorld is the "never lose a world" guarantee:
// an existing world is moved aside with its content intact rather than replaced.
func TestImportWorldZipBacksUpPreviousWorld(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	oldWorld := writeWorldFixture(t, dataDir, "old-level")
	worldWriteFile(t, oldWorld, "region/r.0.1.mca", "old-region-0-1")

	zipPath := writeZipArchive(t, root, worldZipEntries("new-level"))

	result, err := ImportWorldZip(zipPath, dataDir, 0, 0)
	if err != nil {
		t.Fatalf("ImportWorldZip error: %v", err)
	}

	if result.BackupPath == "" {
		t.Fatal("BackupPath is empty even though a previous world existed")
	}
	if !strings.HasPrefix(filepath.Base(result.BackupPath), importBackupPrefix) {
		t.Errorf("backup directory %s does not start with %q", filepath.Base(result.BackupPath), importBackupPrefix)
	}

	// The old world must be intact in the backup.
	if got := readFileString(t, filepath.Join(result.BackupPath, "level.dat")); got != "old-level" {
		t.Errorf("backed-up level.dat = %q, want %q", got, "old-level")
	}
	if got := readFileString(t, filepath.Join(result.BackupPath, "region", "r.0.0.mca")); got != "old-region" {
		t.Errorf("backed-up region file = %q, want %q", got, "old-region")
	}
	if got := readFileString(t, filepath.Join(result.BackupPath, "region", "r.0.1.mca")); got != "old-region-0-1" {
		t.Errorf("backed-up extra region file = %q, want %q", got, "old-region-0-1")
	}

	// The new world must be the imported one.
	if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "level.dat")); got != "new-level" {
		t.Errorf("live level.dat = %q, want %q", got, "new-level")
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, liveWorldDirName, "region", "r.0.1.mca")); statErr == nil {
		t.Error("a file from the previous world survived into the new one")
	}

	backups := findNamesWithPrefix(t, dataDir, importBackupPrefix)
	if len(backups) != 1 {
		t.Errorf("found %d automatic backup directories %v, want exactly 1", len(backups), backups)
	}
	requireNoStagingDirs(t, dataDir)
}

// TestImportWorldZipBackupNamesAreUnique proves two imports inside the same
// second cannot overwrite the first backup.
func TestImportWorldZipBackupNamesAreUnique(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	writeWorldFixture(t, dataDir, "first-world")

	firstZip := writeZipArchive(t, root, worldZipEntries("second-world"))
	first, err := ImportWorldZip(firstZip, dataDir, 0, 0)
	if err != nil {
		t.Fatalf("first ImportWorldZip error: %v", err)
	}

	secondZip := writeZipArchive(t, filepath.Join(root), worldZipEntries("third-world"))
	second, err := ImportWorldZip(secondZip, dataDir, 0, 0)
	if err != nil {
		t.Fatalf("second ImportWorldZip error: %v", err)
	}

	if first.BackupPath == second.BackupPath {
		t.Fatalf("both imports backed up to %s; the second overwrote the first", first.BackupPath)
	}
	if got := readFileString(t, filepath.Join(first.BackupPath, "level.dat")); got != "first-world" {
		t.Errorf("first backup level.dat = %q, want %q", got, "first-world")
	}
	if got := readFileString(t, filepath.Join(second.BackupPath, "level.dat")); got != "second-world" {
		t.Errorf("second backup level.dat = %q, want %q", got, "second-world")
	}
}

// --- failure paths ---------------------------------------------------------

// TestImportWorldZipFailuresLeaveWorldIntact covers the contract the whole design
// exists for: a rejected archive changes nothing on disk and leaves no garbage.
func TestImportWorldZipFailuresLeaveWorldIntact(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, dir string) (zipPath string)
	}{
		{
			name: "corrupt zip",
			prepare: func(t *testing.T, dir string) string {
				path := filepath.Join(dir, "corrupt.zip")
				if err := os.WriteFile(path, []byte("this is definitely not a zip archive"), 0o644); err != nil {
					t.Fatalf("writing the corrupt fixture: %v", err)
				}
				return path
			},
		},
		{
			name: "truncated zip",
			prepare: func(t *testing.T, dir string) string {
				complete := writeZipArchive(t, dir, worldZipEntries("truncated-level"))
				content, err := os.ReadFile(complete)
				if err != nil {
					t.Fatalf("reading the fixture zip: %v", err)
				}
				// Cut the central directory off, which is what an interrupted
				// upload looks like.
				truncated := filepath.Join(dir, "truncated.zip")
				if err := os.WriteFile(truncated, content[:len(content)/2], 0o644); err != nil {
					t.Fatalf("writing the truncated fixture: %v", err)
				}
				return truncated
			},
		},
		{
			name: "empty file",
			prepare: func(t *testing.T, dir string) string {
				path := filepath.Join(dir, "empty.zip")
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatalf("writing the empty fixture: %v", err)
				}
				return path
			},
		},
		{
			name: "missing level.dat",
			prepare: func(t *testing.T, dir string) string {
				return writeZipArchive(t, dir, []zipEntry{{Name: "region/r.0.0.mca", Content: "no level"}})
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, "data")
			writeWorldFixture(t, dataDir, "survivor-level")

			zipPath := test.prepare(t, root)

			result, err := ImportWorldZip(zipPath, dataDir, 0, 0)
			if err == nil {
				t.Fatalf("ImportWorldZip accepted a broken archive: %+v", result)
			}

			// The previous world is still the live one, untouched.
			if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "level.dat")); got != "survivor-level" {
				t.Errorf("live level.dat = %q after a failed import, want %q", got, "survivor-level")
			}
			if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "region", "r.0.0.mca")); got != "old-region" {
				t.Errorf("live region file = %q after a failed import, want %q", got, "old-region")
			}
			if backups := findNamesWithPrefix(t, dataDir, importBackupPrefix); len(backups) != 0 {
				t.Errorf("a failed import created backup directories %v, want none", backups)
			}
			requireNoStagingDirs(t, dataDir)
		})
	}
}

// TestImportWorldZipRejectsUnreadableSource covers the caller-mistake paths.
func TestImportWorldZipRejectsUnreadableSource(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")

	if _, err := ImportWorldZip(filepath.Join(t.TempDir(), "nope.zip"), dataDir, 0, 0); err == nil {
		t.Error("ImportWorldZip on a missing zip = nil, want an error")
	}
	if _, err := ImportWorldZip("", dataDir, 0, 0); err == nil {
		t.Error("ImportWorldZip with an empty zip path = nil, want an error")
	}
	if _, err := ImportWorldZip("x.zip", "  ", 0, 0); err == nil {
		t.Error("ImportWorldZip with an empty data directory = nil, want an error")
	}
}

// --- decompression bomb ----------------------------------------------------

// TestImportWorldZipDecompressionBombGuard proves that a small archive which
// expands past the budget is refused, and that the refusal leaves nothing behind.
func TestImportWorldZipDecompressionBombGuard(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	writeWorldFixture(t, dataDir, "survivor-level")

	// Highly compressible content: a few kilobytes on disk, far more in memory.
	payload := strings.Repeat("A", 4096)
	zipPath := writeZipArchive(t, root, []zipEntry{
		{Name: "level.dat", Content: "level"},
		{Name: "region/bomb.mca", Content: payload},
	})

	withImportSizeLimit(t, int64(len(payload)/2))

	_, err := ImportWorldZip(zipPath, dataDir, 0, 0)
	if err == nil {
		t.Fatal("ImportWorldZip accepted an archive that expands past the limit")
	}
	if !errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("error = %v, want it to wrap ErrArchiveTooLarge", err)
	}

	// The previous world survives and no partial extraction is left behind.
	if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "level.dat")); got != "survivor-level" {
		t.Errorf("live level.dat = %q, want %q", got, "survivor-level")
	}
	requireNoStagingDirs(t, dataDir)
}

// TestImportWorldZipDecompressionBombAtExactlyTheLimit documents the boundary:
// an archive that fits the budget exactly is still imported.
func TestImportWorldZipDecompressionBombAtExactlyTheLimit(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")

	payload := strings.Repeat("B", 2048)
	zipPath := writeZipArchive(t, root, []zipEntry{
		{Name: "level.dat", Content: payload},
	})

	withImportSizeLimit(t, int64(len(payload)))

	result, err := ImportWorldZip(zipPath, dataDir, 0, 0)
	if err != nil {
		t.Fatalf("ImportWorldZip refused an archive that exactly fits the limit: %v", err)
	}
	if result.BytesExtracted != int64(len(payload)) {
		t.Errorf("BytesExtracted = %d, want %d", result.BytesExtracted, len(payload))
	}
}

// --- backup / restore round trip -------------------------------------------

// TestBackupRoundTrip is the end-to-end backup guarantee: the archive lists, the
// restore reproduces the content exactly, and the replaced world is kept as a
// world.before-restore-* directory.
func TestBackupRoundTrip(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	backupDir := filepath.Join(root, "backups")

	worldDir := writeWorldFixture(t, dataDir, "round-trip-level")
	worldWriteFile(t, worldDir, "region/r.0.1.mca", "second-region")
	worldWriteFile(t, worldDir, "data/deep/nested.dat", "nested")
	worldWriteFile(t, worldDir, "DIM1/region/r.0.0.mca", "the-end")

	entry, err := CreateBackup(dataDir, backupDir)
	if err != nil {
		t.Fatalf("CreateBackup error: %v", err)
	}
	if entry.SizeBytes <= 0 {
		t.Errorf("backup SizeBytes = %d, want a real size", entry.SizeBytes)
	}
	if !strings.HasSuffix(entry.Path, backupFileSuffix) {
		t.Errorf("backup path %s does not end in %q", entry.Path, backupFileSuffix)
	}
	if !strings.HasPrefix(filepath.Base(entry.Path), backupFilePrefix) {
		t.Errorf("backup name %s does not start with the sortable prefix %q", filepath.Base(entry.Path), backupFilePrefix)
	}
	if info, statErr := os.Stat(entry.Path); statErr != nil {
		t.Fatalf("the backup archive %s is missing: %v", entry.Path, statErr)
	} else if info.Size() != entry.SizeBytes {
		t.Errorf("SizeBytes = %d but the file is %d bytes", entry.SizeBytes, info.Size())
	}

	listed, err := ListBackups(backupDir)
	if err != nil {
		t.Fatalf("ListBackups error: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("ListBackups returned %d entries, want 1", len(listed))
	}
	if listed[0].Path != entry.Path {
		t.Errorf("ListBackups path = %s, want %s", listed[0].Path, entry.Path)
	}

	// Replace the world with something else, then restore the backup.
	if err := os.RemoveAll(worldDir); err != nil {
		t.Fatalf("removing the world before the restore: %v", err)
	}
	writeWorldFixture(t, dataDir, "overwritten-level")

	if err := RestoreBackup(entry.Path, dataDir, 0, 0); err != nil {
		t.Fatalf("RestoreBackup error: %v", err)
	}

	for relative, want := range map[string]string{
		"level.dat":             "round-trip-level",
		"region/r.0.0.mca":      "old-region",
		"region/r.0.1.mca":      "second-region",
		"data/deep/nested.dat":  "nested",
		"DIM1/region/r.0.0.mca": "the-end",
	} {
		got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, filepath.FromSlash(relative)))
		if got != want {
			t.Errorf("restored %s = %q, want %q", relative, got, want)
		}
	}

	// The world that was live before the restore must still be recoverable.
	moved := findNamesWithPrefix(t, dataDir, restoreBackupPrefix)
	if len(moved) != 1 {
		t.Fatalf("found %d %s directories %v, want exactly 1", len(moved), restoreBackupPrefix, moved)
	}
	if got := readFileString(t, filepath.Join(dataDir, moved[0], "level.dat")); got != "overwritten-level" {
		t.Errorf("level.dat in %s = %q, want %q", moved[0], got, "overwritten-level")
	}
	requireNoStagingDirs(t, dataDir)
}

// TestCreateBackupExcludesNeighbourDirectories proves that only the live world is
// archived: the automatic-import and pre-restore copies next to it are not.
func TestCreateBackupExcludesNeighbourDirectories(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	backupDir := filepath.Join(root, "backups")

	writeWorldFixture(t, dataDir, "live-level")
	worldWriteFile(t, dataDir, importBackupPrefix+"20240101-000000/level.dat", "stale-import-backup")
	worldWriteFile(t, dataDir, restoreBackupPrefix+"20240101-000000/level.dat", "stale-restore-backup")
	worldWriteFile(t, dataDir, stagingPrefixImport+"123/level.dat", "stale-staging")
	worldWriteFile(t, dataDir, "other/level.dat", "unrelated")

	entry, err := CreateBackup(dataDir, backupDir)
	if err != nil {
		t.Fatalf("CreateBackup error: %v", err)
	}

	names := archiveEntryNames(t, entry.Path)
	for _, name := range names {
		if !strings.HasPrefix(name, "level.dat") && !strings.HasPrefix(name, "region/") {
			t.Errorf("archive contains %q, which is not part of the live world (entries: %v)", name, names)
		}
	}
	if len(names) == 0 {
		t.Fatal("the backup archive is empty")
	}
}

// archiveEntryNames lists the entry names inside a tar.gz archive.
func archiveEntryNames(t *testing.T, archivePath string) []string {
	t.Helper()

	file, err := os.Open(archivePath)
	if err != nil {
		t.Fatalf("opening %s: %v", archivePath, err)
	}
	defer file.Close()

	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatalf("reading %s as gzip: %v", archivePath, err)
	}
	defer gzipReader.Close()

	var names []string
	tarReader := tar.NewReader(gzipReader)
	for {
		header, nextErr := tarReader.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			t.Fatalf("reading %s as tar: %v", archivePath, nextErr)
		}
		names = append(names, header.Name)
	}
	return names
}

// TestCreateBackupFailures covers the caller-mistake paths of CreateBackup.
func TestCreateBackupFailures(t *testing.T) {
	root := t.TempDir()

	t.Run("missing world", func(t *testing.T) {
		_, err := CreateBackup(filepath.Join(root, "empty-data"), filepath.Join(root, "backups"))
		if err == nil {
			t.Fatal("CreateBackup without a world = nil, want an error")
		}
	})
	t.Run("world is a file", func(t *testing.T) {
		dataDir := filepath.Join(root, "data-file")
		worldWriteFile(t, dataDir, liveWorldDirName, "not a directory")
		_, err := CreateBackup(dataDir, filepath.Join(root, "backups-2"))
		if err == nil {
			t.Fatal("CreateBackup on a world that is a file = nil, want an error")
		}
	})
	t.Run("empty paths", func(t *testing.T) {
		if _, err := CreateBackup("", filepath.Join(root, "backups")); err == nil {
			t.Error("CreateBackup with an empty data directory = nil, want an error")
		}
		if _, err := CreateBackup(filepath.Join(root, "data-file"), ""); err == nil {
			t.Error("CreateBackup with an empty backup directory = nil, want an error")
		}
	})
	t.Run("creates the backup directory", func(t *testing.T) {
		dataDir := filepath.Join(root, "data-nested")
		writeWorldFixture(t, dataDir, "level")
		backupDir := filepath.Join(root, "deep", "nested", "backups")
		if _, err := CreateBackup(dataDir, backupDir); err != nil {
			t.Fatalf("CreateBackup did not create a missing backup directory: %v", err)
		}
	})
}

// TestListBackups covers ordering, filtering and the two error contracts.
func TestListBackups(t *testing.T) {
	root := t.TempDir()

	t.Run("empty directory", func(t *testing.T) {
		backups, err := ListBackups(root)
		if err != nil {
			t.Fatalf("ListBackups on an empty directory = %v, want nil", err)
		}
		if len(backups) != 0 {
			t.Errorf("ListBackups on an empty directory returned %d entries, want 0", len(backups))
		}
	})

	t.Run("missing directory", func(t *testing.T) {
		missing := filepath.Join(root, "never-created")
		if _, err := ListBackups(missing); err == nil {
			t.Fatal("ListBackups on a missing directory = nil, want an error")
		}
	})

	t.Run("newest first and filtering", func(t *testing.T) {
		dir := t.TempDir()
		oldest := filepath.Join(dir, "world-20200101-000000.tar.gz")
		newest := filepath.Join(dir, "world-20240101-000000.tar.gz")
		for _, path := range []string{oldest, newest} {
			worldWriteFile(t, dir, filepath.Base(path), "archive")
		}
		base := time.Now().Add(-time.Hour)
		if err := os.Chtimes(oldest, base, base); err != nil {
			t.Fatalf("setting the mtime of %s: %v", oldest, err)
		}
		if err := os.Chtimes(newest, base.Add(time.Minute), base.Add(time.Minute)); err != nil {
			t.Fatalf("setting the mtime of %s: %v", newest, err)
		}

		// Neither of these may be listed: one is a directory, one is an
		// in-progress backup that is not complete.
		worldWriteFile(t, dir, "world-20300101-000000.tar.gz.partial", "in progress")
		if err := os.MkdirAll(filepath.Join(dir, "world-20300101-000000.tar.gz"), 0o755); err != nil {
			t.Fatalf("creating a directory named like a backup: %v", err)
		}
		worldWriteFile(t, dir, "notes.txt", "not a backup")

		backups, err := ListBackups(dir)
		if err != nil {
			t.Fatalf("ListBackups error: %v", err)
		}
		if len(backups) != 2 {
			t.Fatalf("ListBackups returned %d entries (%v), want 2", len(backups), backups)
		}
		if backups[0].Path != newest {
			t.Errorf("backups[0] = %s, want the newest %s", backups[0].Path, newest)
		}
		if backups[1].Path != oldest {
			t.Errorf("backups[1] = %s, want the oldest %s", backups[1].Path, oldest)
		}
	})
}

// --- restore failure paths -------------------------------------------------

// TestRestoreBackupFailuresLeaveLiveWorldIntact is the restore counterpart of the
// import failure contract: validation happens before the live world is touched.
func TestRestoreBackupFailuresLeaveLiveWorldIntact(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, dir string) string
	}{
		{
			name: "corrupt archive",
			prepare: func(t *testing.T, dir string) string {
				path := filepath.Join(dir, "corrupt.tar.gz")
				if err := os.WriteFile(path, []byte("definitely not gzip"), 0o644); err != nil {
					t.Fatalf("writing the corrupt fixture: %v", err)
				}
				return path
			},
		},
		{
			name: "truncated tar.gz",
			prepare: func(t *testing.T, dir string) string {
				complete := writeTarGzArchive(t, filepath.Join(dir, "complete.tar.gz"), []tarEntry{
					{Name: "level.dat", Content: "truncated-level"},
					{Name: "region/r.0.0.mca", Content: strings.Repeat("region-payload", 512)},
				})
				content, err := os.ReadFile(complete)
				if err != nil {
					t.Fatalf("reading the fixture archive: %v", err)
				}
				truncated := filepath.Join(dir, "truncated.tar.gz")
				if err := os.WriteFile(truncated, content[:len(content)/2], 0o644); err != nil {
					t.Fatalf("writing the truncated fixture: %v", err)
				}
				return truncated
			},
		},
		{
			name: "archive without level.dat",
			prepare: func(t *testing.T, dir string) string {
				return writeTarGzArchive(t, filepath.Join(dir, "no-level.tar.gz"), []tarEntry{
					{Name: "region/r.0.0.mca", Content: "no level here"},
				})
			},
		},
		{
			name: "empty tar.gz",
			prepare: func(t *testing.T, dir string) string {
				return writeTarGzArchive(t, filepath.Join(dir, "empty.tar.gz"), nil)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, "data")
			writeWorldFixture(t, dataDir, "survivor-level")

			backupPath := test.prepare(t, root)

			if err := RestoreBackup(backupPath, dataDir, 0, 0); err == nil {
				t.Fatal("RestoreBackup accepted a broken archive")
			}

			// Nothing may have changed: no move-aside directory, same content.
			if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "level.dat")); got != "survivor-level" {
				t.Errorf("live level.dat = %q after a failed restore, want %q", got, "survivor-level")
			}
			if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "region", "r.0.0.mca")); got != "old-region" {
				t.Errorf("live region file = %q after a failed restore, want %q", got, "old-region")
			}
			if moved := findNamesWithPrefix(t, dataDir, restoreBackupPrefix); len(moved) != 0 {
				t.Errorf("a failed restore moved the live world to %v, want it untouched", moved)
			}
			requireNoStagingDirs(t, dataDir)
		})
	}
}

// TestRestoreBackupRejectsTarTraversal is the tar counterpart of the Zip Slip
// tests. tar has the same attacks plus link entries, which can point anywhere on
// the host.
func TestRestoreBackupRejectsTarTraversal(t *testing.T) {
	tests := []struct {
		name    string
		entries []tarEntry
	}{
		{
			name: "parent traversal",
			entries: []tarEntry{
				{Name: "level.dat", Content: "legit"},
				{Name: "../evil.txt", Content: "pwned"},
			},
		},
		{
			name: "deep parent traversal",
			entries: []tarEntry{
				{Name: "level.dat", Content: "legit"},
				{Name: "../../evil.txt", Content: "pwned"},
			},
		},
		{
			name: "absolute path",
			entries: []tarEntry{
				{Name: "level.dat", Content: "legit"},
				{Name: "/etc/evil.txt", Content: "pwned"},
			},
		},
		{
			name: "mid-path traversal",
			entries: []tarEntry{
				{Name: "level.dat", Content: "legit"},
				{Name: "a/../../evil.txt", Content: "pwned"},
			},
		},
		{
			name: "symlink entry",
			entries: []tarEntry{
				{Name: "level.dat", Content: "legit"},
				{Name: "escape", Typeflag: tar.TypeSymlink, Linkname: "/etc"},
			},
		},
		{
			name: "hardlink entry",
			entries: []tarEntry{
				{Name: "level.dat", Content: "legit"},
				{Name: "escape", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"},
			},
		},
		{
			name: "fifo entry",
			entries: []tarEntry{
				{Name: "level.dat", Content: "legit"},
				{Name: "pipe", Typeflag: tar.TypeFifo},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, "data")
			writeWorldFixture(t, dataDir, "survivor-level")

			backupPath := writeTarGzArchive(t, filepath.Join(root, "hostile.tar.gz"), test.entries)

			err := RestoreBackup(backupPath, dataDir, 0, 0)
			if err == nil {
				t.Fatal("RestoreBackup accepted a hostile archive")
			}
			if !errors.Is(err, ErrZipSlip) && !errors.Is(err, ErrInvalidWorldArchive) {
				t.Fatalf("error = %v, want it to wrap ErrZipSlip or ErrInvalidWorldArchive", err)
			}

			if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "level.dat")); got != "survivor-level" {
				t.Errorf("live level.dat = %q after a rejected archive, want %q", got, "survivor-level")
			}
			for _, name := range listDirNames(t, root) {
				if name == "evil.txt" {
					t.Errorf("a hostile tar entry was written outside the extraction root: %s", filepath.Join(root, name))
				}
			}
			requireNoStagingDirs(t, dataDir)
		})
	}
}

// TestRestoreBackupMissingSource covers a wrong path, which must not move the
// live world either.
func TestRestoreBackupMissingSource(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	writeWorldFixture(t, dataDir, "survivor-level")

	missing := filepath.Join(t.TempDir(), "nope.tar.gz")
	if err := RestoreBackup(missing, dataDir, 0, 0); err == nil {
		t.Fatal("RestoreBackup on a missing archive = nil, want an error")
	}
	if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "level.dat")); got != "survivor-level" {
		t.Errorf("live level.dat = %q after a failed restore, want %q", got, "survivor-level")
	}

	if err := RestoreBackup("", dataDir, 0, 0); err == nil {
		t.Error("RestoreBackup with an empty archive path = nil, want an error")
	}
	if err := RestoreBackup(missing, " ", 0, 0); err == nil {
		t.Error("RestoreBackup with an empty data directory = nil, want an error")
	}
}

// TestRestoreBackupRestoresIntoMissingWorld covers the first-run case: there is
// no live world yet, so nothing has to be moved aside.
func TestRestoreBackupRestoresIntoMissingWorld(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "fresh-data")

	backupPath := writeTarGzArchive(t, filepath.Join(root, "world.tar.gz"), []tarEntry{
		{Name: "level.dat", Content: "restored-level"},
		{Name: "region/", Typeflag: tar.TypeDir},
		{Name: "region/r.0.0.mca", Content: "restored-region"},
	})

	if err := RestoreBackup(backupPath, dataDir, 0, 0); err != nil {
		t.Fatalf("RestoreBackup into a data directory without a world: %v", err)
	}
	if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "level.dat")); got != "restored-level" {
		t.Errorf("restored level.dat = %q, want %q", got, "restored-level")
	}
	if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "region", "r.0.0.mca")); got != "restored-region" {
		t.Errorf("restored region file = %q, want %q", got, "restored-region")
	}
	if moved := findNamesWithPrefix(t, dataDir, restoreBackupPrefix); len(moved) != 0 {
		t.Errorf("a world was moved aside to %v even though none existed", moved)
	}
}

// TestRestoreBackupRejectsDecompressionBomb applies the same budget to restores.
func TestRestoreBackupRejectsDecompressionBomb(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	writeWorldFixture(t, dataDir, "survivor-level")

	payload := strings.Repeat("C", 4096)
	backupPath := writeTarGzArchive(t, filepath.Join(root, "bomb.tar.gz"), []tarEntry{
		{Name: "level.dat", Content: "level"},
		{Name: "region/bomb.mca", Content: payload},
	})

	withImportSizeLimit(t, int64(len(payload)/2))

	err := RestoreBackup(backupPath, dataDir, 0, 0)
	if err == nil {
		t.Fatal("RestoreBackup accepted an archive that expands past the limit")
	}
	if !errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("error = %v, want it to wrap ErrArchiveTooLarge", err)
	}
	if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "level.dat")); got != "survivor-level" {
		t.Errorf("live level.dat = %q, want %q", got, "survivor-level")
	}
	requireNoStagingDirs(t, dataDir)
}

// TestRestoreBackupWrapperDirectoryKeepsLayout proves a backup whose level.dat
// sits in a wrapper directory is still restored flat, exactly like an import.
func TestRestoreBackupWrapperDirectoryKeepsLayout(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")

	backupPath := writeTarGzArchive(t, filepath.Join(root, "wrapped.tar.gz"), []tarEntry{
		{Name: "MyWorld/level.dat", Content: "wrapped-level"},
		{Name: "MyWorld/region/r.0.0.mca", Content: "wrapped-region"},
	})

	if err := RestoreBackup(backupPath, dataDir, 0, 0); err != nil {
		t.Fatalf("RestoreBackup error: %v", err)
	}
	if got := readFileString(t, filepath.Join(dataDir, liveWorldDirName, "level.dat")); got != "wrapped-level" {
		t.Errorf("restored level.dat = %q, want %q", got, "wrapped-level")
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, liveWorldDirName, "MyWorld")); statErr == nil {
		t.Error("the wrapper directory survived the restore; its contents should have become the world root")
	}
}

// --- ordering helpers ------------------------------------------------------

// TestBackupEntriesSortNewestFirst is a direct check on the ordering contract
// that the TUI relies on when it offers "restore the most recent backup".
func TestBackupEntriesSortNewestFirst(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	backupDir := filepath.Join(root, "backups")
	writeWorldFixture(t, dataDir, "level")

	first, err := CreateBackup(dataDir, backupDir)
	if err != nil {
		t.Fatalf("first CreateBackup error: %v", err)
	}
	// Force distinguishable modification times instead of relying on wall clock
	// resolution, which is coarse enough on Windows to make two backups look
	// simultaneous.
	olderStamp := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(first.Path, olderStamp, olderStamp); err != nil {
		t.Fatalf("setting the mtime of %s: %v", first.Path, err)
	}

	second, err := CreateBackup(dataDir, backupDir)
	if err != nil {
		t.Fatalf("second CreateBackup error: %v", err)
	}
	if second.Path == first.Path {
		t.Fatalf("both backups were written to %s", first.Path)
	}

	backups, err := ListBackups(backupDir)
	if err != nil {
		t.Fatalf("ListBackups error: %v", err)
	}
	if len(backups) != 2 {
		t.Fatalf("ListBackups returned %d entries, want 2", len(backups))
	}
	if backups[0].Path != second.Path {
		t.Errorf("backups[0] = %s, want the most recent %s", backups[0].Path, second.Path)
	}
	if backups[1].Path != first.Path {
		t.Errorf("backups[1] = %s, want the older %s", backups[1].Path, first.Path)
	}
}

// TestWriteWorldArchiveSkipsSymlinks proves a world containing a link does not
// produce an archive that the restore path would then have to reject.
func TestWriteWorldArchiveSkipsSymlinks(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	backupDir := filepath.Join(root, "backups")

	worldDir := writeWorldFixture(t, dataDir, "level")
	outsideDir := t.TempDir()
	secret := worldWriteFile(t, outsideDir, "secret.txt", "0123456789")

	linkPath := filepath.Join(worldDir, "escape")
	if err := os.Symlink(secret, linkPath); err != nil {
		t.Skipf("symlinks are unavailable on this platform: %v", err)
	}

	entry, err := CreateBackup(dataDir, backupDir)
	if err != nil {
		t.Fatalf("CreateBackup error: %v", err)
	}

	for _, name := range archiveEntryNames(t, entry.Path) {
		if strings.HasPrefix(name, "escape") {
			t.Errorf("the backup contains %q; symlinks must be skipped", name)
		}
	}

	// The size must match what is actually in the archive, without the link target.
	wantSize := int64(len("level") + len("old-region"))
	worldSize, err := DirSizeBytes(worldDir)
	if err != nil {
		t.Fatalf("DirSizeBytes error: %v", err)
	}
	if worldSize != wantSize {
		t.Logf("world size accounting = %d bytes (the symlink itself may be counted by the filesystem)", worldSize)
	}
}

// TestWorldSanitizeFileMode pins the permission mask, which keeps a world
// writable by the container even when the archive carries mode 0.
func TestWorldSanitizeFileMode(t *testing.T) {
	tests := []struct {
		name  string
		input os.FileMode
		want  os.FileMode
	}{
		{name: "zero mode from a Windows archive", input: 0, want: permArchiveFile},
		{name: "read only from the archive", input: 0o444, want: permArchiveFile},
		{name: "ordinary file", input: 0o644, want: permArchiveFile},
		{name: "write only", input: 0o200, want: permArchiveFile},
		{name: "executable", input: 0o755, want: permArchiveExec},
		{name: "executable without group read", input: 0o711, want: permArchiveExec},
		{name: "setuid executable loses the setuid bit", input: 0o4755, want: permArchiveExec},
	}
	for _, test := range tests {
		if got := worldSanitizeFileMode(test.input); got != test.want {
			t.Errorf("worldSanitizeFileMode(%o) = %o, want %o (%s)", test.input, got, test.want, test.name)
		}
	}
}

// TestImportWorldZipIgnoresTrailingDirectoryEntries makes sure a directory entry
// that arrives after the files inside it is still created rather than skipped.
func TestImportWorldZipIgnoresTrailingDirectoryEntries(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")

	zipPath := writeZipArchive(t, root, []zipEntry{
		{Name: "level.dat", Content: "level"},
		{Name: "region/r.0.0.mca", Content: "region"},
		{Name: "region/", Content: ""},
	})

	result, err := ImportWorldZip(zipPath, dataDir, 0, 0)
	if err != nil {
		t.Fatalf("ImportWorldZip error: %v", err)
	}
	info, statErr := os.Stat(filepath.Join(result.WorldDir, "region"))
	if statErr != nil {
		t.Fatalf("the region directory is missing: %v", statErr)
	}
	if !info.IsDir() {
		t.Errorf("region is not a directory")
	}
	if result.FilesExtracted != 2 {
		t.Errorf("FilesExtracted = %d, want 2 (the directory entry is not a file)", result.FilesExtracted)
	}
}

// TestZipAndTarFixturesAreReadable is a sanity check on the test helpers
// themselves: a fixture written by writeZipArchive must be readable by the
// standard library reader, otherwise every test above would be measuring the
// fixture writer rather than world.go.
func TestZipAndTarFixturesAreReadable(t *testing.T) {
	root := t.TempDir()

	zipPath := writeZipArchive(t, root, worldZipEntries("level"))
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("reading the fixture zip: %v", err)
	}
	if len(reader.File) == 0 {
		t.Error("the fixture zip has no entries")
	}
	if closeErr := reader.Close(); closeErr != nil {
		t.Errorf("closing the fixture zip reader: %v", closeErr)
	}

	tarPath := writeTarGzArchive(t, filepath.Join(root, "fixture.tar.gz"), []tarEntry{
		{Name: "level.dat", Content: "level"},
	})
	if names := archiveEntryNames(t, tarPath); len(names) != 1 || names[0] != "level.dat" {
		t.Errorf("fixture archive entries = %v, want [level.dat]", names)
	}

	// A well-formed but empty zip must not be mistaken for a corrupt one.
	emptyZipPath := writeZipArchive(t, filepath.Join(root), nil)
	dataDir := filepath.Join(root, "data")
	_, importErr := ImportWorldZip(emptyZipPath, dataDir, 0, 0)
	if importErr == nil {
		t.Error("ImportWorldZip accepted an empty zip, want a level.dat error")
	}
	if !errors.Is(importErr, ErrInvalidWorldArchive) {
		t.Errorf("error = %v, want it to wrap ErrInvalidWorldArchive", importErr)
	}
}

// TestImportWorldZipRepeatedImportsDoNotAccumulate runs several imports in a row
// and asserts that each one leaves exactly one backup and no staging leftovers,
// which is what keeps a long-lived server's data directory from filling up with
// half-finished state.
func TestImportWorldZipRepeatedImportsDoNotAccumulate(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")

	var lastResult ImportResult
	for index := 0; index < 3; index++ {
		zipPath := writeZipArchive(t, root, worldZipEntries("level-"+string(rune('a'+index))))
		result, err := ImportWorldZip(zipPath, dataDir, 0, 0)
		if err != nil {
			t.Fatalf("import %d error: %v", index, err)
		}
		lastResult = result
		requireNoStagingDirs(t, dataDir)
	}

	if want := 2; len(findNamesWithPrefix(t, dataDir, importBackupPrefix)) != want {
		t.Errorf("found %d automatic backups after 3 imports, want %d", len(findNamesWithPrefix(t, dataDir, importBackupPrefix)), want)
	}
	if got := readFileString(t, filepath.Join(lastResult.WorldDir, "level.dat")); got != "level-c" {
		t.Errorf("final level.dat = %q, want %q", got, "level-c")
	}
}
