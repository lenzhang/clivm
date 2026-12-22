// Package rfb is a small VNC client for the framebuffer of a local QEMU
// guest. QEMU pushes only the rectangles the guest redrew, so an idle screen
// costs nothing and a change arrives within one display refresh.
package rfb

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const (
	encodingRaw         = 0
	encodingDesktopSize = -223

	maxSide = 16384
	// QEMU doubles its refresh interval step by step up to 3 s while the
	// screen is static, and resets it on client input. An empty clipboard
	// message counts as input but does not reach the guest.
	wakeInterval = 200 * time.Millisecond
	// messageTimeout bounds the rest of a message once its first byte is in.
	messageTimeout = 5 * time.Second
)

// Pointer buttons.
const (
	ButtonLeft = 1 << iota
	ButtonMiddle
	ButtonRight
	WheelUp
	WheelDown
	WheelLeft
	WheelRight
)

// Client holds one connection. Next must not run concurrently with itself.
// Pointer and Key may run at any time.
type Client struct {
	conn net.Conn
	r    *bufio.Reader
	img  *image.RGBA

	mu sync.Mutex // guards writes to conn
	// first requests the whole screen once, before incremental updates.
	first bool
}

// Dial connects to a VNC server without authentication, on a Unix socket or
// a loopback address.
func Dial(ctx context.Context, network, address string) (*Client, error) {
	if network != "unix" {
		host, _, err := net.SplitHostPort(address)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("refusing VNC address %q: expected loopback", address)
		}
	}
	conn, err := new(net.Dialer).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	c := &Client{conn: conn, r: bufio.NewReaderSize(conn, 256<<10), first: true}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })
	err = c.handshake()
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("VNC handshake: %w", err)
	}
	return c, nil
}

func (c *Client) handshake() error {
	c.conn.SetDeadline(time.Now().Add(messageTimeout))
	defer c.conn.SetDeadline(time.Time{})
	var version [12]byte
	if _, err := io.ReadFull(c.r, version[:]); err != nil {
		return err
	}
	if string(version[:4]) != "RFB " {
		return errors.New("not a VNC server")
	}
	if _, err := c.conn.Write([]byte("RFB 003.008\n")); err != nil {
		return err
	}
	count, err := c.r.ReadByte()
	if err != nil {
		return err
	}
	if count == 0 {
		return errors.New("connection refused by the VNC server")
	}
	types := make([]byte, count)
	if _, err := io.ReadFull(c.r, types); err != nil {
		return err
	}
	none := false
	for _, t := range types {
		none = none || t == 1
	}
	if !none {
		return errors.New("the VNC server requires authentication")
	}
	if _, err := c.conn.Write([]byte{1}); err != nil {
		return err
	}
	var result uint32
	if err := binary.Read(c.r, binary.BigEndian, &result); err != nil {
		return err
	}
	if result != 0 {
		return errors.New("the VNC server refused the session")
	}
	// Shared, so a developer's own VNC viewer stays connected.
	if _, err := c.conn.Write([]byte{1}); err != nil {
		return err
	}
	var init struct {
		Width, Height uint16
		Format        [16]byte
		Name          uint32
	}
	if err := binary.Read(c.r, binary.BigEndian, &init); err != nil {
		return err
	}
	if init.Name > 1<<16 {
		return errors.New("oversized desktop name")
	}
	if _, err := c.r.Discard(int(init.Name)); err != nil {
		return err
	}
	if err := c.resize(int(init.Width), int(init.Height)); err != nil {
		return err
	}
	msg := []byte{
		// SetPixelFormat: 32 bits, little endian, bytes in the order R G B x.
		0, 0, 0, 0,
		32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 0, 8, 16, 0, 0, 0,
		// SetEncodings: raw is the cheapest on a local socket.
		2, 0, 0, 2,
	}
	msg = binary.BigEndian.AppendUint32(msg, encodingRaw)
	size := int32(encodingDesktopSize)
	msg = binary.BigEndian.AppendUint32(msg, uint32(size))
	_, err = c.conn.Write(msg)
	return err
}

func (c *Client) resize(w, h int) error {
	if w <= 0 || h <= 0 || w > maxSide || h > maxSide {
		return fmt.Errorf("invalid framebuffer size %dx%d", w, h)
	}
	c.img = image.NewRGBA(image.Rect(0, 0, w, h))
	return nil
}

func (c *Client) write(msg []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conn.SetWriteDeadline(time.Now().Add(messageTimeout))
	_, err := c.conn.Write(msg)
	return err
}

func (c *Client) requestUpdate(incremental bool) error {
	b := c.img.Bounds()
	msg := []byte{3, 0, 0, 0, 0, 0}
	if incremental {
		msg[1] = 1
	}
	msg = binary.BigEndian.AppendUint16(msg, uint16(b.Dx()))
	return c.write(binary.BigEndian.AppendUint16(msg, uint16(b.Dy())))
}

// Next waits for the screen to change. The image is reused by later calls.
// After an error, including one from ctx, the connection is unusable.
func (c *Client) Next(ctx context.Context) (*image.RGBA, image.Rectangle, error) {
	stop := context.AfterFunc(ctx, func() { c.conn.Close() })
	defer stop()
	fail := func(err error) (*image.RGBA, image.Rectangle, error) {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, image.Rectangle{}, err
	}
	var dirty image.Rectangle
	for {
		if err := c.requestUpdate(!c.first); err != nil {
			return fail(err)
		}
		c.first = false
		updated := false
		for !updated {
			kind, err := c.message()
			if err != nil {
				return fail(err)
			}
			c.conn.SetReadDeadline(time.Now().Add(messageTimeout))
			switch kind {
			case 0:
				var resized bool
				dirty, resized, err = c.update(dirty)
				// The server sends no pixels for a new size until asked.
				c.first = c.first || resized
				updated = true
			case 1: // colour map, unused in true colour
				var head [5]byte
				if _, err = io.ReadFull(c.r, head[:]); err == nil {
					_, err = c.r.Discard(6 * int(binary.BigEndian.Uint16(head[3:])))
				}
			case 2: // bell
			case 3: // clipboard
				var head [7]byte
				if _, err = io.ReadFull(c.r, head[:]); err == nil {
					n := int32(binary.BigEndian.Uint32(head[3:]))
					if n < 0 {
						n = -n
					}
					if n < 0 || n > 16<<20 {
						err = errors.New("oversized VNC clipboard")
					} else {
						_, err = c.r.Discard(int(n))
					}
				}
			default:
				err = fmt.Errorf("unexpected VNC message %d", kind)
			}
			if err != nil {
				return fail(err)
			}
		}
		if !dirty.Empty() && !c.first {
			return c.img, dirty, nil
		}
	}
}

// message returns the next message type, keeping QEMU's refresh awake while
// nothing arrives. Peek consumes nothing, so its timeout loses no data.
func (c *Client) message() (byte, error) {
	for {
		c.conn.SetReadDeadline(time.Now().Add(wakeInterval))
		if _, err := c.r.Peek(1); err == nil {
			return c.r.ReadByte()
		} else if !errors.Is(err, os.ErrDeadlineExceeded) {
			return 0, err
		}
		if err := c.write([]byte{6, 0, 0, 0, 0, 0, 0, 0}); err != nil {
			return 0, err
		}
	}
}

func (c *Client) update(dirty image.Rectangle) (image.Rectangle, bool, error) {
	var head [3]byte
	if _, err := io.ReadFull(c.r, head[:]); err != nil {
		return dirty, false, err
	}
	resized := false
	for range binary.BigEndian.Uint16(head[1:]) {
		var h struct {
			X, Y, W, H uint16
			Encoding   int32
		}
		if err := binary.Read(c.r, binary.BigEndian, &h); err != nil {
			return dirty, resized, err
		}
		switch h.Encoding {
		case encodingDesktopSize:
			if err := c.resize(int(h.W), int(h.H)); err != nil {
				return dirty, resized, err
			}
			dirty, resized = c.img.Bounds(), true
		case encodingRaw:
			r := image.Rect(int(h.X), int(h.Y), int(h.X)+int(h.W), int(h.Y)+int(h.H))
			if !r.In(c.img.Bounds()) {
				return dirty, resized, fmt.Errorf("VNC rectangle %v outside the %v screen", r, c.img.Bounds())
			}
			for y := r.Min.Y; y < r.Max.Y; y++ {
				row := c.img.Pix[c.img.PixOffset(r.Min.X, y):][:r.Dx()*4]
				if _, err := io.ReadFull(c.r, row); err != nil {
					return dirty, resized, err
				}
				for i := 3; i < len(row); i += 4 {
					row[i] = 0xff
				}
			}
			dirty = dirty.Union(r)
		default:
			return dirty, resized, fmt.Errorf("unexpected VNC encoding %d", h.Encoding)
		}
	}
	return dirty, resized, nil
}

// Pointer moves the absolute pointer with the given buttons held.
func (c *Client) Pointer(x, y int, buttons byte) error {
	clamp := func(n int) uint16 { return uint16(max(0, min(n, maxSide))) }
	msg := binary.BigEndian.AppendUint16([]byte{5, buttons}, clamp(x))
	return c.write(binary.BigEndian.AppendUint16(msg, clamp(y)))
}

// Key presses or releases an X11 keysym.
func (c *Client) Key(keysym uint32, down bool) error {
	msg := []byte{4, 0, 0, 0}
	if down {
		msg[1] = 1
	}
	return c.write(binary.BigEndian.AppendUint32(msg, keysym))
}

func (c *Client) Close() error { return c.conn.Close() }
