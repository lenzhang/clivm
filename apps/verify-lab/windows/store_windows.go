package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	sqlite      = syscall.NewLazyDLL("winsqlite3.dll")
	openDB      = sqlite.NewProc("sqlite3_open16")
	closeDB     = sqlite.NewProc("sqlite3_close")
	prepare     = sqlite.NewProc("sqlite3_prepare16_v2")
	bindText    = sqlite.NewProc("sqlite3_bind_text16")
	step        = sqlite.NewProc("sqlite3_step")
	finalize    = sqlite.NewProc("sqlite3_finalize")
	columnInt   = sqlite.NewProc("sqlite3_column_int64")
	columnText  = sqlite.NewProc("sqlite3_column_text16")
	columnBytes = sqlite.NewProc("sqlite3_column_bytes16")
)

type task struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
}

type store struct{ path string }

// Each operation opens its own connection. In particular, the verification
// read can only observe tasks committed by a previous connection.
func (s store) run(query string, args ...string) ([]task, error) {
	var db, stmt uintptr
	code, _, _ := openDB.Call(uintptr(unsafe.Pointer(wide(s.path))), uintptr(unsafe.Pointer(&db)))
	if db != 0 {
		defer closeDB.Call(db)
	}
	if code != 0 {
		return nil, fmt.Errorf("open database: SQLite %d", code)
	}
	code, _, _ = prepare.Call(db, uintptr(unsafe.Pointer(wide(query))), ^uintptr(0), uintptr(unsafe.Pointer(&stmt)), 0)
	if code != 0 {
		return nil, fmt.Errorf("prepare: SQLite %d", code)
	}
	defer finalize.Call(stmt)
	for i, arg := range args {
		// SQLITE_TRANSIENT copies the UTF-16 buffer before returning.
		code, _, _ = bindText.Call(stmt, uintptr(i+1), uintptr(unsafe.Pointer(wide(arg))), ^uintptr(0), ^uintptr(0))
		if code != 0 {
			return nil, fmt.Errorf("bind: SQLite %d", code)
		}
	}
	rows := []task{}
	for {
		code, _, _ = step.Call(stmt)
		switch code {
		case 101: // SQLITE_DONE
			return rows, nil
		case 100: // SQLITE_ROW
			id, _, _ := columnInt.Call(stmt, 0)
			n, _, _ := columnBytes.Call(stmt, 1)
			ptr, _, _ := columnText.Call(stmt, 1)
			if ptr == 0 {
				return nil, fmt.Errorf("missing task title")
			}
			buf := make([]uint16, n/2+1)
			kernel.NewProc("RtlMoveMemory").Call(uintptr(unsafe.Pointer(&buf[0])), ptr, n)
			title := syscall.UTF16ToString(buf)
			rows = append(rows, task{int64(id), title})
		default:
			return nil, fmt.Errorf("step: SQLite %d", code)
		}
	}
}

func (s store) tasks() ([]task, error) {
	return s.run("SELECT id, title FROM tasks ORDER BY id")
}
