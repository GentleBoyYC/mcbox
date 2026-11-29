package infra

// World archives: discovery, import, backup and restore of a Minecraft world
// directory.
//
// This file exists because "upload your world.zip and we'll host it" is the most
// dangerous operation mcbox performs. The archive arrives from the user's
// browser, is unpacked by a process that may be running as root, and lands in a
// bind-mounted ./data directory that a container then reads. Three things follow
// from that, and they shape every function here:
//
//  1. Zip Slip. A crafted archive can carry "../", absolute or UNC entry names,
//     or a symbolic link that a later entry writes through. All of those are
//     rejected with the ErrZipSlip sentinel before a single byte is written, and
//     the resulting path is re-verified against the extraction root on the real
//     filesystem, not just on the archive name.
//  2. Never touch the live world until the new one is proven good. Everything is
//     extracted into a sibling staging directory, validated (it must contain
//     level.dat), and only then renamed into place. A failed import therefore
//     leaves the previous world bit-for-bit intact and leaves no staging
//     directory behind.
//  3. Ownership. The itzg/minecraft-server container runs its server process as
//     UID/GID 1000 and must be able to write the world it is told to load, so
//     the staged tree is handed to AlignOwnership before it is renamed into
//     place. rename(2) preserves ownership, which means a chown failure can
//     never leave a half-owned live world: it aborts the import instead.
//
// Only the standard library is used, and only filesystem primitives are touched,
// so the same code runs on the Linux deployment target and on the Windows
// developer laptop.

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var (
	// ErrZipSlip reports an archive entry that would be written outside the
	// directory the archive is extracted into, or an entry whose type (symbolic
	// link, hard link) makes exactly that possible one step later.
	//
	// It is a sentinel so callers can tell "this archive is trying to write to
	// /etc/passwd" apart from "this archive is corrupt" without matching on
	// error strings. Every error returned by this file keeps the sentinel in its
	// chain, so errors.Is(err, ErrZipSlip) works through the wrapping.
	ErrZipSlip = errors.New("archive entry escapes the extraction root")

	// ErrInvalidWorldArchive reports an archive that cannot be used as a world:
	// truncated, not a zip or gzip stream at all (the usual result of an upload
	// that was interrupted), unreadable, or not containing level.dat in a layout
	// Minecraft can load.
	ErrInvalidWorldArchive = errors.New("not a usable Minecraft world archive")

	// ErrArchiveTooLarge reports an archive whose expanded contents exceed
	// maxImportBytes. It guards against a decompression bomb, where a few
	// kilobytes of deflate data would otherwise be able to fill the host's disk.
	ErrArchiveTooLarge = errors.New("archive expands beyond the import size limit")

	// maxImportBytes caps the number of uncompressed bytes a single archive may
	// produce. 8 GiB is far above any real world (a heavily explored one is a few
	// hundred MiB) and far below the point where a small VPS runs out of disk.
	//
	// It is a variable, not a constant, only so tests can lower it and exercise
	// the guard without writing gigabytes of fixture data.
	maxImportBytes int64 = 8 << 30
)

const (
	// liveWorldDirName is the directory inside the data directory that the
	// server actually loads.
	liveWorldDirName = "world"

	// prefix of the throwaway directory an import or restore extracts into.
	stagingPrefixImport  = ".mcbox-import-"
	stagingPrefixRestore = ".mcbox-restore-"

	// prefix of the directory the previous world is moved to.
	importBackupPrefix  = "world.bak-"
	restoreBackupPrefix = "world.before-restore-"

	// Name prefix/suffix of a created backup archive and the timestamp layout
	// used inside it. The layout is intentionally lexicographically sortable and
	// free of characters Windows rejects in filenames.
	backupFilePrefix      = "world-"
	backupFileSuffix      = ".tar.gz"
	backupTimestampLayout = "20060102-150405"

	// backupTempSuffix is appended to a backup while it is still being written,
	// so an interrupted backup never matches backupFileSuffix and is therefore
	// never offered as a restorable archive.
	backupTempSuffix = ".partial"

	// levelDataFileName is the file every loadable Minecraft world has. Its exact
	// lower-case spelling matters: the server runs on Linux, where the lookup is
	// case-sensitive.
	levelDataFileName = "level.dat"

	// maxLevelDatDepth is the deepest location that counts as "usable": the
	// archive root (depth 0) or exactly one wrapper directory (depth 1). Both
	// layouts are extremely common - a zip of a Bukkit server bundles the folder,
	// while "select the files inside MyWorld" produces the flat form.
	maxLevelDatDepth = 1

	// maxLevelDatSearchDepth bounds the diagnostic scan for a misplaced
	// level.dat. It exists only to produce a better error message, so it does not
	// need to cover pathological archives.
	maxLevelDatSearchDepth = 6

	// Permission bits handed to freshly created files and directories. Archive
	// modes are preserved in spirit (executable stays executable) but masked to
	// these values, because an archive created on Windows can carry mode 0 and a
	// 0o444 file would leave the server unable to rewrite its own region files.
	permArchiveFile      = os.FileMode(0o644)
	permArchiveExec      = os.FileMode(0o755)
	permArchiveDirectory = os.FileMode(0o755)

	// maxUniquePathAttempts bounds the search for a free "world.bak-<time>" (or
	// backup archive) name. Reaching it means the directory is full of previous
	// copies, which is worth reporting rather than looping on.
	maxUniquePathAttempts = 1000
)

// CandidateZip is one archive on the host that might contain a world to import.
type CandidateZip struct {
	Path      string    // absolute path of the archive
	SizeBytes int64     // size of the archive file itself, not of its contents
	ModTime   time.Time // modification time, used to order the candidates
}

// ImportResult describes what ImportWorldZip actually did on disk, so the caller
// can report it without re-inspecting the filesystem.
type ImportResult struct {
	WorldDir         string // the resulting <dataDir>/world
	BackupPath       string // where the replaced world was moved to; empty when there was no previous world
	FilesExtracted   int    // regular files written into the new world
	BytesExtracted   int64  // uncompressed bytes written into the new world
	PermissionsFixed bool   // true when ownership was aligned to a non-zero uid/gid
}

// BackupEntry is one world archive on disk, either created by CreateBackup or
// discovered by ListBackups.
type BackupEntry struct {
	Path      string    // absolute path of the .tar.gz file
	SizeBytes int64     // size of the archive on disk
	ModTime   time.Time // modification time, used to order the entries
}

// ScanCandidateZips lists the .zip files directly inside dir, newest first.
//
// The scan is deliberately shallow (dir only, never its subdirectories) and
// deliberately dumb: it does not open any archive, because it runs while the
// user is still choosing, and a half-uploaded zip must not be able to make the
// picker fail. Validation happens in ImportWorldZip.
//
// Only regular files whose name ends in ".zip" (any case) are reported.
// Symbolic links are skipped rather than followed, so a link to a file elsewhere
// on the host can never show up as an import candidate. Ties on modification
// time are broken by path, which keeps the order stable across runs.
//
// A missing directory is an error with an actionable hint; a directory without
// zips is normal and yields an empty slice with a nil error.
func ScanCandidateZips(dir string) ([]CandidateZip, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("scanning %s for world zips: %w (check that the directory exists and is readable)", dir, err)
	}

	candidates := make([]CandidateZip, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil, fmt.Errorf("inspecting %s while scanning for world zips: %w", joinPath(dir, entry.Name()), infoErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(entry.Name()), ".zip") {
			continue
		}
		absolute, absErr := filepath.Abs(joinPath(dir, entry.Name()))
		if absErr != nil {
			return nil, fmt.Errorf("resolving %s to an absolute path: %w", joinPath(dir, entry.Name()), absErr)
		}
		candidates = append(candidates, CandidateZip{
			Path:      absolute,
			SizeBytes: info.Size(),
			ModTime:   info.ModTime(),
		})
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if !candidates[i].ModTime.Equal(candidates[j].ModTime) {
			return candidates[i].ModTime.After(candidates[j].ModTime)
		}
		return candidates[i].Path < candidates[j].Path
	})
	return candidates, nil
}

// ImportWorldZip safely replaces <dataDir>/world with the contents of zipPath.
//
// The order of operations is the whole point of the function:
//
//  1. The archive is opened and every entry name is validated against the
//     staging root (ErrZipSlip) before anything is written.
//  2. The contents are extracted into <dataDir>/.mcbox-import-<unixnano>, never
//     into the live world, under the maxImportBytes budget.
//  3. The staging tree is validated: it must contain level.dat at the archive
//     root or inside exactly one wrapper directory (ErrInvalidWorldArchive).
//  4. AlignOwnership is applied to the staged tree. Doing it before the rename
//     is what makes the operation all-or-nothing: a chown failure aborts the
//     import while the live world is still untouched, and the rename that
//     follows carries the ownership along.
//  5. The previous <dataDir>/world, if any, is renamed to
//     <dataDir>/world.bak-<timestamp> and the staging tree is renamed into
//     place. If the second rename fails the backup is rolled back.
//
// Any error before step 5 leaves the previous world exactly as it was and
// removes the staging directory. The returned ImportResult reports what landed
// on disk, including where the automatic backup went.
//
// uid/gid are handed to AlignOwnership: pass the UID/GID the container runs as
// (1000, 1000 for itzg/minecraft-server), or (0, 0) to leave ownership alone.
func ImportWorldZip(zipPath, dataDir string, uid, gid int) (result ImportResult, err error) {
	if strings.TrimSpace(zipPath) == "" {
		return result, errors.New("importing world: zip path is empty")
	}
	if strings.TrimSpace(dataDir) == "" {
		return result, errors.New("importing world: data directory is empty")
	}
	if uid < 0 || gid < 0 {
		return result, fmt.Errorf("importing world: uid %d and gid %d must not be negative", uid, gid)
	}
	if maxImportBytes <= 0 {
		return result, errors.New("importing world: the import size limit is not configured")
	}

	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return result, fmt.Errorf("resolving data directory %s: %w", dataDir, err)
	}
	if _, err := EnsureDir(absDataDir, permArchiveDirectory); err != nil {
		return result, err
	}

	// A failure to open the central directory is the normal outcome of an upload
	// that was interrupted halfway, so it gets its own actionable message.
	archive, err := zip.OpenReader(zipPath)
	if err != nil {
		return result, fmt.Errorf("opening world zip %s: %w (%w; the upload may be incomplete or the file is not a zip archive)",
			zipPath, err, ErrInvalidWorldArchive)
	}
	defer func() {
		if closeErr := archive.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("closing world zip %s: %w", zipPath, closeErr)
		}
	}()

	stagingDir, err := createStagingDir(absDataDir, stagingPrefixImport)
	if err != nil {
		return result, err
	}
	// A failed import must never leave a staging directory (or a half-written
	// world) behind. After a successful rename the directory no longer exists, so
	// this is a no-op on the happy path.
	defer func() {
		if cleanupErr := os.RemoveAll(stagingDir); cleanupErr != nil {
			cleanupFailure := fmt.Errorf("removing the import staging directory %s: %w", stagingDir, cleanupErr)
			if err == nil {
				err = cleanupFailure
			} else {
				err = errors.Join(err, cleanupFailure)
			}
		}
	}()

	summary, err := extractZipSafely(archive.File, stagingDir)
	if err != nil {
		return result, fmt.Errorf("importing world from %s: %w", zipPath, err)
	}

	// The streamed byte count is cross-checked against what actually landed on
	// disk: a zip entry can declare a smaller size than it really expands to, and
	// the limit has to hold for the bytes that occupy the disk.
	onDiskBytes, err := DirSizeBytes(stagingDir)
	if err != nil {
		return result, fmt.Errorf("measuring the extracted world from %s: %w", zipPath, err)
	}
	if onDiskBytes > maxImportBytes {
		return result, fmt.Errorf("%w: the extracted files from %s occupy %d bytes, the limit is %d",
			ErrArchiveTooLarge, zipPath, onDiskBytes, maxImportBytes)
	}

	contentRoot, err := locateWorldRoot(stagingDir)
	if err != nil {
		return result, fmt.Errorf("importing world from %s: %w", zipPath, err)
	}

	if err := AlignOwnership(contentRoot, uid, gid); err != nil {
		return result, fmt.Errorf("importing world from %s: %w", zipPath, err)
	}

	liveWorld := joinPath(absDataDir, liveWorldDirName)
	backupPath, err := swapWorldIntoPlace(contentRoot, liveWorld, absDataDir, importBackupPrefix)
	if err != nil {
		return result, fmt.Errorf("importing world from %s: %w", zipPath, err)
	}

	return ImportResult{
		WorldDir:         liveWorld,
		BackupPath:       backupPath,
		FilesExtracted:   summary.files,
		BytesExtracted:   summary.bytes,
		PermissionsFixed: uid > 0 || gid > 0,
	}, nil
}

// CreateBackup archives <dataDir>/world into a timestamped .tar.gz inside
// backupDir and returns the entry describing it.
//
// The archive is named world-<yyyyMMdd-HHMMSS>.tar.gz, which sorts
// lexicographically in the same order as it sorts by time and contains no
// character that Windows rejects. Only the live world directory is archived:
// stale world.bak-* and .mcbox-* directories next to it are not swept in, so a
// backup does not grow by a copy of every previous import.
//
// The archive is written to a .partial file and renamed into place, so an
// interrupted or failed backup can never be mistaken for a complete one, and
// ListBackups never offers it.
//
// Symbolic links and special files inside the world are skipped rather than
// archived: restoring one would recreate a link that points wherever it pointed
// on the machine that created it.
func CreateBackup(dataDir, backupDir string) (BackupEntry, error) {
	var entry BackupEntry

	if strings.TrimSpace(dataDir) == "" {
		return entry, errors.New("creating world backup: data directory is empty")
	}
	if strings.TrimSpace(backupDir) == "" {
		return entry, errors.New("creating world backup: backup directory is empty")
	}

	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return entry, fmt.Errorf("resolving data directory %s: %w", dataDir, err)
	}
	worldDir := joinPath(absDataDir, liveWorldDirName)
	info, err := os.Stat(worldDir)
	if err != nil {
		return entry, fmt.Errorf("backing up the world in %s: %w (run the server once so it creates a world, or point mcbox at the right data directory)", worldDir, err)
	}
	if !info.IsDir() {
		return entry, fmt.Errorf("backing up the world in %s: it exists but is not a directory", worldDir)
	}

	absBackupDir, err := filepath.Abs(backupDir)
	if err != nil {
		return entry, fmt.Errorf("resolving backup directory %s: %w", backupDir, err)
	}
	if _, err := EnsureDir(absBackupDir, permArchiveDirectory); err != nil {
		return entry, err
	}

	// The uniqueness suffix goes before the extension, not after it: a name like
	// "world-20240101-000000.tar.gz-2" would no longer match backupFileSuffix and
	// ListBackups would silently skip a perfectly good archive.
	baseName := joinPath(absBackupDir, backupFilePrefix+time.Now().Format(backupTimestampLayout))
	destination, err := worldUniquePath(baseName, backupFileSuffix)
	if err != nil {
		return entry, err
	}
	tempPath := destination + backupTempSuffix

	if err := writeBackupArchive(worldDir, tempPath); err != nil {
		return entry, err
	}
	// Only now does the archive become visible under its final name.
	if err := os.Rename(tempPath, destination); err != nil {
		return entry, fmt.Errorf("publishing world backup %s: %w (the archive was written but could not be renamed into place)", destination, err)
	}

	created, err := os.Stat(destination)
	if err != nil {
		return entry, fmt.Errorf("inspecting the new world backup %s: %w", destination, err)
	}
	return BackupEntry{Path: destination, SizeBytes: created.Size(), ModTime: created.ModTime()}, nil
}

// ListBackups lists the world backups directly inside backupDir, newest first.
//
// The scan is non-recursive and only accepts files ending in ".tar.gz", so the
// .partial files of an in-flight backup and anything a user dropped in a
// subdirectory are never offered as a restorable archive. Symbolic links are
// skipped for the same reason ScanCandidateZips skips them.
//
// A directory without backups is normal and yields an empty slice with a nil
// error; a missing directory is an error, because at that point either the path
// is wrong or no backup was ever created.
func ListBackups(backupDir string) ([]BackupEntry, error) {
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return nil, fmt.Errorf("listing world backups in %s: %w (has a backup ever been created, and is that the right path?)", backupDir, err)
	}

	backups := make([]BackupEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil, fmt.Errorf("inspecting %s while listing world backups: %w", joinPath(backupDir, entry.Name()), infoErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(entry.Name()), backupFileSuffix) {
			continue
		}
		absolute, absErr := filepath.Abs(joinPath(backupDir, entry.Name()))
		if absErr != nil {
			return nil, fmt.Errorf("resolving %s to an absolute path: %w", joinPath(backupDir, entry.Name()), absErr)
		}
		backups = append(backups, BackupEntry{
			Path:      absolute,
			SizeBytes: info.Size(),
			ModTime:   info.ModTime(),
		})
	}

	sort.SliceStable(backups, func(i, j int) bool {
		if !backups[i].ModTime.Equal(backups[j].ModTime) {
			return backups[i].ModTime.After(backups[j].ModTime)
		}
		return backups[i].Path < backups[j].Path
	})
	return backups, nil
}

// RestoreBackup replaces <dataDir>/world with the contents of a backup archive.
//
// The current world is never deleted, only renamed: it moves to
// <dataDir>/world.before-restore-<timestamp> before the restored world is
// swapped in, so a restore can always be undone by hand.
//
// The archive is fully validated before the live world is touched: it is read
// as a tar.gz stream into a staging directory, every entry is checked for
// traversal, absolute paths and link entries (ErrZipSlip), and the result must
// contain level.dat. Only then does the live directory move aside. If any of
// that fails, the error is returned and the live world is left exactly as it
// was - there is no code path that half-replaces it.
//
// uid/gid are handed to AlignOwnership, exactly as in ImportWorldZip; pass
// (1000, 1000) for the itzg/minecraft-server container, or (0, 0) to leave
// ownership alone.
func RestoreBackup(backupPath, dataDir string, uid, gid int) (err error) {
	if strings.TrimSpace(backupPath) == "" {
		return errors.New("restoring world backup: backup path is empty")
	}
	if strings.TrimSpace(dataDir) == "" {
		return errors.New("restoring world backup: data directory is empty")
	}
	if uid < 0 || gid < 0 {
		return fmt.Errorf("restoring world backup: uid %d and gid %d must not be negative", uid, gid)
	}
	if maxImportBytes <= 0 {
		return errors.New("restoring world backup: the import size limit is not configured")
	}

	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return fmt.Errorf("resolving data directory %s: %w", dataDir, err)
	}
	if _, err := os.Stat(backupPath); err != nil {
		return fmt.Errorf("restoring world from %s: %w (is that the right backup path?)", backupPath, err)
	}
	if _, err := EnsureDir(absDataDir, permArchiveDirectory); err != nil {
		return err
	}

	stagingDir, err := createStagingDir(absDataDir, stagingPrefixRestore)
	if err != nil {
		return err
	}
	// Same guarantee as an import: a failed restore leaves no staging directory
	// behind. The live world has not been touched at this point.
	defer func() {
		if cleanupErr := os.RemoveAll(stagingDir); cleanupErr != nil {
			cleanupFailure := fmt.Errorf("removing the restore staging directory %s: %w", stagingDir, cleanupErr)
			if err == nil {
				err = cleanupFailure
			} else {
				err = errors.Join(err, cleanupFailure)
			}
		}
	}()

	summary, err := extractBackupArchive(backupPath, stagingDir)
	if err != nil {
		return fmt.Errorf("restoring world from %s: %w", backupPath, err)
	}
	if summary.files == 0 {
		return fmt.Errorf("restoring world from %s: %w (the archive contains no files)",
			backupPath, ErrInvalidWorldArchive)
	}

	contentRoot, err := locateWorldRoot(stagingDir)
	if err != nil {
		return fmt.Errorf("restoring world from %s: %w", backupPath, err)
	}
	if err := AlignOwnership(contentRoot, uid, gid); err != nil {
		return fmt.Errorf("restoring world from %s: %w", backupPath, err)
	}

	liveWorld := joinPath(absDataDir, liveWorldDirName)
	if _, err := swapWorldIntoPlace(contentRoot, liveWorld, absDataDir, restoreBackupPrefix); err != nil {
		return fmt.Errorf("restoring world from %s: %w", backupPath, err)
	}
	return nil
}

// createStagingDir creates a fresh, uniquely named throwaway directory inside
// dataDir and returns its absolute path.
func createStagingDir(dataDir, prefix string) (string, error) {
	stagingDir := joinPath(dataDir, fmt.Sprintf("%s%d", prefix, time.Now().UnixNano()))
	created, err := EnsureDir(stagingDir, permArchiveDirectory)
	if err != nil {
		return "", err
	}
	if !created {
		return "", fmt.Errorf("creating the staging directory %s: it already exists (remove it and retry)", stagingDir)
	}
	return stagingDir, nil
}

// worldExtractionSummary counts what an extraction actually wrote.
type worldExtractionSummary struct {
	files int
	bytes int64
}

// extractZipSafely writes every entry of a zip archive into root and reports the
// number of regular files and bytes written.
//
// Every entry is validated before its data is read, so a hostile archive is
// rejected without having written anything from the offending entry. Directory
// entries are created; symbolic links, hard links and special files abort the
// extraction with ErrZipSlip, because a link is the second half of the classic
// two-step escape (write a link, then write a file through it).
func extractZipSafely(entries []*zip.File, root string) (worldExtractionSummary, error) {
	var summary worldExtractionSummary

	for _, entry := range entries {
		if entry == nil {
			continue
		}
		destination, err := safeArchiveEntryPath(root, entry.Name)
		if err != nil {
			return summary, err
		}

		mode := entry.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			return summary, fmt.Errorf("%w: zip entry %q is a symbolic link; link entries are rejected because a later entry written through the link would escape %s",
				ErrZipSlip, entry.Name, root)
		case mode&(os.ModeDevice|os.ModeCharDevice|os.ModeNamedPipe|os.ModeSocket|os.ModeIrregular) != 0:
			return summary, fmt.Errorf("%w: zip entry %q is a device, pipe or socket, not a regular file or directory",
				ErrZipSlip, entry.Name)
		}

		if worldIsDirectoryEntry(entry.Name, mode) {
			if mkErr := os.MkdirAll(destination, permArchiveDirectory); mkErr != nil {
				return summary, fmt.Errorf("creating directory %s for zip entry %q: %w", destination, entry.Name, mkErr)
			}
			continue
		}

		written, err := extractZipFileEntry(entry, root, destination, summary.bytes)
		if err != nil {
			return summary, err
		}
		summary.files++
		summary.bytes += written
	}
	return summary, nil
}

// extractZipFileEntry writes one regular file entry, enforcing the remaining
// byte budget of maxImportBytes.
func extractZipFileEntry(entry *zip.File, root, destination string, alreadyWritten int64) (written int64, err error) {
	remaining := maxImportBytes - alreadyWritten
	if remaining <= 0 {
		return 0, fmt.Errorf("%w: the archive already expands to %d bytes, the limit is %d",
			ErrArchiveTooLarge, alreadyWritten, maxImportBytes)
	}

	// The link check runs before MkdirAll: creating a parent directory through a
	// pre-existing link would already write outside the root.
	if err := worldRejectSymlinkedPath(root, destination); err != nil {
		return 0, err
	}
	if mkErr := os.MkdirAll(filepath.Dir(destination), permArchiveDirectory); mkErr != nil {
		return 0, fmt.Errorf("creating the parent of %s for zip entry %q: %w", destination, entry.Name, mkErr)
	}

	reader, err := entry.Open()
	if err != nil {
		return 0, fmt.Errorf("%w: opening zip entry %q: %w (the archive is corrupt)", ErrInvalidWorldArchive, entry.Name, err)
	}
	defer func() {
		if closeErr := reader.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("closing zip entry %q: %w", entry.Name, closeErr)
		}
	}()

	target, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, worldSanitizeFileMode(entry.Mode()))
	if err != nil {
		return 0, fmt.Errorf("creating %s for zip entry %q: %w (is the disk full?)", destination, entry.Name, err)
	}
	defer func() {
		if closeErr := target.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("closing %s: %w", destination, closeErr)
		}
	}()

	// The reader is allowed one byte past the budget so that a file which exactly
	// fills the budget can be told apart from one that overflows it.
	probeLimit := remaining
	if probeLimit < 1<<62 {
		probeLimit++
	}
	written, err = io.Copy(target, &io.LimitedReader{R: reader, N: probeLimit})
	if err != nil {
		return written, fmt.Errorf("writing %s for zip entry %q: %w (is the disk full?)", destination, entry.Name, err)
	}
	if written > remaining {
		return written, fmt.Errorf("%w: zip entry %q expands past the remaining budget of %d bytes (limit %d)",
			ErrArchiveTooLarge, entry.Name, remaining, maxImportBytes)
	}
	return written, nil
}

// safeArchiveEntryPath maps an archive entry name to an absolute destination
// inside root, or refuses it with ErrZipSlip.
//
// The checks are deliberately redundant, because each one covers a case the
// others miss:
//
//   - NUL bytes and empty names are rejected outright;
//   - backslashes are treated as separators, so "..\\..\\evil" is caught on
//     Linux too and cannot become a legitimate file name there;
//   - a leading "/" is absolute (POSIX), a name whose second byte is ':' is a
//     Windows drive path ("C:\\x" and the drive-relative "C:x"), and
//     filepath.VolumeName catches volumes and UNC prefixes ("\\\\server\\share")
//     on the platforms that have them;
//   - ".." is rejected as any path component, not only as a leading one, which
//     is what defeats "a/../../evil.txt" - the name a naive prefix check lets
//     through because it does start with the extraction root;
//   - the joined and cleaned result is re-checked against root with filepath.Rel,
//     so anything that still resolves upwards is refused;
//   - filepath.IsLocal adds the platform's own notion of a local relative path
//     (reserved device names such as NUL on Windows, for instance).
func safeArchiveEntryPath(root, rawName string) (string, error) {
	if strings.ContainsRune(rawName, 0) {
		return "", fmt.Errorf("%w: an entry name contains a NUL byte", ErrZipSlip)
	}
	if strings.TrimSpace(rawName) == "" {
		return "", fmt.Errorf("%w: an entry has an empty name", ErrZipSlip)
	}
	normalized := strings.ReplaceAll(rawName, `\`, "/")
	if strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("%w: entry %q is an absolute path", ErrZipSlip, rawName)
	}
	if len(normalized) >= 2 && normalized[1] == ':' {
		return "", fmt.Errorf("%w: entry %q is a Windows drive path", ErrZipSlip, rawName)
	}
	if filepath.VolumeName(rawName) != "" || filepath.IsAbs(rawName) {
		return "", fmt.Errorf("%w: entry %q is an absolute or volume-qualified path", ErrZipSlip, rawName)
	}
	for _, part := range strings.Split(normalized, "/") {
		if part == ".." {
			return "", fmt.Errorf("%w: entry %q contains a \"..\" path component", ErrZipSlip, rawName)
		}
	}

	relative := filepath.FromSlash(normalized)
	if !filepath.IsLocal(relative) {
		return "", fmt.Errorf("%w: entry %q is not a local path inside the extraction root", ErrZipSlip, rawName)
	}

	destination := filepath.Clean(filepath.Join(root, relative))
	if !worldPathInsideRoot(root, destination) {
		return "", fmt.Errorf("%w: entry %q resolves to %s, which is outside %s", ErrZipSlip, rawName, destination, root)
	}
	return destination, nil
}

// worldPathInsideRoot reports whether destination is root or sits below it after
// lexical cleanup.
func worldPathInsideRoot(root, destination string) bool {
	relative, err := filepath.Rel(root, destination)
	if err != nil {
		return false
	}
	if relative == "." {
		return true
	}
	if filepath.IsAbs(relative) {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// worldRejectSymlinkedPath refuses to write destination when any existing
// component between root and destination is a symbolic link.
//
// This is the second half of the link defence: link *entries* are rejected, so
// the staging tree should never contain one, but a staging directory that
// survived a crash could, and the cost of checking is one Lstat per directory
// level.
func worldRejectSymlinkedPath(root, destination string) error {
	relative, err := filepath.Rel(root, destination)
	if err != nil || !worldPathInsideRoot(root, destination) {
		return fmt.Errorf("%w: %s is not inside %s", ErrZipSlip, destination, root)
	}
	if relative == "." {
		return nil
	}

	current := root
	parts := strings.Split(relative, string(filepath.Separator))
	for index, part := range parts {
		current = joinPath(current, part)
		info, statErr := os.Lstat(current)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				// Nothing exists from here on, and everything below this point is
				// created by us, so there is no link left to write through.
				return nil
			}
			return fmt.Errorf("inspecting %s before extraction: %w", current, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s is a symbolic link; refusing to write through it", ErrZipSlip, current)
		}
		if index < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("extracting into %s: %s exists and is not a directory", root, current)
		}
	}
	return nil
}

// worldIsDirectoryEntry reports whether an archive entry describes a directory.
func worldIsDirectoryEntry(name string, mode os.FileMode) bool {
	if mode.IsDir() {
		return true
	}
	return strings.HasSuffix(name, "/") || strings.HasSuffix(name, `\`)
}

// worldSanitizeFileMode masks an archive-provided mode to 0o644 or 0o755.
//
// Read-only and write-only bits from the archive are deliberately not honoured:
// archives produced on Windows frequently carry mode 0, and a world file the
// server cannot rewrite is exactly the failure this package exists to avoid.
func worldSanitizeFileMode(mode os.FileMode) os.FileMode {
	if mode.Perm()&0o111 != 0 {
		return permArchiveExec
	}
	return permArchiveFile
}

// locateWorldRoot returns the directory inside the extracted tree that holds
// level.dat, or an error explaining why the tree is not a world.
//
// Depth policy: level.dat must be at the archive root (depth 0) or inside
// exactly one wrapper directory (depth 1), which are the two layouts real world
// archives use - a zip of a server directory bundles "MyWorld/", while zipping
// the contents of the folder produces the flat form. Anything deeper is
// rejected rather than guessed at, because a wrong guess silently hosts an empty
// world; the error names the depth so the user can re-zip correctly.
func locateWorldRoot(root string) (string, error) {
	if worldFileExists(joinPath(root, levelDataFileName)) {
		return root, nil
	}
	if wrapper, ok := worldSingleSubdirectory(root); ok {
		if worldFileExists(joinPath(wrapper, levelDataFileName)) {
			return wrapper, nil
		}
	}

	relative, depth, found := worldFindLevelDat(root, maxLevelDatSearchDepth)
	switch {
	case found && depth > maxLevelDatDepth:
		return "", fmt.Errorf("%w: level.dat sits %d directories deep (%s); a world archive must have level.dat at its root or inside a single wrapper directory such as MyWorld/level.dat",
			ErrInvalidWorldArchive, depth, relative)
	case found:
		return "", describeUnusableLevelDat(root, relative)
	}
	if caseVariant, ok := worldFindLevelDatNameCaseVariant(root); ok {
		return "", fmt.Errorf("%w: the archive contains %q; Minecraft looks for exactly %q, and the server filesystem is case-sensitive",
			ErrInvalidWorldArchive, caseVariant, levelDataFileName)
	}
	return "", fmt.Errorf("%w: no level.dat was found at the archive root or in a single wrapper directory beneath it (a world archive contains level.dat, region/ and usually DIM-1/ or DIM1/)",
		ErrInvalidWorldArchive)
}

// describeUnusableLevelDat explains why a level.dat that sits at a legal depth
// still cannot be used, instead of reporting a generic failure.
func describeUnusableLevelDat(root, relativePath string) error {
	target := filepath.Clean(filepath.Join(root, filepath.FromSlash(relativePath)))
	if info, err := os.Lstat(target); err == nil {
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("%w: %s is a symbolic link, not the world's level.dat", ErrInvalidWorldArchive, relativePath)
		case info.IsDir():
			return fmt.Errorf("%w: %s is a directory, but level.dat must be a regular file", ErrInvalidWorldArchive, relativePath)
		case !info.Mode().IsRegular():
			return fmt.Errorf("%w: %s is not a regular file", ErrInvalidWorldArchive, relativePath)
		}
	}
	// Several candidates at a legal depth (two sibling directories that both look
	// like a world, for instance). Picking one would be a coin flip, so refuse.
	return fmt.Errorf("%w: level.dat was found at %s, but the archive layout is ambiguous: it must be at the archive root or inside a single wrapper directory",
		ErrInvalidWorldArchive, relativePath)
}

// worldFileExists reports whether path is an existing regular file, without
// following a symbolic link.
func worldFileExists(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

// worldSingleSubdirectory returns the only subdirectory of root, if root holds
// exactly one. Loose files next to it are allowed: an archive of
// "MyWorld/level.dat" plus a stray "readme.txt" is still an unambiguous layout.
func worldSingleSubdirectory(root string) (string, bool) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", false
	}
	only := ""
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if only != "" {
			return "", false
		}
		only = joinPath(root, entry.Name())
	}
	return only, only != ""
}

// worldFindLevelDat finds the shallowest exact "level.dat" under root, within
// maxDepth directories of it, and returns its path relative to root plus its
// depth (0 = directly inside root).
//
// It only feeds diagnostics: an unreadable tree leaves found=false, and the
// caller falls back to its generic "no level.dat" error rather than reporting a
// walk error that the user cannot act on.
func worldFindLevelDat(root string, maxDepth int) (relativePath string, depth int, found bool) {
	bestDepth := maxDepth + 1
	walkErr := walkFiles(root, func(path string, entry os.DirEntry) error {
		if entry.IsDir() || entry.Name() != levelDataFileName {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		currentDepth := strings.Count(filepath.ToSlash(relative), "/")
		if currentDepth < bestDepth {
			bestDepth, relativePath, depth, found = currentDepth, relative, currentDepth, true
		}
		return nil
	})
	if walkErr != nil {
		return "", 0, false
	}
	return relativePath, depth, found
}

// worldFindLevelDatNameCaseVariant looks for a file whose name only differs from
// level.dat in case, which is the usual reason an otherwise plausible archive
// fails to load on Linux.
func worldFindLevelDatNameCaseVariant(root string) (string, bool) {
	found := ""
	_ = walkFiles(root, func(path string, entry os.DirEntry) error {
		if entry.IsDir() || found != "" {
			return nil
		}
		if entry.Name() == levelDataFileName || !strings.EqualFold(entry.Name(), levelDataFileName) {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		found = relative
		return nil
	})
	return found, found != ""
}

// swapWorldIntoPlace moves the current live world aside and renames contentRoot
// into its place, rolling the backup back if the second rename fails.
//
// moveAsidePrefix decides what the previous world is called: an import uses
// world.bak-<time>, a restore uses world.before-restore-<time>, so a user can
// tell from the directory name which operation produced it.
//
// It returns the path the previous world was moved to, or an empty string when
// there was no previous world. The caller has already validated contentRoot and
// aligned its ownership; both directories live inside dataDir, so both renames
// stay on one filesystem and cannot degrade into a copy.
func swapWorldIntoPlace(contentRoot, liveWorld, dataDir, moveAsidePrefix string) (string, error) {
	movedAside, err := worldMoveAside(liveWorld, dataDir, moveAsidePrefix)
	if err != nil {
		return "", err
	}

	if renameErr := os.Rename(contentRoot, liveWorld); renameErr != nil {
		if movedAside == "" {
			return "", fmt.Errorf("moving the extracted world into %s: %w", liveWorld, renameErr)
		}
		if rollbackErr := os.Rename(movedAside, liveWorld); rollbackErr != nil {
			return "", fmt.Errorf("moving the extracted world into %s: %w; rolling the previous world back from %s also failed: %v",
				liveWorld, renameErr, movedAside, rollbackErr)
		}
		return "", fmt.Errorf("moving the extracted world into %s: %w (the previous world was restored)", liveWorld, renameErr)
	}
	return movedAside, nil
}

// worldMoveAside renames the live world, if it exists, to a timestamped
// neighbour named after prefix, and returns the new path ("" when there was
// nothing to move).
func worldMoveAside(liveWorld, dataDir, prefix string) (string, error) {
	if _, err := os.Lstat(liveWorld); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("inspecting %s: %w", liveWorld, err)
	}

	movedTo, err := worldUniquePath(joinPath(dataDir, prefix+time.Now().Format(backupTimestampLayout)), "")
	if err != nil {
		return "", err
	}
	if err := os.Rename(liveWorld, movedTo); err != nil {
		return "", fmt.Errorf("moving the existing world %s aside to %s: %w (stop the server first: a running server keeps its world files open)",
			liveWorld, movedTo, err)
	}
	return movedTo, nil
}

// worldUniquePath returns path+suffix if it does not exist yet, otherwise the
// first free "path-2"+suffix, "path-3"+suffix, ... variant.
//
// Two operations inside the same second (a manual retry, for example) therefore
// cannot overwrite an existing directory or archive. The suffix is always kept
// last so that the result still ends in ".tar.gz" and ListBackups keeps seeing
// it.
func worldUniquePath(path, suffix string) (string, error) {
	candidate := path + suffix
	for attempt := 2; attempt <= maxUniquePathAttempts; attempt++ {
		_, err := os.Lstat(candidate)
		if err == nil {
			candidate = fmt.Sprintf("%s-%d%s", path, attempt, suffix)
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("checking whether %s is free: %w", candidate, err)
		}
		return candidate, nil
	}
	return "", fmt.Errorf("finding a free name for %s%s: more than %d variants already exist (clean up the directory and retry)",
		path, suffix, maxUniquePathAttempts)
}

// writeBackupArchive writes the world at worldDir into path as a gzip-compressed
// tar stream, creating path exclusively.
func writeBackupArchive(worldDir, path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, permArchiveFile)
	if err != nil {
		return fmt.Errorf("creating world backup %s: %w (is the backup directory writable?)", path, err)
	}
	published := false
	defer func() {
		if !published {
			// A half-written archive must not survive the failure: it would look
			// like a candidate backup to anything but ListBackups.
			_ = os.Remove(path)
		}
	}()

	if _, _, err := writeWorldArchive(worldDir, file); err != nil {
		_ = file.Close()
		return fmt.Errorf("writing world backup %s: %w", path, err)
	}
	// Flush to disk before the rename so an interrupted machine leaves either a
	// complete archive or a .partial file, never a published yet-empty one.
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("flushing world backup %s to disk: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("closing world backup %s: %w", path, err)
	}
	published = true
	return nil
}

// writeWorldArchive streams worldDir into output as tar.gz and reports how many
// regular files and uncompressed bytes it contains.
func writeWorldArchive(worldDir string, output io.Writer) (files int, bytes int64, err error) {
	gzipWriter := gzip.NewWriter(output)
	tarWriter := tar.NewWriter(gzipWriter)
	defer func() {
		// Closed in the reverse order of construction: both trailers are part of
		// the archive, so a failure here means the backup is unusable and must
		// surface even when the walk succeeded.
		if closeErr := tarWriter.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("finishing the tar stream for %s: %w", worldDir, closeErr)
		}
		if closeErr := gzipWriter.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("finishing the gzip stream for %s: %w", worldDir, closeErr)
		}
	}()

	walkErr := walkFiles(worldDir, func(path string, entry os.DirEntry) error {
		relative, relErr := filepath.Rel(worldDir, path)
		if relErr != nil {
			return fmt.Errorf("locating %s inside %s: %w", path, worldDir, relErr)
		}
		name := filepath.ToSlash(relative)
		info, infoErr := entry.Info()
		if infoErr != nil {
			return fmt.Errorf("inspecting %s: %w", path, infoErr)
		}

		if entry.IsDir() {
			header := &tar.Header{
				Typeflag: tar.TypeDir,
				Name:     name + "/",
				Mode:     int64(permArchiveDirectory),
				ModTime:  info.ModTime(),
			}
			if headerErr := tarWriter.WriteHeader(header); headerErr != nil {
				return fmt.Errorf("adding directory %s to the world backup: %w", name, headerErr)
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			// Symbolic links and special files are skipped: restoring a link would
			// recreate a pointer to wherever it pointed on the source machine.
			return nil
		}
		if addErr := worldAddFileToArchive(tarWriter, path, name, info); addErr != nil {
			return addErr
		}
		files++
		bytes += info.Size()
		return nil
	})
	if walkErr != nil {
		return files, bytes, walkErr
	}
	return files, bytes, nil
}

// worldAddFileToArchive appends the regular file at path to the tar stream.
func worldAddFileToArchive(tarWriter *tar.Writer, path, name string, info os.FileInfo) (err error) {
	header := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     int64(worldSanitizeFileMode(info.Mode())),
		Size:     info.Size(),
		ModTime:  info.ModTime(),
	}
	if err := tarWriter.WriteHeader(header); err != nil {
		return fmt.Errorf("adding %s to the world backup: %w", name, err)
	}

	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("opening %s to add it to the world backup: %w", path, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("closing %s after adding it to the world backup: %w", path, closeErr)
		}
	}()

	if _, err := io.Copy(tarWriter, file); err != nil {
		return fmt.Errorf("copying %s into the world backup: %w (is the backup directory on a full disk?)", path, err)
	}
	return nil
}

// extractBackupArchive writes every entry of a tar.gz world backup into root and
// reports the number of regular files and bytes written.
//
// The same protection as the zip path applies, because the tar format has the
// same attacks and two more: entries with ".." or absolute names, symbolic link
// entries, hard link entries (which can point at any path on the host), and
// device or fifo entries.
func extractBackupArchive(archivePath, root string) (summary worldExtractionSummary, err error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return summary, fmt.Errorf("opening world backup %s: %w", archivePath, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("closing world backup %s: %w", archivePath, closeErr)
		}
	}()

	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return summary, fmt.Errorf("reading world backup %s: %w (%w; the file is not a gzip stream, so the archive is empty or corrupt)",
			archivePath, err, ErrInvalidWorldArchive)
	}
	defer func() {
		if closeErr := gzipReader.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("closing the gzip stream of %s: %w", archivePath, closeErr)
		}
	}()

	tarReader := tar.NewReader(gzipReader)
	for {
		header, nextErr := tarReader.Next()
		if errors.Is(nextErr, io.EOF) {
			return summary, nil
		}
		if nextErr != nil {
			return summary, fmt.Errorf("reading world backup %s: %w (%w; the archive is truncated or corrupt)",
				archivePath, nextErr, ErrInvalidWorldArchive)
		}
		if header == nil {
			continue
		}
		if entryErr := extractTarEntry(tarReader, header, root, &summary); entryErr != nil {
			return summary, entryErr
		}
	}
}

// extractTarEntry writes one validated tar entry into root, enforcing the
// maxImportBytes budget across the whole archive.
func extractTarEntry(payload io.Reader, header *tar.Header, root string, summary *worldExtractionSummary) error {
	switch header.Typeflag {
	case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
		// Extended-header records are consumed by archive/tar itself and carry no
		// file content. Reaching one is harmless.
		return nil
	case tar.TypeSymlink:
		return fmt.Errorf("%w: backup entry %q is a symbolic link to %q; link entries are rejected because a later entry written through the link would escape %s",
			ErrZipSlip, header.Name, header.Linkname, root)
	case tar.TypeLink:
		return fmt.Errorf("%w: backup entry %q is a hard link to %q; hard links are rejected because they can point outside %s",
			ErrZipSlip, header.Name, header.Linkname, root)
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		return fmt.Errorf("%w: backup entry %q is a device or named pipe, not a regular file", ErrInvalidWorldArchive, header.Name)
	case tar.TypeDir, tar.TypeReg:
		// Validated below, like every other writable entry.
	default:
		return fmt.Errorf("%w: backup entry %q has unsupported type %q", ErrInvalidWorldArchive, header.Name, string(header.Typeflag))
	}

	destination, err := safeArchiveEntryPath(root, header.Name)
	if err != nil {
		return err
	}

	if header.Typeflag == tar.TypeDir {
		if mkErr := os.MkdirAll(destination, permArchiveDirectory); mkErr != nil {
			return fmt.Errorf("creating directory %s for backup entry %q: %w", destination, header.Name, mkErr)
		}
		return nil
	}

	remaining := maxImportBytes - summary.bytes
	if remaining <= 0 {
		return fmt.Errorf("%w: the archive already expands to %d bytes, the limit is %d",
			ErrArchiveTooLarge, summary.bytes, maxImportBytes)
	}
	if err := worldRejectSymlinkedPath(root, destination); err != nil {
		return err
	}
	if mkErr := os.MkdirAll(filepath.Dir(destination), permArchiveDirectory); mkErr != nil {
		return fmt.Errorf("creating the parent of %s for backup entry %q: %w", destination, header.Name, mkErr)
	}

	mode := permArchiveFile
	if header.Mode >= 0 {
		mode = worldSanitizeFileMode(os.FileMode(header.Mode))
	}
	target, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("creating %s for backup entry %q: %w (is the disk full?)", destination, header.Name, err)
	}

	probeLimit := remaining
	if probeLimit < 1<<62 {
		probeLimit++
	}
	written, copyErr := io.Copy(target, &io.LimitedReader{R: payload, N: probeLimit})
	closeErr := target.Close()
	if copyErr != nil {
		return fmt.Errorf("writing %s for backup entry %q: %w (is the disk full?)", destination, header.Name, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("closing %s for backup entry %q: %w", destination, header.Name, closeErr)
	}
	if written > remaining {
		return fmt.Errorf("%w: backup entry %q expands past the remaining budget of %d bytes (limit %d)",
			ErrArchiveTooLarge, header.Name, remaining, maxImportBytes)
	}

	summary.files++
	summary.bytes += written
	return nil
}
