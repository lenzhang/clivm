package main

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

const wmProbe = 0x8001

var replies = make(chan any, 1)

// The serial reader never accesses Win32 state. SendMessage marshals
// each request to the window thread, where geometry and state agree.
func serve(hwnd uintptr, port string) {
	h, err := syscall.CreateFile(wide("\\\\.\\"+port), syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return
	}
	file := os.NewFile(uintptr(h), port)
	defer file.Close()
	timeouts := [5]uint32{20, 0, 0, 0, 3000}
	if ok, _, _ := kernel.NewProc("SetCommTimeouts").Call(file.Fd(), uintptr(unsafe.Pointer(&timeouts))); ok == 0 {
		return
	}
	scan := bufio.NewScanner(file)
	enc := json.NewEncoder(file)
	for scan.Scan() {
		var sql uintptr
		switch strings.TrimSpace(scan.Text()) {
		case "tree":
		case "sql":
			sql = 1
		default:
			if enc.Encode(map[string]string{"error": "expected tree or sql"}) != nil {
				return
			}
			continue
		}
		if call(user, "SendMessageW", hwnd, wmProbe, sql, 0) == 0 {
			return
		}
		if enc.Encode(<-replies) != nil {
			return
		}
	}
}

func (a *app) probe(sql bool) any {
	if sql {
		rows, err := a.db.tasks()
		if err != nil {
			return map[string]string{"error": err.Error()}
		}
		a.last = "SQLite • " + countLabel(len(rows)) + " persisted"
		a.refresh()
		return map[string]any{"rows": rows}
	}
	var origin point
	clientToScreen.Call(a.hwnd, uintptr(unsafe.Pointer(&origin)))
	boxes := map[string]rect{}
	for _, c := range a.controls() {
		r := a.pixels(c.box)
		boxes[c.id] = rect{r.L + origin.X, r.T + origin.Y, r.R + origin.X, r.B + origin.Y}
	}
	var frame rect
	getWindowRect.Call(a.hwnd, uintptr(unsafe.Pointer(&frame)))
	if !a.modal {
		var r rect
		getWindowRect.Call(a.edit, uintptr(unsafe.Pointer(&r)))
		boxes["input_task"] = r
	}
	return map[string]any{
		"screen": []uintptr{call(user, "GetSystemMetrics", 0), call(user, "GetSystemMetrics", 1)},
		"window": frame, "controls": boxes, "counter": a.counter, "tasks": a.tasks,
		"dark": a.dark, "sync": a.sync, "selected": a.selected, "modal": a.modal, "last": a.last,
		"input": a.input(),
	}
}

var (
	clientToScreen = user.NewProc("ClientToScreen")
	getWindowRect  = user.NewProc("GetWindowRect")
)

// For guests without a serial driver, write one numbered reply per probe
// to an existing file on a virtual FAT drive. The host only reads this drive.
func (a *app) publish(sql bool) error {
	a.sequence++
	data, err := json.Marshal(struct {
		Sequence uint64
		Result   any
	}{a.sequence, a.probe(sql)})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(a.exchange, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.WriteAt(append(data, '\n'), 0); err != nil {
		return err
	}
	return f.Sync()
}
