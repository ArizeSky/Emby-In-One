package backend

import (
	"fmt"
	"os"
	"runtime"
)

// PrivateFileMode returns the file permission for files that carry credentials or
// per-user state: the token store, the captured client identity headers, and the
// state database. Windows has no equivalent of the POSIX owner-only bit, so it
// keeps the default there.
func PrivateFileMode() os.FileMode {
	if runtime.GOOS == "windows" {
		return 0o644
	}
	return 0o600
}

// chmodPrivate applies PrivateFileMode to files a previous run may have created
// world-readable, for example through a permissive umask or an install script.
// Failures are ignored: a missing file simply means there is nothing to tighten.
func chmodPrivate(paths ...string) {
	for _, path := range paths {
		_ = os.Chmod(path, PrivateFileMode())
	}
}

// ensurePrivateDatabaseFile pre-creates the SQLite database file with
// owner-only mode before SQLite opens it, so a permissive umask cannot leave a
// readable window on first run. An existing file is tightened in place. Only the
// main database is created here; SQLite's WAL/SHM/journal siblings are created
// later by SQLite itself and are covered by chmodPrivateStrict after open (and
// again before close).
func ensurePrivateDatabaseFile(dbPath string) error {
	file, err := os.OpenFile(dbPath, os.O_CREATE|os.O_WRONLY, PrivateFileMode())
	if err != nil {
		return fmt.Errorf("create database file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close database file: %w", err)
	}
	if err := os.Chmod(dbPath, PrivateFileMode()); err != nil {
		return fmt.Errorf("chmod database file: %w", err)
	}
	return nil
}

// chmodPrivateStrict applies PrivateFileMode to the database and its current
// siblings. A missing sibling is fine (SQLite has not created it yet or already
// removed it); any other failure is reported so startup can refuse to serve with
// a readable credential store.
func chmodPrivateStrict(paths ...string) error {
	for _, path := range paths {
		if err := os.Chmod(path, PrivateFileMode()); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("chmod %s: %w", path, err)
		}
	}
	return nil
}
