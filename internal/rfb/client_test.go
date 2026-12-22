package rfb

import (
	"context"
	"encoding/binary"
	"errors"
	"image"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type server struct {
	net.Conn
	t *testing.T
}

func (s *server) expect(n int) []byte {
	b := make([]byte, n)
	s.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(s, b); err != nil {
		s.t.Error(err)
	}
	return b
}

func (s *server) put(v ...any) {
	for _, x := range v {
		if err := binary.Write(s, binary.BigEndian, x); err != nil {
			s.t.Error(err)
		}
	}
}

// serve accepts one client for a 4×3 screen and hands over after the
// handshake.
func serve(t *testing.T, fn func(*server)) *Client {
	t.Helper()
	// t.TempDir is too long for a Unix socket path on macOS.
	dir, err := os.MkdirTemp("/tmp", "rfb-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "vnc.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		s := &server{conn, t}
		s.put([]byte("RFB 003.008\n"))
		s.expect(12)
		s.put(uint8(2), uint8(2), uint8(1))
		if s.expect(1)[0] != 1 {
			t.Error("expected no authentication")
		}
		s.put(uint32(0))
		s.expect(1)
		s.put(uint16(4), uint16(3), make([]byte, 16), uint32(4), []byte("QEMU"))
		s.expect(20 + 4 + 8)
		fn(s)
	}()
	t.Cleanup(func() { ln.Close(); <-done })
	c, err := Dial(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func rect(x, y, w, h int, encoding int32) []any {
	return []any{uint16(x), uint16(y), uint16(w), uint16(h), encoding}
}

func TestUpdatesAndResize(t *testing.T) {
	c := serve(t, func(s *server) {
		if req := s.expect(10); req[0] != 3 || req[1] != 0 {
			t.Errorf("first request %v is not for the whole screen", req)
		}
		s.put(uint8(0), uint8(0), uint16(1))
		s.put(rect(0, 0, 4, 3, encodingRaw)...)
		s.put(make([]byte, 4*3*4))
		if req := s.expect(10); req[1] != 1 {
			t.Error("expected an incremental request")
		}
		// A bell and a clipboard in between are skipped.
		s.put(uint8(2), uint8(3), []byte{0, 0, 0}, uint32(2), []byte("hi"))
		s.put(uint8(0), uint8(0), uint16(2))
		s.put(rect(1, 1, 1, 1, encodingRaw)...)
		s.put([]byte{10, 20, 30, 0})
		s.put(rect(2, 2, 1, 1, encodingRaw)...)
		s.put([]byte{1, 2, 3, 0})
		s.expect(10)
		s.put(uint8(0), uint8(0), uint16(1))
		s.put(rect(0, 0, 2, 2, encodingDesktopSize)...)
		if req := s.expect(10); req[1] != 0 || req[7] != 2 {
			t.Errorf("request %v after a resize is not for the whole new screen", req)
		}
		s.put(uint8(0), uint8(0), uint16(1))
		s.put(rect(0, 0, 2, 2, encodingRaw)...)
		s.put(make([]byte, 16))
	})
	_, dirty, err := c.Next(t.Context())
	if err != nil || dirty != image.Rect(0, 0, 4, 3) {
		t.Fatal(dirty, err)
	}
	img, dirty, err := c.Next(t.Context())
	if err != nil || dirty != image.Rect(1, 1, 3, 3) {
		t.Fatal(dirty, err)
	}
	if px := img.RGBAAt(1, 1); px.R != 10 || px.G != 20 || px.B != 30 || px.A != 255 {
		t.Fatal(px)
	}
	img, dirty, err = c.Next(t.Context())
	if err != nil || img.Rect != image.Rect(0, 0, 2, 2) || dirty != img.Rect {
		t.Fatal(img.Rect, dirty, err)
	}
}

func TestStaticScreenStaysAwakeAndCancels(t *testing.T) {
	woke := make(chan struct{})
	c := serve(t, func(s *server) {
		s.expect(10)
		if msg := s.expect(8); msg[0] != 6 {
			t.Errorf("expected an empty clipboard, got %v", msg)
		}
		close(woke)
		io.Copy(io.Discard, s)
	})
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-woke; cancel() }()
	if _, _, err := c.Next(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestRejectsBadServerData(t *testing.T) {
	for name, r := range map[string][]any{
		"outside":  rect(3, 0, 2, 1, encodingRaw),
		"encoding": rect(0, 0, 1, 1, 7),
		"size":     rect(0, 0, 0, 9, encodingDesktopSize),
	} {
		t.Run(name, func(t *testing.T) {
			c := serve(t, func(s *server) {
				s.expect(10)
				s.put(uint8(0), uint8(0), uint16(1))
				s.put(r...)
				io.Copy(io.Discard, s)
			})
			if _, _, err := c.Next(t.Context()); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	if _, err := Dial(t.Context(), "tcp", "192.0.2.1:5900"); err == nil {
		t.Fatal("accepted an address off this host")
	}
}

func TestPointer(t *testing.T) {
	got := make(chan []byte, 1)
	c := serve(t, func(s *server) { got <- s.expect(6) })
	if err := c.Pointer(258, -4, ButtonLeft); err != nil {
		t.Fatal(err)
	}
	if b := <-got; string(b) != string([]byte{5, 1, 1, 2, 0, 0}) {
		t.Fatal(b)
	}
}
