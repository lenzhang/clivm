//go:build unix

package qemudisplay

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fdReader reads a socket and keeps the file that comes along.
type fdReader struct {
	conn *net.UnixConn
	file *os.File
}

func (r *fdReader) Read(b []byte) (int, error) {
	oob := make([]byte, 64)
	n, oobn, _, _, err := r.conn.ReadMsgUnix(b, oob)
	if msgs, e := unix.ParseSocketControlMessage(oob[:oobn]); e == nil && len(msgs) == 1 {
		if fds, e := unix.ParseUnixRights(&msgs[0]); e == nil && len(fds) == 1 {
			r.file = os.NewFile(uintptr(fds[0]), "received")
		}
	}
	if n == 0 && err == nil && len(b) > 0 {
		err = io.EOF
	}
	return n, err
}

// login is QEMU's side of the handshake.
func login(t *testing.T, f *os.File) (*peer, *fdReader) {
	conn, err := net.FileConn(f)
	f.Close()
	if err != nil {
		t.Error(err)
		return nil, nil
	}
	t.Cleanup(func() { conn.Close() })
	in := &fdReader{conn: conn.(*net.UnixConn)}
	p := &peer{conn: in.conn, r: bufio.NewReader(in)}
	for _, step := range [][2]string{{"\x00AUTH EXTERNAL ", "OK 0123\r\n"}, {"NEGOTIATE_UNIX_FD", "AGREE_UNIX_FD\r\n"}, {"BEGIN", ""}} {
		line, err := p.r.ReadString('\n')
		if err != nil || !strings.HasPrefix(line, step[0]) {
			t.Errorf("login got %q %v", line, err)
			return nil, nil
		}
		io.WriteString(conn, step[1])
	}
	return p, in
}

type fakeQEMU struct {
	t               *testing.T
	control, screen *peer
}

// connect starts a client against a fake QEMU, whose screen shows first.
func connect(t *testing.T, w, h int, first color.RGBA) (*Client, *fakeQEMU) {
	q := &fakeQEMU{t: t}
	ready := make(chan bool, 1)
	c, err := Dial(t.Context(), func(_ context.Context, f *os.File) error {
		fd, err := unix.Dup(int(f.Fd()))
		if err != nil {
			return err
		}
		go func() {
			defer close(ready)
			var in *fdReader
			if q.control, in = login(t, os.NewFile(uintptr(fd), "control")); in == nil {
				return
			}
			call, err := q.control.receive()
			if err != nil || call.member != "RegisterListener" || call.path != consolePath || call.sg != "h" {
				t.Errorf("got %+v %v", call, err)
				return
			}
			q.control.r.Discard(int(call.body))
			if in.file == nil {
				t.Error("no socket came with RegisterListener")
				return
			}
			if q.screen, in = login(t, in.file); in == nil {
				return
			}
			q.control.send(header{kind: msgReturn, reply: call.serial}, nil, nil)
			// QEMU asks for the listener's properties before the first picture.
			serial, _ := q.screen.send(header{kind: msgCall, path: listenerPath, iface: "org.freedesktop.DBus.Properties", member: "GetAll", sg: "s"}, appendString(nil, listenerIface), nil)
			q.answered(serial)
			q.scanout(w, h, first)
			ready <- true
		}()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if !<-ready {
		t.FailNow()
	}
	return c, q
}

// answered waits for the reply to a call, as QEMU does before the next update.
func (q *fakeQEMU) answered(serial uint32) {
	h, err := q.screen.receive()
	if err != nil || h.kind != msgReturn || h.reply != serial {
		q.t.Errorf("reply to %d: %+v %v", serial, h, err)
		return
	}
	q.screen.r.Discard(int(h.body))
}

func (q *fakeQEMU) call(member, sg string, body []byte) {
	serial, err := q.screen.send(header{kind: msgCall, path: listenerPath, iface: listenerIface, member: member, sg: sg}, body, nil)
	if err != nil {
		q.t.Error(err)
		return
	}
	q.answered(serial)
}

func numbers(v ...int) []byte {
	var b []byte
	for _, n := range v {
		b = binary.LittleEndian.AppendUint32(b, uint32(int32(n)))
	}
	return b
}

// fill returns rows of one colour as B G R x, with extra bytes after each row.
func fill(w, h, extra int, c color.RGBA) []byte {
	var b []byte
	for y := range h {
		for range w {
			b = append(b, c.B, c.G, c.R, 0)
		}
		if y < h-1 {
			b = append(b, make([]byte, extra)...)
		}
	}
	return b
}

func (q *fakeQEMU) scanout(w, h int, c color.RGBA) {
	data := fill(w, h, 8, c)
	q.call("Scanout", "uuuuay", append(numbers(w, h, w*4+8, formatXRGB, len(data)), data...))
}

func (q *fakeQEMU) update(r image.Rectangle, c color.RGBA) {
	data := fill(r.Dx(), r.Dy(), 0, c)
	q.call("Update", "iiiiuuay", append(numbers(r.Min.X, r.Min.Y, r.Dx(), r.Dy(), r.Dx()*4, formatXRGB, len(data)), data...))
}

func next(t *testing.T, c *Client) (*image.RGBA, image.Rectangle) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	img, r, err := c.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return img, r
}

func quiet(t *testing.T, c *Client, why string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	if _, r, err := c.Next(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%s: got %v %v", why, r, err)
	}
}

var (
	blue = color.RGBA{10, 20, 200, 255}
	red  = color.RGBA{220, 30, 40, 255}
)

func TestScreen(t *testing.T) {
	c, q := connect(t, 64, 48, blue)
	img, r := next(t, c)
	if r != image.Rect(0, 0, 64, 48) || img.RGBAAt(63, 47) != blue {
		t.Fatal(r, img.RGBAAt(63, 47))
	}
	quiet(t, c, "a still screen")

	q.update(image.Rect(8, 8, 24, 16), red)
	if img, r = next(t, c); r != image.Rect(8, 8, 24, 16) || img.RGBAAt(8, 8) != red || img.RGBAAt(7, 8) != blue {
		t.Fatal(r, img.RGBAAt(8, 8), img.RGBAAt(7, 8))
	}
	// Guests repeat whole areas. Only pixels that differ count.
	q.update(image.Rect(8, 8, 24, 16), red)
	quiet(t, c, "an update without a change")
	q.scanout(64, 48, red)
	q.update(image.Rect(8, 8, 24, 16), red)
	if _, r = next(t, c); r != image.Rect(0, 0, 64, 48) {
		t.Fatal(r)
	}

	q.scanout(32, 20, blue)
	if img, r = next(t, c); r != image.Rect(0, 0, 32, 20) || img.Rect != r {
		t.Fatal("new size", r, img.Rect)
	}
}

func TestGuestPointer(t *testing.T) {
	c, q := connect(t, 64, 48, blue)
	next(t, c)
	// The left half of the picture is opaque, the right half transparent.
	var data []byte
	for range 4 {
		data = append(data, 40, 30, 220, 255, 40, 30, 220, 255, 0, 0, 0, 0, 0, 0, 0, 0)
	}
	q.call("CursorDefine", "iiiiay", append(numbers(4, 4, 1, 1, len(data)), data...))
	quiet(t, c, "a hidden pointer")
	q.call("MouseSet", "iii", numbers(10, 10, 1))
	img, r := next(t, c)
	if r != image.Rect(9, 9, 13, 13) || img.RGBAAt(9, 9) != red || img.RGBAAt(12, 9) != blue {
		t.Fatal(r, img.RGBAAt(9, 9), img.RGBAAt(12, 9))
	}
	q.call("MouseSet", "iii", numbers(30, 10, 1))
	if img, r = next(t, c); r != image.Rect(9, 9, 33, 13) || img.RGBAAt(9, 9) != blue || img.RGBAAt(29, 9) != red {
		t.Fatal(r, img.RGBAAt(9, 9), img.RGBAAt(29, 9))
	}
	// A change below the pointer must not erase it.
	q.update(image.Rect(28, 8, 40, 16), color.RGBA{0, 255, 0, 255})
	if img, _ = next(t, c); img.RGBAAt(29, 9) != red || img.RGBAAt(31, 9) != (color.RGBA{0, 255, 0, 255}) {
		t.Fatal(img.RGBAAt(29, 9), img.RGBAAt(31, 9))
	}
}

func TestPointerInput(t *testing.T) {
	c, q := connect(t, 64, 48, blue)
	for _, in := range []struct{ x, y, buttons int }{{5, 6, 0}, {7, 8, 1}, {900, -3, 1}, {9, 9, 4}} {
		if err := c.Pointer(in.x, in.y, byte(in.buttons)); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for range 7 {
		h, err := q.control.receive()
		if err != nil || h.iface != mouseIface || h.flags&noReply == 0 {
			t.Fatal(h, err)
		}
		body := make([]byte, h.body)
		io.ReadFull(q.control.r, body)
		for ; len(body) >= 4; body = body[4:] {
			h.member += " " + string(rune('0'+binary.LittleEndian.Uint32(body)/10)) + string(rune('0'+binary.LittleEndian.Uint32(body)%10))
		}
		got = append(got, h.member)
	}
	want := "SetAbsPosition 05 06|SetAbsPosition 07 08|Press 00|SetAbsPosition 63 00|SetAbsPosition 09 09|Release 00|Press 02"
	if s := strings.Join(got, "|"); s != want {
		t.Errorf("got  %s\nwant %s", s, want)
	}
}

func TestMalformedPictures(t *testing.T) {
	for name, body := range map[string][]byte{
		"outside": append(numbers(60, 0, 8, 1, 32, formatXRGB, 32), make([]byte, 32)...),
		"short":   append(numbers(0, 0, 8, 2, 32, formatXRGB, 32), make([]byte, 32)...),
		"format":  append(numbers(0, 0, 8, 1, 32, 0x10020565, 32), make([]byte, 32)...),
		"length":  append(numbers(0, 0, 8, 1, 32, formatXRGB, 1<<20), make([]byte, 32)...),
		"empty":   nil,
	} {
		c, q := connect(t, 64, 48, blue)
		next(t, c)
		q.screen.send(header{kind: msgCall, flags: noReply, path: listenerPath, iface: listenerIface, member: "Update", sg: "iiiiuuay"}, body, nil)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		if _, _, err := c.Next(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v", name, err)
		}
		cancel()
	}
}

func TestRefusedAndSilentPeer(t *testing.T) {
	refused := errors.New("no dbus display")
	if _, err := Dial(t.Context(), func(context.Context, *os.File) error { return refused }); !errors.Is(err, refused) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	var held *os.File
	_, err := Dial(ctx, func(_ context.Context, f *os.File) error {
		fd, err := unix.Dup(int(f.Fd()))
		held = os.NewFile(uintptr(fd), "silent")
		return err
	})
	held.Close()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
