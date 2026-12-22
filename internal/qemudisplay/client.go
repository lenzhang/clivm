// Package qemudisplay is a client for the D-Bus display of a local QEMU guest.
//
// QEMU's VNC server looks at the screen every 30 ms at best and slows down by
// 50 ms each time it finds nothing new, which leaves 10 to 20 pictures per
// second. The D-Bus display sends every update when the guest makes it.
package qemudisplay

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"io"
	"net"
	"os"
	"sync"
)

const (
	consolePath   = "/org/qemu/Display1/Console_0"
	listenerPath  = "/org/qemu/Display1/Listener"
	consoleIface  = "org.qemu.Display1.Console"
	listenerIface = "org.qemu.Display1.Listener"
	mouseIface    = "org.qemu.Display1.Mouse"

	maxSide = 16384

	// pixman formats with 32 bits per pixel. Names give the bits from high
	// to low, so the bytes of x8r8g8b8 are B G R x.
	formatXRGB = 0x20020888
	formatARGB = 0x20028888
	formatXBGR = 0x20030888
	formatABGR = 0x20038888
)

// Client holds one connection. Next must not run concurrently with itself.
// Pointer may run at any time.
type Client struct {
	control, screen *peer
	sockets         []*net.UnixConn
	fresh           chan struct{}
	done            chan struct{} // closed when reading ends, after err is set
	err             error
	row             []byte // scratch

	inputMu sync.Mutex
	held    byte // buttons that are down

	mu     sync.Mutex
	canvas *image.RGBA // the guest's screen without the pointer
	dirty  image.Rectangle
	cursor cursor

	shown *image.RGBA // owned by Next
	drawn image.Rectangle
}

// cursor is the pointer that a guest leaves to the display to draw.
type cursor struct {
	img     *image.RGBA // premultiplied
	x, y    int         // position of the hot spot
	hx, hy  int
	visible bool
	changed bool
}

func (c *cursor) rect() image.Rectangle {
	if c.img == nil || !c.visible {
		return image.Rectangle{}
	}
	return c.img.Rect.Add(image.Pt(c.x-c.hx, c.y-c.hy))
}

// Dial connects to a QEMU that runs with -display dbus,p2p=yes. handOver
// gives QEMU a socket, with the QMP commands getfd and add_client, and returns
// when QEMU has it. ctx bounds only the setup.
func Dial(ctx context.Context, handOver func(context.Context, *os.File) error) (*Client, error) {
	c := &Client{fresh: make(chan struct{}, 1), done: make(chan struct{})}
	if err := c.open(ctx, handOver); err != nil {
		c.Close()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("QEMU D-Bus display: %w", err)
	}
	return c, nil
}

func (c *Client) open(ctx context.Context, handOver func(context.Context, *os.File) error) error {
	// Closing the sockets ends whatever the setup waits for.
	control, theirs, err := socketPair()
	if err != nil {
		return err
	}
	c.sockets = append(c.sockets, control)
	defer context.AfterFunc(ctx, func() { control.Close() })()
	err = handOver(ctx, theirs)
	theirs.Close()
	if err != nil {
		return err
	}
	if c.control, err = authenticate(control); err != nil {
		return err
	}
	screen, theirs, err := socketPair()
	if err != nil {
		return err
	}
	c.sockets = append(c.sockets, screen)
	// macOS can disconnect a socket that is under way in a message once the
	// sender has closed it, so keep it open until QEMU has logged in.
	defer theirs.Close()
	stop := context.AfterFunc(ctx, func() { screen.Close() })
	defer stop()
	_, err = c.control.send(header{kind: msgCall, path: consolePath, iface: consoleIface, member: "RegisterListener", sg: "h"},
		binary.LittleEndian.AppendUint32(nil, 0), theirs)
	if err != nil {
		return err
	}
	refused := make(chan error, 1)
	go func() {
		refused <- c.replies()
		screen.Close()
	}()
	// QEMU's main loop waits for this login.
	if c.screen, err = authenticate(screen); err != nil {
		select {
		case err = <-refused:
		default:
		}
		return err
	}
	go func() {
		defer close(c.done)
		c.err = c.read()
	}()
	select {
	case <-c.fresh:
		c.signal() // for the first Next
		return nil
	case <-c.done:
		return c.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// replies reads the control connection until it ends, or until QEMU refuses
// the listener. That is the first call, and it returns a refusal as an error.
// Refused pointer calls do not matter.
func (c *Client) replies() error {
	for {
		h, err := c.control.receive()
		if err != nil {
			return err
		}
		body := make([]byte, h.body)
		if _, err := io.ReadFull(c.control.r, body); err != nil {
			return err
		}
		if h.kind == msgError && h.reply == 1 {
			return fmt.Errorf("QEMU refused a listener: %.200q", body)
		}
	}
}

// read serves QEMU's calls to the listener until the connection ends.
func (c *Client) read() error {
	for {
		h, err := c.screen.receive()
		if err != nil {
			return err
		}
		switch {
		case h.kind != msgCall:
		case h.iface == listenerIface && h.member == "Scanout" && h.sg == "uuuuay":
			err = c.scanout(&h)
		case h.iface == listenerIface && h.member == "Update" && h.sg == "iiiiuuay":
			err = c.update(&h)
		case h.iface == listenerIface && h.member == "MouseSet" && h.sg == "iii":
			var v [3]int32
			if err = c.fixed(&h, v[:]); err == nil {
				c.moveCursor(int(v[0]), int(v[1]), v[2] != 0)
			}
		case h.iface == listenerIface && h.member == "CursorDefine" && h.sg == "iiiiay":
			err = c.defineCursor(&h)
		case h.member == "GetAll" && h.sg == "s":
			// QEMU asks which optional interfaces this listener has. An
			// empty a{sv} means none.
			if _, err = c.screen.send(header{kind: msgReturn, flags: noReply, reply: h.serial, sg: "a{sv}"}, make([]byte, 8), nil); err != nil {
				return err
			}
			err = c.skip(&h, int(h.body))
			h.flags |= noReply
		}
		if err == nil {
			err = c.skip(&h, int(h.body))
		}
		if err == nil && h.kind == msgCall && h.flags&noReply == 0 {
			_, err = c.screen.send(header{kind: msgReturn, flags: noReply, reply: h.serial}, nil, nil)
		}
		if err != nil {
			return err
		}
	}
}

// skip discards n bytes of the body.
func (c *Client) skip(h *header, n int) error {
	if n < 0 || uint32(n) > h.body {
		return errors.New("malformed D-Bus body")
	}
	h.body -= uint32(n)
	_, err := c.screen.r.Discard(n)
	return err
}

// fixed reads the leading 32 bit numbers of the body.
func (c *Client) fixed(h *header, v []int32) error {
	if uint32(len(v)*4) > h.body {
		return errors.New("malformed D-Bus body")
	}
	h.body -= uint32(len(v) * 4)
	return binary.Read(c.screen.r, binary.LittleEndian, v)
}

func (c *Client) scanout(h *header) error {
	var v [5]int32 // width, height, stride, format, length
	if err := c.fixed(h, v[:]); err != nil {
		return err
	}
	w, height := int(v[0]), int(v[1])
	if w <= 0 || height <= 0 || w > maxSide || height > maxSide {
		return fmt.Errorf("invalid screen size %dx%d", w, height)
	}
	c.mu.Lock()
	if size := image.Rect(0, 0, w, height); c.canvas == nil || c.canvas.Rect != size {
		c.canvas, c.dirty = image.NewRGBA(size), size
	}
	c.mu.Unlock()
	return c.pixels(h, image.Rect(0, 0, w, height), int(v[2]), uint32(v[3]), int(v[4]))
}

func (c *Client) update(h *header) error {
	var v [7]int32 // x, y, width, height, stride, format, length
	if err := c.fixed(h, v[:]); err != nil {
		return err
	}
	r := image.Rect(int(v[0]), int(v[1]), int(v[0])+int(v[2]), int(v[1])+int(v[3]))
	if v[2] <= 0 || v[3] <= 0 || c.canvas == nil || !r.In(c.canvas.Rect) {
		return fmt.Errorf("update %v outside the screen", r)
	}
	return c.pixels(h, r, int(v[4]), uint32(v[5]), int(v[6]))
}

// pixels reads the picture of r. Guests often send more than what changed,
// and ramfb always the whole screen, so it finds the changed part.
func (c *Client) pixels(h *header, r image.Rectangle, stride int, format uint32, size int) error {
	w := r.Dx() * 4
	if stride < w || size < stride*(r.Dy()-1)+w || uint32(size) > h.body {
		return errors.New("picture shorter than its size")
	}
	var swap bool
	switch format {
	case formatXRGB, formatARGB:
		swap = true
	case formatXBGR, formatABGR:
	default:
		return fmt.Errorf("unsupported pixel format %#x", format)
	}
	// Only this goroutine writes the canvas, so it may read it unlocked.
	if cap(c.row) < stride {
		c.row = make([]byte, stride)
	}
	var dirty image.Rectangle
	for y := r.Min.Y; y < r.Max.Y; y++ {
		n := stride
		if y == r.Max.Y-1 {
			n = w
		}
		row := c.row[:n]
		if _, err := io.ReadFull(c.screen.r, row); err != nil {
			return err
		}
		h.body -= uint32(n)
		row = row[:w]
		if swap {
			for i := 0; i+4 <= len(row); i += 4 {
				p := binary.LittleEndian.Uint32(row[i:])
				binary.LittleEndian.PutUint32(row[i:], p>>16&0xff|p&0xff00|p&0xff<<16|0xff000000)
			}
		} else {
			for i := 3; i < len(row); i += 4 {
				row[i] = 0xff
			}
		}
		dst := c.canvas.Pix[c.canvas.PixOffset(r.Min.X, y):][:w]
		if bytes.Equal(dst, row) {
			continue
		}
		a, b := 0, w
		for a < b && binary.LittleEndian.Uint32(dst[a:]) == binary.LittleEndian.Uint32(row[a:]) {
			a += 4
		}
		for b > a && binary.LittleEndian.Uint32(dst[b-4:]) == binary.LittleEndian.Uint32(row[b-4:]) {
			b -= 4
		}
		c.mu.Lock()
		copy(dst[a:b], row[a:b])
		c.mu.Unlock()
		dirty = dirty.Union(image.Rect(r.Min.X+a/4, y, r.Min.X+b/4, y+1))
	}
	c.publish(dirty)
	return nil
}

func (c *Client) publish(dirty image.Rectangle) {
	c.mu.Lock()
	c.dirty = c.dirty.Union(dirty)
	idle := c.dirty.Empty() && !c.cursor.changed
	c.mu.Unlock()
	if !idle {
		c.signal()
	}
}

func (c *Client) signal() {
	select {
	case c.fresh <- struct{}{}:
	default:
	}
}

func (c *Client) moveCursor(x, y int, visible bool) {
	c.mu.Lock()
	m := &c.cursor
	if m.x != x || m.y != y || m.visible != visible {
		m.x, m.y, m.visible, m.changed = x, y, visible, true
	}
	c.mu.Unlock()
	c.publish(image.Rectangle{})
}

func (c *Client) defineCursor(h *header) error {
	var v [5]int32 // width, height, hot spot, length
	if err := c.fixed(h, v[:]); err != nil {
		return err
	}
	w, height := int(v[0]), int(v[1])
	if w <= 0 || height <= 0 || w > 512 || height > 512 || int(v[4]) != w*height*4 || uint32(v[4]) > h.body {
		return errors.New("malformed pointer picture")
	}
	img := image.NewRGBA(image.Rect(0, 0, w, height))
	if _, err := io.ReadFull(c.screen.r, img.Pix); err != nil {
		return err
	}
	h.body -= uint32(len(img.Pix))
	for i := 0; i < len(img.Pix); i += 4 { // B G R A, not premultiplied
		p := img.Pix[i : i+4]
		a := uint32(p[3])
		p[0], p[1], p[2] = byte(uint32(p[2])*a/255), byte(uint32(p[1])*a/255), byte(uint32(p[0])*a/255)
	}
	c.mu.Lock()
	c.cursor.img, c.cursor.hx, c.cursor.hy, c.cursor.changed = img, int(v[2]), int(v[3]), true
	c.mu.Unlock()
	c.publish(image.Rectangle{})
	return nil
}

// Next waits for the screen to change. The image is reused by later calls.
// Updates that arrive while the caller is busy merge into the next picture.
func (c *Client) Next(ctx context.Context) (*image.RGBA, image.Rectangle, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, image.Rectangle{}, ctx.Err()
		case <-c.done:
			return nil, image.Rectangle{}, c.err
		case <-c.fresh:
		}
		if r := c.compose(); !r.Empty() {
			return c.shown, r, nil
		}
	}
}

// compose brings shown up to date and returns what changed.
func (c *Client) compose() image.Rectangle {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canvas == nil {
		return image.Rectangle{}
	}
	r := c.dirty
	c.dirty = image.Rectangle{}
	if c.shown == nil || c.shown.Rect != c.canvas.Rect {
		c.shown, r = image.NewRGBA(c.canvas.Rect), c.canvas.Rect
	}
	m := c.cursor.rect().Intersect(c.canvas.Rect)
	if c.cursor.changed {
		c.cursor.changed = false
		r = r.Union(c.drawn).Union(m)
	}
	draw.Draw(c.shown, r, c.canvas, r.Min, draw.Src)
	if hit := m.Intersect(r); !hit.Empty() {
		draw.Draw(c.shown, hit, c.cursor.img, hit.Min.Sub(image.Pt(c.cursor.x-c.cursor.hx, c.cursor.y-c.cursor.hy)), draw.Over)
	}
	c.drawn = m
	return r
}

func (c *Client) mouse(member string, v ...uint32) error {
	var body []byte
	for _, n := range v {
		body = binary.LittleEndian.AppendUint32(body, n)
	}
	_, err := c.control.send(header{kind: msgCall, flags: noReply, path: consolePath, iface: mouseIface, member: member, sg: "uu"[:len(v)]}, body, nil)
	return err
}

// Pointer moves the guest's absolute pointer and sets which buttons are down,
// with the bits that VNC uses: left 1, middle 2, right 4.
func (c *Client) Pointer(x, y int, buttons byte) error {
	c.inputMu.Lock()
	defer c.inputMu.Unlock()
	c.mu.Lock()
	size := c.canvas.Rect.Size()
	c.mu.Unlock()
	// QEMU refuses a position outside the screen.
	if err := c.mouse("SetAbsPosition", uint32(max(0, min(x, size.X-1))), uint32(max(0, min(y, size.Y-1)))); err != nil {
		return err
	}
	changed := buttons ^ c.held
	c.held = buttons
	for n := range 8 {
		member := "Release"
		switch {
		case changed&(1<<n) == 0:
			continue
		case buttons&(1<<n) != 0:
			member = "Press"
		}
		if err := c.mouse(member, uint32(n)); err != nil {
			return err
		}
	}
	return nil
}

// Close disconnects.
func (c *Client) Close() error {
	for _, s := range c.sockets {
		s.Close()
	}
	return nil
}
