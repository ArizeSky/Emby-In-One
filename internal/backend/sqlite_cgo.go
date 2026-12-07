package backend

/*
#cgo CFLAGS: -I${SRCDIR}/../../third_party/sqlite -DSQLITE_THREADSAFE=1 -DSQLITE_OMIT_LOAD_EXTENSION
#cgo linux CFLAGS: -D_GNU_SOURCE
#include <stdlib.h>
#include "../../third_party/sqlite/sqlite3.c"
static int bind_text_transient(sqlite3_stmt* stmt, int idx, const char* value) {
    return sqlite3_bind_text(stmt, idx, value, -1, SQLITE_TRANSIENT);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"
)

const (
	sqliteRow  = 100
	sqliteDone = 101
)

type sqliteDB struct {
	ptr *C.sqlite3

	// mu serializes every statement issued on this handle. All stores share one
	// SQLite connection, and both transactions and the cursor state of a
	// stepping SELECT are connection-scoped: without mutual exclusion a read
	// stepping rows while another store's transaction is open sees that
	// transaction's uncommitted rows (and its statement interleaving), and an
	// autocommit write issued while a transaction is open lands inside it and
	// is silently rolled back (or committed early) with it.
	//
	// Readers take the lock shared; single write statements and whole
	// transactions take it exclusive.
	mu sync.RWMutex

	// commitObserver, when installed, is called once per durable commit: an
	// explicit transaction COMMIT (true) or a single-statement autocommit write
	// (false). A test or benchmark installs it to count transactions instead of
	// inferring them from timings. Production leaves it nil and pays one atomic
	// load per commit.
	commitObserver atomic.Pointer[func(explicitTransaction bool)]

	// rollbackFailures counts ROLLBACK statements that failed to abort a
	// transaction. A failed rollback can leave the shared connection inside an
	// open transaction, so the count and last error are the diagnostic surface
	// for that state (withWriteTx retries nothing: retrying an unverified
	// rollback on a shared handle is not safe).
	rollbackFailures  atomic.Int64
	lastRollbackError atomic.Pointer[string]

	// rollbackFault is a test seam: when set, the deferred ROLLBACK is treated as
	// failed without executing it, so tests can exercise the unrecoverable path.
	// Production leaves it nil.
	rollbackFault atomic.Pointer[error]

	// poisoned marks a connection whose last ROLLBACK failed: the real transaction
	// state is unknown, so neither reads nor writes may continue on this handle.
	// It is latched for the lifetime of the process: only a restart can prove the
	// connection is usable again.
	poisonReason atomic.Pointer[string]
}

// errDatabaseStateUnknown is returned once a failed rollback has poisoned this
// shared connection. Continuing would execute statements under an unknown
// transaction state (uncommitted rows, leaked locks, silent rollback on close).
var errDatabaseStateUnknown = errors.New("database connection state is unknown after a failed rollback; restart required")

// dbStateError returns the latched unknown-state error, or nil while the
// connection is still trustworthy.
func (db *sqliteDB) dbStateError() error {
	if reason := db.poisonReason.Load(); reason != nil {
		return fmt.Errorf("%w: %s", errDatabaseStateUnknown, *reason)
	}
	return nil
}

// setRollbackFault installs a synthetic rollback failure for tests.
func (db *sqliteDB) setRollbackFault(err error) {
	if db == nil {
		return
	}
	if err == nil {
		db.rollbackFault.Store(nil)
		return
	}
	db.rollbackFault.Store(&err)
}

// noteCommit reports one durable commit to the installed observer, if any.
func (db *sqliteDB) noteCommit(explicitTransaction bool) {
	if observer := db.commitObserver.Load(); observer != nil {
		(*observer)(explicitTransaction)
	}
}

type sqliteStmt struct {
	ptr *C.sqlite3_stmt
}

func openSQLite(path string) (*sqliteDB, error) {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	var db *C.sqlite3
	if rc := C.sqlite3_open(cPath, &db); rc != 0 {
		errMsg := C.GoString(C.sqlite3_errmsg(db))
		if db != nil {
			_ = closeSQLite(&sqliteDB{ptr: db})
		}
		return nil, fmt.Errorf("sqlite open: %s", errMsg)
	}
	handle := &sqliteDB{ptr: db}
	// Defense in depth: the write lock above already serializes writers, but a busy
	// timeout keeps a second connection (or a future one) from failing instantly.
	if err := handle.exec(`
		PRAGMA busy_timeout = 5000;
		PRAGMA temp_store = MEMORY;
		PRAGMA cache_size = -16000;
	`); err != nil {
		_ = closeSQLite(handle)
		return nil, fmt.Errorf("sqlite connection settings: %w", err)
	}
	return handle, nil
}

// errSQLiteClosed is returned by every entry point used after closeSQLite, so
// late readers/writers fail cleanly instead of dereferencing the closed handle.
var errSQLiteClosed = errors.New("sqlite: connection is closed")

func (db *sqliteDB) checkStateLocked() error {
	if db.ptr == nil {
		return errSQLiteClosed
	}
	return db.dbStateError()
}

// withReadLock runs fn while holding the connection's read lock. Use it for
// SELECT statements and their stepping loops: a read in progress must not
// interleave with another store's open transaction on this shared connection,
// or it can observe that transaction's uncommitted rows.
func (db *sqliteDB) withReadLock(fn func() error) error {
	if db == nil {
		return errors.New("sqlite: nil database handle")
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	if err := db.checkStateLocked(); err != nil {
		return err
	}
	return fn()
}

// withWriteLock runs fn while holding the connection's write lock exclusively.
// Use it for single write statements so they cannot interleave with another
// store's open transaction or with a read in progress.
func (db *sqliteDB) withWriteLock(fn func() error) error {
	if db == nil {
		return errors.New("sqlite: nil database handle")
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.checkStateLocked(); err != nil {
		return err
	}
	return fn()
}

// withWriteTx runs fn inside BEGIN IMMEDIATE ... COMMIT under the connection's
// exclusive lock. Every multi-statement write must go through here so other
// stores cannot slip autocommit statements into (or lose theirs to) our
// transaction, and no read can step rows inside it.
//
// Lock order is store.mu -> db.mu. Nothing inside fn may call back into a
// store, so db.mu is only ever held for one statement, one transaction, or
// one read.
//
// The rollback is registered immediately after a successful BEGIN and is
// released only by a confirmed COMMIT: when fn returns an error (or panics),
// the connection is rolled back on the same goroutine before the lock is
// released. Without that, a panic recovered by net/http would leave the
// shared connection inside an open transaction, and every later
// BEGIN IMMEDIATE would fail until the process restarted.
func (db *sqliteDB) withWriteTx(fn func() error) error {
	return db.withWriteLock(func() (retErr error) {
		if err := db.exec(`BEGIN IMMEDIATE`); err != nil {
			return err
		}
		committed := false
		defer func() {
			// SQLite can roll back some errors itself, including ON CONFLICT ROLLBACK.
			if committed || C.sqlite3_get_autocommit(db.ptr) != 0 {
				return
			}
			// fn failed or panicked after BEGIN. The panic is not recovered
			// here: it keeps propagating to the caller after the rollback.
			rbErr := error(nil)
			if fault := db.rollbackFault.Load(); fault != nil {
				rbErr = *fault
			} else {
				rbErr = db.exec(`ROLLBACK`)
			}
			if rbErr != nil {
				msg := rbErr.Error()
				db.rollbackFailures.Add(1)
				db.lastRollbackError.Store(&msg)
				if C.sqlite3_get_autocommit(db.ptr) != 0 {
					return
				}
				db.poisonReason.Store(&msg)
				stateErr := fmt.Errorf("%w: %v", errDatabaseStateUnknown, rbErr)
				if retErr == nil {
					retErr = stateErr
				} else {
					// Keep both facts inspectable: callers may match their business
					// error, while errors.Is(err, errDatabaseStateUnknown) must also
					// work so health/diagnostic layers can recognize the poisoned
					// connection.
					retErr = errors.Join(retErr, stateErr)
				}
			}
		}()
		if err := fn(); err != nil {
			return err
		}
		if err := db.exec(`COMMIT`); err != nil {
			return err
		}
		committed = true
		db.noteCommit(true)
		return nil
	})
}

// rollbackFailureCount reports how many ROLLBACK statements issued by
// withWriteTx failed. A non-zero count means the shared connection may still be
// inside a transaction; it exists so tests and future health reporting can
// detect that state instead of inferring it from later statement failures.
func (db *sqliteDB) rollbackFailureCount() int64 {
	if db == nil {
		return 0
	}
	return db.rollbackFailures.Load()
}

// lastRollbackFailure returns the most recent rollback error message, if any.
func (db *sqliteDB) lastRollbackFailure() string {
	if db == nil {
		return ""
	}
	if msg := db.lastRollbackError.Load(); msg != nil {
		return *msg
	}
	return ""
}

// writeParams runs a parameterized write statement under the connection write lock.
func (db *sqliteDB) writeParams(query string, args ...any) error {
	return db.withWriteLock(func() error {
		if err := db.execParams(query, args...); err != nil {
			return err
		}
		db.noteCommit(false)
		return nil
	})
}

// changes reports how many rows the most recent statement on this handle
// modified. Callers must already hold the connection lock (withWriteLock or
// withWriteTx), so no other store's statement can move the counter in between.
// It is how an INSERT OR IGNORE tells an insert from an ignored conflict.
func (db *sqliteDB) changes() int {
	if db == nil || db.ptr == nil {
		return 0
	}
	return int(C.sqlite3_changes(db.ptr))
}

// writeStatements runs the autocommit statement(s) of one logical row under the
// connection write lock and reports the group once as a commit. It is only used
// for a single row: N autocommit statements cost N commits, so a multi-row group
// goes through withWriteTx instead.
//
// Today every call site performs exactly one effective write: the historical
// "insert, then realign a stale row" pair was folded into one UPSERT (see
// watch_store.go execProgressRow), and the remaining callers persist one row
// each. The helper is kept for the commit accounting and the single write-lock
// section, not because a second statement is expected. If a future caller needs
// more than one statement, use withWriteTx so a failure cannot leave a half
// written row.
func (db *sqliteDB) writeStatements(fn func() error) error {
	if err := db.withWriteLock(fn); err != nil {
		return err
	}
	db.noteCommit(false)
	return nil
}

func closeSQLite(db *sqliteDB) error {
	if db == nil {
		return nil
	}
	// Close runs under the connection's exclusive lock (sqlite_cgo contract):
	// no reader or writer can be mid-statement, in-flight reads finish first,
	// and every later entry returns errSQLiteClosed instead of dereferencing
	// the closed handle. Callers converge: once ptr is nil, Close is a no-op.
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.ptr == nil {
		return nil
	}
	if rc := C.sqlite3_close(db.ptr); rc != 0 {
		return errors.New(C.GoString(C.sqlite3_errmsg(db.ptr)))
	}
	db.ptr = nil
	return nil
}

func (db *sqliteDB) exec(query string) error {
	if db == nil || db.ptr == nil {
		return errSQLiteClosed
	}
	cQuery := C.CString(query)
	defer C.free(unsafe.Pointer(cQuery))
	var errMsg *C.char
	if rc := C.sqlite3_exec(db.ptr, cQuery, nil, nil, &errMsg); rc != 0 {
		if errMsg != nil {
			defer C.sqlite3_free(unsafe.Pointer(errMsg))
			return errors.New(C.GoString(errMsg))
		}
		return errors.New(C.GoString(C.sqlite3_errmsg(db.ptr)))
	}
	return nil
}

// queryText runs a single-row, single-column read under the connection read
// lock and returns the value as text. It exists for introspection statements
// (PRAGMA journal_mode and similar) whose result must be verified instead of
// assumed; the caller never sees the statement pointer.
func (db *sqliteDB) queryText(query string) (string, error) {
	var value string
	err := db.withReadLock(func() error {
		var err error
		value, err = db.queryTextLocked(query)
		return err
	})
	return value, err
}

func (db *sqliteDB) queryTextLocked(query string) (string, error) {
	stmt, err := db.prepare(query)
	if err != nil {
		return "", err
	}
	defer stmt.finalize()
	hasRow, err := stmt.step()
	if err != nil {
		return "", err
	}
	if !hasRow {
		return "", errors.New("sqlite: query returned no row")
	}
	return stmt.columnText(0), nil
}

// execParams runs a write query with parameterized arguments to prevent SQL injection.
func (db *sqliteDB) execParams(query string, args ...any) error {
	stmt, err := db.prepare(query)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(args...); err != nil {
		return err
	}
	if _, err := stmt.step(); err != nil {
		return err
	}
	return nil
}

func (db *sqliteDB) prepare(query string) (*sqliteStmt, error) {
	if db == nil || db.ptr == nil {
		return nil, errSQLiteClosed
	}
	cQuery := C.CString(query)
	defer C.free(unsafe.Pointer(cQuery))
	var stmt *C.sqlite3_stmt
	if rc := C.sqlite3_prepare_v2(db.ptr, cQuery, -1, &stmt, nil); rc != 0 {
		return nil, errors.New(C.GoString(C.sqlite3_errmsg(db.ptr)))
	}
	return &sqliteStmt{ptr: stmt}, nil
}

func (stmt *sqliteStmt) finalize() {
	if stmt != nil && stmt.ptr != nil {
		C.sqlite3_finalize(stmt.ptr)
		stmt.ptr = nil
	}
}

func (stmt *sqliteStmt) reset() error {
	if rc := C.sqlite3_reset(stmt.ptr); rc != 0 {
		return fmt.Errorf("sqlite reset: %d", int(rc))
	}
	if rc := C.sqlite3_clear_bindings(stmt.ptr); rc != 0 {
		return fmt.Errorf("sqlite clear bindings: %d", int(rc))
	}
	return nil
}

// exec runs one write and leaves the statement ready for the next row.
func (stmt *sqliteStmt) exec(args ...any) error {
	if err := stmt.bindAll(args...); err != nil {
		return err
	}
	if _, err := stmt.step(); err != nil {
		return err
	}
	return stmt.reset()
}

func (stmt *sqliteStmt) bindAll(args ...any) error {
	for i, arg := range args {
		switch v := arg.(type) {
		case string:
			cValue := C.CString(v)
			if rc := C.bind_text_transient(stmt.ptr, C.int(i+1), cValue); rc != 0 {
				C.free(unsafe.Pointer(cValue))
				return fmt.Errorf("sqlite bind text: %d", int(rc))
			}
			C.free(unsafe.Pointer(cValue))
		case int:
			if rc := C.sqlite3_bind_int(stmt.ptr, C.int(i+1), C.int(v)); rc != 0 {
				return fmt.Errorf("sqlite bind int: %d", int(rc))
			}
		case int64:
			if rc := C.sqlite3_bind_int64(stmt.ptr, C.int(i+1), C.sqlite3_int64(v)); rc != 0 {
				return fmt.Errorf("sqlite bind int64: %d", int(rc))
			}
		default:
			return fmt.Errorf("unsupported sqlite bind type %T", arg)
		}
	}
	return nil
}

func (stmt *sqliteStmt) step() (bool, error) {
	rc := C.sqlite3_step(stmt.ptr)
	switch rc {
	case sqliteRow:
		return true, nil
	case sqliteDone:
		return false, nil
	default:
		return false, fmt.Errorf("sqlite step: %d", int(rc))
	}
}

func (stmt *sqliteStmt) columnText(index int) string {
	text := C.sqlite3_column_text(stmt.ptr, C.int(index))
	if text == nil {
		return ""
	}
	return C.GoString((*C.char)(unsafe.Pointer(text)))
}

func (stmt *sqliteStmt) columnInt(index int) int {
	return int(C.sqlite3_column_int(stmt.ptr, C.int(index)))
}

func (stmt *sqliteStmt) columnInt64(index int) int64 {
	return int64(C.sqlite3_column_int64(stmt.ptr, C.int(index)))
}
