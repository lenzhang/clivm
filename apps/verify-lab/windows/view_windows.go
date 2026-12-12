package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

const (
	width      = 860
	height     = 530
	visible    = 8
	rowHeight  = 47
	listHeight = visible * rowHeight
)

var editBox = rect{52, 267, 269, 292}

type control struct {
	id  string
	box rect
}

func (a *app) controls() []control {
	if a.modal {
		return []control{{"btn_close", rect{276, 348, 584, 390}}}
	}
	out := []control{
		{"btn_inc1", rect{38, 139, 149, 181}},
		{"btn_inc5", rect{157, 139, 268, 181}},
		{"btn_zero", rect{276, 139, 388, 181}},
		{"btn_submit", rect{292, 257, 388, 301}},
		{"switch_dark", rect{38, 388, 207, 424}},
		{"switch_sync", rect{217, 388, 388, 424}},
		{"btn_inspector", rect{38, 448, 388, 490}},
	}
	for i := 0; i < visible; i++ {
		y := int32(128 + i*rowHeight)
		out = append(out, control{itemID(a.offset + i + 1), rect{435, y, 814, y + rowHeight - 3}})
	}
	return append(out, control{"scroll_list", rect{435, 128, 836, 128 + listHeight}})
}

// GDI COLORREF values use byte order BGR.
type palette struct{ bg, card, text, muted, line, input, accent, onAccent, soft, hover, bar uintptr }

func (a *app) colors() palette {
	if a.dark {
		return palette{0x211e1c, 0x302d2b, 0xfffafa, 0xd0c8c0, 0x494541, 0x24211f, 0xffca76, 0x32200a, 0x563f29, 0x423d39, 0x743b12}
	}
	return palette{0xf9f5f2, 0xffffff, 0x30241a, 0x726354, 0xebe3db, 0xfffcfb, 0xb75c00, 0xffffff, 0xffeddb, 0xf9f4ef, 0xb45800}
}

type paintStruct struct {
	dc              uintptr
	erase           int32
	area            rect
	restore, update int32
	reserved        [32]byte
}

type logFont struct {
	height, width, escapement, orientation, weight                                     int32
	italic, underline, strikeout, charset, outPrecision, clipPrecision, quality, pitch byte
	name                                                                               [32]uint16
}

// Negative keys select the semibold face.
func (a *app) font(size int) uintptr {
	if f := a.fonts[size]; f != 0 {
		return f
	}
	lf := logFont{weight: 400, quality: 5, charset: 1}
	key := size
	if size < 0 {
		size = -size
		lf.weight = 600
	}
	lf.height = -a.px(int32(size))
	for i, c := range "Segoe UI" {
		lf.name[i] = uint16(c)
	}
	font, _, _ := gdi.NewProc("CreateFontIndirectW").Call(uintptr(unsafe.Pointer(&lf)))
	a.fonts[key] = font
	return font
}

type canvas struct {
	*app
	dc uintptr
	p  palette
}

func (c canvas) box(r rect, diam int32, fill, border uintptr) {
	r = c.pixels(r)
	d := uintptr(c.px(diam))
	call(gdi, "SetDCBrushColor", c.dc, fill)
	call(gdi, "SetDCPenColor", c.dc, border)
	call(gdi, "RoundRect", c.dc, uintptr(r.L), uintptr(r.T), uintptr(r.R), uintptr(r.B), d, d)
}

func (c canvas) label(r rect, text string, font int, color uintptr, align uintptr) {
	r = c.pixels(r)
	call(gdi, "SelectObject", c.dc, c.font(font))
	call(gdi, "SetTextColor", c.dc, color)
	user.NewProc("DrawTextW").Call(c.dc, uintptr(unsafe.Pointer(wide(text))), ^uintptr(0),
		uintptr(unsafe.Pointer(&r)), 0x8824|align) // single line, vertical center, no prefix, ellipsis
}

func (a *app) paint() {
	var ps paintStruct
	dc, _, _ := user.NewProc("BeginPaint").Call(a.hwnd, uintptr(unsafe.Pointer(&ps)))
	defer user.NewProc("EndPaint").Call(a.hwnd, uintptr(unsafe.Pointer(&ps)))
	mem := call(gdi, "CreateCompatibleDC", dc)
	w, h := uintptr(a.px(width)), uintptr(a.px(height))
	bmp := call(gdi, "CreateCompatibleBitmap", dc, w, h)
	old := call(gdi, "SelectObject", mem, bmp)
	call(gdi, "SelectObject", mem, call(gdi, "GetStockObject", 18)) // DC_BRUSH
	call(gdi, "SelectObject", mem, call(gdi, "GetStockObject", 19)) // DC_PEN
	call(gdi, "SetBkMode", mem, 1)
	c := canvas{a, mem, a.colors()}
	c.draw()
	call(gdi, "BitBlt", dc, 0, 0, w, h, mem, 0, 0, 0x00CC0020)
	call(gdi, "SelectObject", mem, old)
	call(gdi, "DeleteObject", bmp)
	call(gdi, "DeleteDC", mem)
}

func (c canvas) button(b control, text string, primary bool) {
	p := c.p
	bg, fg, edge := p.input, p.text, p.line
	if c.hover == b.id {
		bg = p.hover
	}
	if primary {
		bg, fg, edge = p.accent, p.onAccent, p.accent
	}
	if c.pressed == b.id {
		bg, fg, edge = p.soft, p.text, p.accent
	}
	c.box(b.box, 10, bg, edge)
	c.label(b.box, text, -16, fg, 1)
}

func (c canvas) toggle(b control, text string, on bool) {
	r, p := b.box, c.p
	bg, edge, knob := p.input, p.muted, p.muted
	x := r.L + 5
	if on {
		bg, edge, knob = p.accent, p.accent, p.onAccent
		x += 21
	}
	c.box(rect{r.L, r.T + 6, r.L + 45, r.T + 30}, 24, bg, edge)
	c.box(rect{x, r.T + 11, x + 14, r.T + 25}, 14, knob, knob)
	r.L += 55
	c.label(r, text, 17, p.text, 0)
}

func (c canvas) draw() {
	p := c.p
	c.box(rect{0, 0, width, height}, 0, p.bg, p.bg)
	c.box(rect{18, 16, 842, 65}, 16, p.bar, p.bar)
	c.box(rect{37, 35, 48, 46}, 11, 0xccff88, 0xccff88)
	c.label(rect{60, 16, 670, 65}, "Last: "+c.last, -18, 0xffffff, 0)
	c.label(rect{670, 16, 822, 65}, "SQLite  •  Local", -15, 0xffffff, 2)
	for _, r := range []rect{{18, 79, 408, 200}, {18, 212, 408, 321}, {18, 333, 408, 512}, {420, 79, 842, 512}} {
		c.box(r, 16, p.card, p.line)
	}
	counter := fmt.Sprintf("Counter: %d", c.counter)
	tasks := fmt.Sprintf("Tasks: %d", c.tasks)
	selected := "Selected: None"
	if c.selected != 0 {
		selected = "Selected: " + itemName(c.selected)
	}
	c.label(rect{38, 88, 388, 132}, counter, -26, p.text, 0)
	c.label(rect{38, 216, 388, 253}, tasks, -21, p.text, 0)
	c.label(rect{38, 342, 388, 381}, "Settings", -21, p.text, 0)
	c.label(rect{440, 85, 760, 123}, selected, -21, p.text, 0)
	c.label(rect{735, 85, 822, 123}, "16 items", 15, p.muted, 2)
	inputBorder := p.line
	if call(user, "GetFocus") == c.edit {
		inputBorder = p.accent
	}
	c.box(rect{38, 257, 283, 301}, 10, p.input, inputBorder)
	// Keep the parent layout visible underneath the modal.
	base := *c.app
	base.modal = false
	buttons := base.controls()
	c.button(buttons[0], "+1", true)
	c.button(buttons[1], "+5", false)
	c.button(buttons[2], "Zero", false)
	c.button(buttons[3], "Add Task", true)
	c.toggle(buttons[4], "Dark Theme", c.dark)
	c.toggle(buttons[5], "Auto Sync", c.sync)
	c.button(buttons[6], "Open Inspector", false)
	for i, b := range buttons[7 : 7+visible] {
		id := c.offset + i + 1
		r := b.box
		fill, dot := p.card, p.muted
		if c.hover == b.id {
			fill = p.hover
		}
		if c.selected == id {
			fill, dot = p.soft, p.accent
		}
		c.box(r, 10, fill, fill)
		c.box(rect{r.L + 12, r.T + 14, r.L + 28, r.T + 30}, 16, fill, dot)
		if c.selected == id {
			c.box(rect{r.L + 16, r.T + 18, r.L + 24, r.T + 26}, 8, dot, dot)
		}
		r.L += 43
		c.label(r, itemName(id), 17, p.text, 0)
	}
	top := int32(128 + c.offset*listHeight/16)
	c.box(rect{824, 128, 829, 504}, 5, p.line, p.line)
	c.box(rect{824, top, 829, top + listHeight*visible/16}, 5, p.muted, p.muted)
	if c.modal {
		blend := syscall.NewLazyDLL("msimg32.dll").NewProc("AlphaBlend")
		// Dim the actual client area beneath the sheet using a black bitmap.
		shade := call(gdi, "CreateCompatibleDC", c.dc)
		bmp := call(gdi, "CreateCompatibleBitmap", c.dc, 1, 1)
		old := call(gdi, "SelectObject", shade, bmp)
		call(gdi, "PatBlt", shade, 0, 0, 1, 1, 0x42)
		blend.Call(c.dc, 0, 0, uintptr(c.px(width)), uintptr(c.px(height)), shade, 0, 0, 1, 1, 132<<16)
		call(gdi, "SelectObject", shade, old)
		call(gdi, "DeleteObject", bmp)
		call(gdi, "DeleteDC", shade)
		c.box(rect{250, 112, 610, 416}, 18, p.card, p.line)
		c.label(rect{276, 128, 584, 174}, "Verify Lab Inspector", -24, p.text, 0)
		mode := "Off"
		if c.dark {
			mode = "On"
		}
		for i, s := range []string{counter, tasks, "Dark Theme: " + mode, selected} {
			y := int32(180 + i*36)
			c.label(rect{276, y, 584, y + 36}, s, 18, p.text, 0)
		}
		c.button(c.controls()[0], "Close Inspector", true)
	}
}
