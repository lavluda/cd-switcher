package profile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Rename is a variable so tests can cut a switch off at any of its steps.
var Rename = os.Rename

// denylist names top-level entries in Claude Desktop's data dir that are pure
// caches / telemetry. They are never copied into or out of a snapshot — Claude
// regenerates them — which keeps snapshots small and avoids copying large,
// volatile cache trees.
var denylist = map[string]bool{
	"Cache":             true,
	"Code Cache":        true,
	"GPUCache":          true,
	"DawnGraphiteCache": true,
	"DawnWebGPUCache":   true,
	"blob_storage":      true,
	"Shared Dictionary": true,
	"Crashpad":          true,
	"sentry":            true,
	"pending-uploads":   true,
	"VideoDecodeStats":  true,
	// vm_bundles is Claude Desktop's local sandbox VM image (claudevm.bundle /
	// rootfs.img). It is regenerable runtime state, not account identity, but
	// runs to many gigabytes — copying it per profile bloats snapshots and can
	// exhaust the disk mid-switch. Claude rebuilds it on demand after a swap.
	"vm_bundles": true,
}

// Capture copies the live Claude data dir into the snapshot dir for a profile,
// replacing any previous snapshot. Cache/telemetry entries (see denylist) are
// skipped. The destination is built fresh so entries deleted in the live dir do
// not linger in the snapshot.
func Capture(liveDir, snapshotDir string) error {
	// Copy into a sibling first so a failed copy (disk full, unreadable file)
	// leaves the previous snapshot in place.
	tmp := snapshotDir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return fmt.Errorf("clear snapshot: %w", err)
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	if err := copyTree(liveDir, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	if err := os.RemoveAll(snapshotDir); err != nil {
		return fmt.Errorf("clear snapshot: %w", err)
	}
	return Rename(tmp, snapshotDir)
}

// Restore copies a profile snapshot over the live Claude data dir. Live cache
// entries are left untouched; every non-cache live entry is removed first so
// the result exactly matches the snapshot, then the snapshot is copied in.
//
// On any error after mutation begins, the caller is expected to roll back from
// the backup created by BackupLive.
func Restore(snapshotDir, liveDir string) error {
	if err := os.MkdirAll(liveDir, 0o700); err != nil {
		return err
	}
	if err := clearNonCache(liveDir); err != nil {
		return fmt.Errorf("clear live: %w", err)
	}
	return copyTree(snapshotDir, liveDir)
}

// PartialBackup is where a backup is while it is being made or put back. One
// under its final name is therefore always whole, also after a crash.
func PartialBackup(backupDir string) string { return backupDir + ".part" }

// BackupLive moves the live dir's non-cache entries into backupDir so a failed
// Restore can be undone. backupDir must not already exist.
func BackupLive(liveDir, backupDir string) error {
	part := PartialBackup(backupDir)
	for _, dir := range []string{backupDir, part} {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(part, 0o700); err != nil {
		return err
	}
	if err := MoveLive(liveDir, part, func(string) bool { return true }); err != nil {
		return err
	}
	return Rename(part, backupDir)
}

// MoveLive moves the live dir's non-cache entries that pick accepts into dst.
func MoveLive(liveDir, dst string, pick func(name string) bool) error {
	entries, err := os.ReadDir(liveDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if skipEntry(e.Name()) || !pick(e.Name()) {
			continue
		}
		if err := Rename(filepath.Join(liveDir, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// RollbackLive restores a backup produced by BackupLive, undoing a partial
// Restore. It clears whatever the failed Restore wrote, then moves the backup
// back into place.
func RollbackLive(backupDir, liveDir string) error {
	if err := clearNonCache(liveDir); err != nil {
		return err
	}
	if err := Rename(backupDir, PartialBackup(backupDir)); err != nil {
		return err
	}
	return ReturnPartial(backupDir, liveDir)
}

// ReturnPartial moves whatever BackupLive had moved so far back into the live
// dir and leaves entries it had not reached alone, for a backup cut short.
func ReturnPartial(backupDir, liveDir string) error {
	part := PartialBackup(backupDir)
	entries, err := os.ReadDir(part)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		dst := filepath.Join(liveDir, e.Name())
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
		if err := Rename(filepath.Join(part, e.Name()), dst); err != nil {
			return err
		}
	}
	return os.RemoveAll(part)
}

// clearNonCache removes every top-level entry in dir except denylisted caches.
func clearNonCache(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if skipEntry(e.Name()) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// copyTree copies the non-denylisted top-level entries of src into dst,
// recursing into directories. Symlinks are skipped (Claude's data dir contains
// none of interest, and copying them as files would be wrong).
func copyTree(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if skipEntry(e.Name()) {
			continue
		}
		if err := copyEntry(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func copyEntry(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return nil // skip symlinks
	case info.IsDir():
		if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
			return err
		}
		children, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, c := range children {
			if err := copyEntry(filepath.Join(src, c.Name()), filepath.Join(dst, c.Name())); err != nil {
				return err
			}
		}
		return nil
	case info.Mode().IsRegular():
		return copyFile(src, dst, info)
	default:
		return nil // sockets/devices: nothing meaningful to copy
	}
}

func copyFile(src, dst string, info os.FileInfo) error {
	if tryCloneFile(src, dst) {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
