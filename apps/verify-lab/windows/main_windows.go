package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

var (
	user         = syscall.NewLazyDLL("user32.dll")
	kernel       = syscall.NewLazyDLL("kernel32.dll")
	gdi          = syscall.NewLazyDLL("gdi32.dll")
	common       = syscall.NewLazyDLL("comctl32.dll")
	dwm          = syscall.NewLazyDLL("dwmapi.dll")
	createWindow = user.NewProc("CreateWindowExW")
	getText      = user.NewProc("GetWindowTextW")
	setText      = user.NewProc("SetWindowTextW")
	lab          = app{last: "Ready"}
)

type point struct{ X, Y int32 }
type rect struct{ L, T, R, B int32 }
type message struct {
	window  uintptr
	id      uint32
	w, l    uintptr
	time    uint32
	pt      point
	private uint32
}
type windowClass struct {
	style                              uint32
	callback                           uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menu, name                         *uint16
}

func wide(s string) *uint16 { return syscall.StringToUTF16Ptr(s) }

// Only integer arguments and native handles pass through this helper.
// Go pointers are converted directly at the LazyProc.Call boundary.
func call(d *syscall.LazyDLL, name string, args ...uintptr) uintptr {
	r, _, _ := d.NewProc(name).Call(args...)
	return r
}

type app struct {
	exchange                         string
	sequence                         uint64
	hwnd, edit, editBrush            uintptr
	fonts                            map[int]uintptr
	scale                            int
	db                               store
	last, pressed, hover             string
	counter, tasks, selected, offset int
	dark, sync, modal                bool
	wheel                            int
	dragY, dragOffset                int
}

func (a *app) px(n int32) int32   { return (n*int32(a.scale) + 500) / 1000 }
func (a *app) pixels(r rect) rect { return rect{a.px(r.L), a.px(r.T), a.px(r.R), a.px(r.B)} }

func main() {
	runtime.LockOSThread()
	port := flag.String("port", "", "serve tree and sql on the selected guest COM port")
	exchange := flag.String("exchange", "", "F8 writes the tree and F9 writes SQL results to a guest exchange file")
	flag.Parse()
	lab.exchange = *exchange
	if *port != "" && (*port != "COM1" && *port != "COM2" && *port != "COM3" && *port != "COM4") {
		flag.Usage()
		os.Exit(2)
	}
	if err := lab.start(*port); err != nil {
		user.NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(wide(err.Error()))), uintptr(unsafe.Pointer(wide("Verify Lab"))), 0x10)
		os.Exit(1)
	}
}

func (a *app) start(port string) error {
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	dir = filepath.Join(dir, "CLIVM", "VerifyLab")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	a.db = store{filepath.Join(dir, "verifylab.sqlite")}
	if _, err = a.db.run("CREATE TABLE IF NOT EXISTS tasks(id INTEGER PRIMARY KEY, title TEXT NOT NULL)"); err != nil {
		return err
	}
	rows, err := a.db.tasks()
	if err != nil {
		return err
	}
	a.tasks = len(rows)

	call(user, "SetProcessDpiAwarenessContext", ^uintptr(3)) // per-monitor v2
	call(common, "InitCommonControls")
	instance := call(kernel, "GetModuleHandleW", 0)
	class := windowClass{callback: syscall.NewCallback(windowProc), instance: instance,
		cursor: call(user, "LoadCursorW", 0, 32512), name: wide("ClivmVerifyLab")}
	if ok, _, err := user.NewProc("RegisterClassW").Call(uintptr(unsafe.Pointer(&class))); ok == 0 {
		return err
	}
	var work rect
	if ok, _, err := user.NewProc("SystemParametersInfoW").Call(48, 0, uintptr(unsafe.Pointer(&work)), 0); ok == 0 {
		return err
	}
	dpi := call(user, "GetDpiForSystem")
	a.scale = min(int(dpi)*1000/96, int(work.R-work.L-40)*1000/width, int(work.B-work.T-75)*1000/height)
	a.fonts = make(map[int]uintptr)
	defer func() {
		for _, f := range a.fonts {
			call(gdi, "DeleteObject", f)
		}
		call(gdi, "DeleteObject", a.editBrush)
	}()
	const style = 0x02ca0000 // clip children, caption, system menu, minimize
	frame := a.pixels(rect{0, 0, width, height})
	user.NewProc("AdjustWindowRectExForDpi").Call(uintptr(unsafe.Pointer(&frame)), style, 0, 0, dpi)
	w, h := frame.R-frame.L, frame.B-frame.T
	title := wide("CLIVM Verify Lab • Windows 11")
	hwnd, _, err := createWindow.Call(0, uintptr(unsafe.Pointer(class.name)), uintptr(unsafe.Pointer(title)), style,
		uintptr((work.L+work.R-w)/2), uintptr((work.T+work.B-h)/2), uintptr(w), uintptr(h), 0, 0, instance, 0)
	if hwnd == 0 {
		return err
	}
	a.hwnd = hwnd
	r := a.pixels(editBox)
	edit, _, err := createWindow.Call(0, uintptr(unsafe.Pointer(wide("EDIT"))), 0, 0x50010080,
		uintptr(r.L), uintptr(r.T), uintptr(r.R-r.L), uintptr(r.B-r.T), hwnd, 101, instance, 0)
	if edit == 0 {
		return err
	}
	a.edit = edit
	call(user, "SendMessageW", edit, 0x30, a.font(17), 1)
	call(user, "SendMessageW", edit, 0xc5, 128, 0)
	a.theme()
	call(user, "ShowWindow", hwnd, 5)
	call(user, "UpdateWindow", hwnd)
	call(user, "SetForegroundWindow", hwnd)
	if port != "" {
		go serve(hwnd, port)
	}

	var m message
	for {
		ok, _, err := user.NewProc("GetMessageW").Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ok) < 0 {
			return err
		}
		if ok == 0 {
			return nil
		}
		if m.id == 0x100 && a.key(m.w) {
			continue
		}
		user.NewProc("TranslateMessage").Call(uintptr(unsafe.Pointer(&m)))
		user.NewProc("DispatchMessageW").Call(uintptr(unsafe.Pointer(&m)))
	}
}

func (a *app) input() string {
	var buf [129]uint16
	getText.Call(a.edit, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return syscall.UTF16ToString(buf[:])
}

func (a *app) key(k uintptr) bool {
	if a.exchange != "" && (k == 0x77 || k == 0x78) {
		if err := a.publish(k == 0x78); err != nil {
			a.last = err.Error()
			a.refresh()
		}
		return true
	}
	if a.modal {
		if k == 27 || k == 8 || k == 13 {
			a.act("btn_close")
		}
		return true
	}
	if call(user, "GetFocus") == a.edit {
		if k == 13 {
			a.act("btn_submit")
			return true
		}
		if k == 27 {
			call(user, "SetFocus", a.hwnd)
			return true
		}
		return false
	}
	switch k {
	case 33:
		a.scroll(-visible)
	case 34:
		a.scroll(visible)
	default:
		return false
	}
	return true
}

func (a *app) act(id string) {
	if id != "btn_submit" {
		call(user, "SetFocus", a.hwnd)
	}
	switch id {
	case "btn_inc1":
		a.counter++
		a.last = "+1"
	case "btn_inc5":
		a.counter += 5
		a.last = "+5"
	case "btn_zero":
		a.counter = 0
		a.last = "Zero"
	case "btn_submit":
		title := strings.TrimSpace(a.input())
		if title != "" {
			if _, err := a.db.run("INSERT INTO tasks(title) VALUES (?)", title); err != nil {
				a.last = err.Error()
			} else {
				a.tasks++
				a.last = "Added " + title
				setText.Call(a.edit, uintptr(unsafe.Pointer(wide(""))))
			}
		}
		call(user, "SetFocus", a.edit)
	case "switch_dark":
		a.dark = !a.dark
		a.last = "Dark Theme"
		a.theme()
	case "switch_sync":
		a.sync = !a.sync
		a.last = "Auto Sync"
	case "btn_inspector":
		a.modal = true
		a.last = "Open Inspector"
		call(user, "ShowWindow", a.edit, 0)
	case "btn_close":
		a.modal = false
		a.last = "Close Inspector"
		call(user, "ShowWindow", a.edit, 5)
	default:
		for i := 1; i <= 16; i++ {
			if id == itemID(i) {
				a.selected = i
				a.last = itemName(i)
				break
			}
		}
	}
	a.refresh()
}

func (a *app) refresh() {
	call(user, "InvalidateRect", a.hwnd, 0, 0)
	if !a.modal {
		call(user, "InvalidateRect", a.edit, 0, 1)
	}
}

func (a *app) theme() {
	var dark int32
	if a.dark {
		dark = 1
	}
	dwm.NewProc("DwmSetWindowAttribute").Call(a.hwnd, 20, uintptr(unsafe.Pointer(&dark)), 4)
	if a.editBrush != 0 {
		call(gdi, "DeleteObject", a.editBrush)
	}
	a.editBrush = call(gdi, "CreateSolidBrush", a.colors().input)
}

func (a *app) scroll(delta int) {
	if a.modal {
		return
	}
	a.offset = min(max(0, a.offset+delta), 16-visible)
	a.refresh()
}

func windowProc(hwnd, msg, w, l uintptr) uintptr {
	a := &lab
	if hwnd == a.hwnd && hwnd != 0 {
		switch msg {
		case wmProbe:
			replies <- a.probe(w != 0)
			return 1
		case 2: // WM_DESTROY
			call(user, "PostQuitMessage", 0)
			return 0
		case 15: // WM_PAINT
			a.paint()
			return 0
		case 20:
			return 1 // WM_ERASEBKGND
		case 0x133: // WM_CTLCOLOREDIT
			call(gdi, "SetTextColor", w, a.colors().text)
			call(gdi, "SetBkColor", w, a.colors().input)
			return a.editBrush
		case 0x111: // WM_COMMAND
			if l == a.edit && (w>>16 == 0x100 || w>>16 == 0x200) {
				a.refresh()
			}
		case 0x20a: // WM_MOUSEWHEEL
			a.wheel += int(int16(w >> 16))
			if n := a.wheel / 120; n != 0 {
				a.scroll(-3 * n)
				a.wheel %= 120
			}
			return 0
		case 0x200, 0x201, 0x202:
			a.mouse(msg, int32(int16(l)), int32(int16(l>>16)))
			return 0
		case 0x215: // WM_CAPTURECHANGED
			a.pressed = ""
		}
	}
	return call(user, "DefWindowProcW", hwnd, msg, w, l)
}

func (a *app) mouse(msg uintptr, x, y int32) {
	id := ""
	for _, c := range a.controls() {
		r := a.pixels(c.box)
		if x >= r.L && x < r.R && y >= r.T && y < r.B {
			id = c.id
			break
		}
	}
	switch msg {
	case 0x201:
		a.pressed = id
		a.dragY, a.dragOffset = int(y), a.offset
		call(user, "SetCapture", a.hwnd)
	case 0x202:
		pressed := a.pressed
		call(user, "ReleaseCapture")
		if id == pressed && id != "" && id != "scroll_list" {
			a.act(id)
		}
	case 0x200:
		if a.pressed == "scroll_list" {
			a.scroll(a.dragOffset + (int(y)-a.dragY)*16/int(a.px(listHeight)) - a.offset)
		}
		if id == a.hover {
			return
		}
		a.hover = id
	}
	a.refresh()
}

func itemID(i int) string   { return fmt.Sprintf("item_%02d", i) }
func itemName(i int) string { return fmt.Sprintf("Item #%d", i) }
func countLabel(n int) string {
	if n == 1 {
		return "1 task"
	}
	return fmt.Sprintf("%d tasks", n)
}
