package backend

import (
	"os"
	"path/filepath"
	"runtime"
)

// WriteFileAtomic writes data to path through a temporary file and an atomic rename, so
// an interrupted or failed write cannot leave a truncated file behind. It is exported for
// the CLI, which rewrites tokens.json while no server instance is running.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}
	if runtime.GOOS != "windows" {
		_ = tmpFile.Chmod(mode)
	}
	if _, err := tmpFile.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	// A root-run CLI (the SSH menu's --reset-password) must not leave the
	// renamed file root-owned: the service runs as an unprivileged user and
	// would fail to read its config on the next start.
	preserveOwner(tmpPath, path)
	if err := replaceFile(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(path, mode)
	}
	// The rename itself is atomic, but its directory entry is only durable after
	// the parent directory is fsynced. Without this a crash can leave the old
	// name (or no name) even though the write returned success.
	syncParentDir(dir)
	return nil
}

func replaceFile(tmpPath, path string) error {
	if err := os.Rename(tmpPath, path); err == nil {
		return nil
	} else if runtime.GOOS != "windows" {
		return err
	}
	// Windows cannot atomically replace an existing file with os.Rename. Move the
	// old file aside first, put the new one in place, and only then delete the old
	// one: a crash leaves either the old or the new name, never neither.
	backup := path + ".old"
	_ = os.Remove(backup)
	if err := os.Rename(path, backup); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Rename(backup, path)
		return err
	}
	_ = os.Remove(backup)
	return nil
}

// syncParentDir fsyncs a directory so a completed rename survives a crash. It is
// best-effort on platforms/filesystems that do not permit syncing a directory
// (the rename itself already succeeded); Windows has no directory fsync.
func syncParentDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	handle, err := os.Open(dir)
	if err != nil {
		return
	}
	defer handle.Close()
	_ = handle.Sync()
}
