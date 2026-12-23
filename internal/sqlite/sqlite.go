// Package sqlite is the cgo binding to the vendored SQLite amalgamation.
//
// It is deliberately a separate package with no project logic: the 260k-line
// sqlite3.c is compiled as part of this package's cgo step, and Go caches that
// per package. Keeping it out of internal/backend means editing backend code no
// longer recompiles SQLite. Locking, transactions and commit accounting stay in
// the caller; this package only exposes raw connection and statement calls and
// is not safe for concurrent use without the caller's own serialization.
package sqlite

/*
#cgo CFLAGS: -I${SRCDIR}/../../third_party/sqlite -DSQLITE_THREADSAFE=1 -DSQLITE_OMIT_LOAD_EXTENSION
#cgo linux CFLAGS: -D_GNU_SOURCE
#include <stdlib.h>
#include "../../third_party/sqlite/sqlite3.c"
// Bump this guard with the external amalgamation to invalidate the Go build cache.
#if SQLITE_VERSION_NUMBER != 3055000
#error "SQLite amalgamation version mismatch"
#endif
static int bind_text_transient(sqlite3_stmt* stmt, int idx, const char* value) {
    return sqlite3_bind_text(stmt, idx, value, -1, SQLITE_TRANSIENT);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

const (
	resultRow  = 100
	resultDone = 101
)

// ErrClosed is returned by every call on a closed (or nil) connection.
var ErrClosed = errors.New("sqlite: connection is closed")

var errStmtFinalized = errors.New("sqlite: statement is finalized")

// Conn is one raw SQLite connection.
type Conn struct {
	ptr *C.sqlite3
}

// Stmt is one prepared statement.
type Stmt struct {
	ptr *C.sqlite3_stmt
}

// Open opens the database at path.
func Open(path string) (*Conn, error) {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	var db *C.sqlite3
	if rc := C.sqlite3_open(cPath, &db); rc != 0 {
		errMsg := C.GoString(C.sqlite3_errmsg(db))
		if db != nil {
			C.sqlite3_close(db)
		}
		return nil, fmt.Errorf("sqlite open: %s", errMsg)
	}
	return &Conn{ptr: db}, nil
}

// Closed reports whether the connection has been closed.
func (c *Conn) Closed() bool { return c == nil || c.ptr == nil }

// Close closes the connection; closing a closed connection is a no-op.
func (c *Conn) Close() error {
	if c.Closed() {
		return nil
	}
	if rc := C.sqlite3_close(c.ptr); rc != 0 {
		return errors.New(C.GoString(C.sqlite3_errmsg(c.ptr)))
	}
	c.ptr = nil
	return nil
}

// Exec runs one or more statements without parameters.
func (c *Conn) Exec(query string) error {
	if c.Closed() {
		return ErrClosed
	}
	cQuery := C.CString(query)
	defer C.free(unsafe.Pointer(cQuery))
	var errMsg *C.char
	if rc := C.sqlite3_exec(c.ptr, cQuery, nil, nil, &errMsg); rc != 0 {
		if errMsg != nil {
			defer C.sqlite3_free(unsafe.Pointer(errMsg))
			return errors.New(C.GoString(errMsg))
		}
		return errors.New(C.GoString(C.sqlite3_errmsg(c.ptr)))
	}
	return nil
}

// Prepare compiles query into a statement.
func (c *Conn) Prepare(query string) (*Stmt, error) {
	if c.Closed() {
		return nil, ErrClosed
	}
	cQuery := C.CString(query)
	defer C.free(unsafe.Pointer(cQuery))
	var stmt *C.sqlite3_stmt
	if rc := C.sqlite3_prepare_v2(c.ptr, cQuery, -1, &stmt, nil); rc != 0 {
		return nil, errors.New(C.GoString(C.sqlite3_errmsg(c.ptr)))
	}
	if stmt == nil {
		return nil, errors.New("sqlite prepare: empty statement")
	}
	return &Stmt{ptr: stmt}, nil
}

// Changes reports the rows modified by the most recent statement.
func (c *Conn) Changes() int {
	if c.Closed() {
		return 0
	}
	return int(C.sqlite3_changes(c.ptr))
}

// Autocommit reports whether the connection is closed or outside an explicit transaction.
func (c *Conn) Autocommit() bool {
	return c.Closed() || C.sqlite3_get_autocommit(c.ptr) != 0
}

// Finalize releases the statement; it is safe to call more than once.
func (s *Stmt) Finalize() {
	if s != nil && s.ptr != nil {
		C.sqlite3_finalize(s.ptr)
		s.ptr = nil
	}
}

// Reset rewinds the statement and clears its bindings.
func (s *Stmt) Reset() error {
	if s == nil || s.ptr == nil {
		return errStmtFinalized
	}
	if rc := C.sqlite3_reset(s.ptr); rc != 0 {
		return fmt.Errorf("sqlite reset: %d", int(rc))
	}
	if rc := C.sqlite3_clear_bindings(s.ptr); rc != 0 {
		return fmt.Errorf("sqlite clear bindings: %d", int(rc))
	}
	return nil
}

// BindAll binds string, int and int64 arguments to parameters 1..n.
func (s *Stmt) BindAll(args ...any) error {
	if s == nil || s.ptr == nil {
		return errStmtFinalized
	}
	for i, arg := range args {
		switch v := arg.(type) {
		case string:
			cValue := C.CString(v)
			rc := C.bind_text_transient(s.ptr, C.int(i+1), cValue)
			C.free(unsafe.Pointer(cValue))
			if rc != 0 {
				return fmt.Errorf("sqlite bind text: %d", int(rc))
			}
		case int:
			if rc := C.sqlite3_bind_int(s.ptr, C.int(i+1), C.int(v)); rc != 0 {
				return fmt.Errorf("sqlite bind int: %d", int(rc))
			}
		case int64:
			if rc := C.sqlite3_bind_int64(s.ptr, C.int(i+1), C.sqlite3_int64(v)); rc != 0 {
				return fmt.Errorf("sqlite bind int64: %d", int(rc))
			}
		default:
			return fmt.Errorf("unsupported sqlite bind type %T", arg)
		}
	}
	return nil
}

// Step advances the statement; it reports true while a row is available.
func (s *Stmt) Step() (bool, error) {
	if s == nil || s.ptr == nil {
		return false, errStmtFinalized
	}
	rc := C.sqlite3_step(s.ptr)
	switch rc {
	case resultRow:
		return true, nil
	case resultDone:
		return false, nil
	default:
		return false, fmt.Errorf("sqlite step: %d", int(rc))
	}
}

// ColumnText returns column index of the current row as text ("" for NULL).
func (s *Stmt) ColumnText(index int) string {
	if s == nil || s.ptr == nil {
		return ""
	}
	text := C.sqlite3_column_text(s.ptr, C.int(index))
	if text == nil {
		return ""
	}
	return C.GoString((*C.char)(unsafe.Pointer(text)))
}

// ColumnInt returns column index of the current row as int.
func (s *Stmt) ColumnInt(index int) int {
	if s == nil || s.ptr == nil {
		return 0
	}
	return int(C.sqlite3_column_int(s.ptr, C.int(index)))
}

// ColumnInt64 returns column index of the current row as int64.
func (s *Stmt) ColumnInt64(index int) int64 {
	if s == nil || s.ptr == nil {
		return 0
	}
	return int64(C.sqlite3_column_int64(s.ptr, C.int(index)))
}
