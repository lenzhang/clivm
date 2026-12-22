package harmony

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"clivm/internal/protocol"
)

// fakeGuest is an hdc whose uitest loads the touch library at once or never.
type fakeGuest struct {
	t      *testing.T
	broken bool
	early  int // connections that hdc closes, as the library is not there yet
	size   string

	mu      sync.Mutex
	calls   []string
	touches []string
	ended   chan struct{}
	stop    func()
}

func (g *fakeGuest) run(_ context.Context, args ...string) ([]byte, error) {
	call := strings.Join(args, " ")
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, call)
	switch {
	case strings.HasPrefix(call, "shell uitest start-daemon"):
		if g.broken {
			return nil, errors.New("no uitest")
		}
	case strings.HasPrefix(call, "fport tcp:"):
		var port int
		var socket string
		if _, err := fmt.Sscanf(call, "fport tcp:%d localabstract:%s", &port, &socket); err != nil {
			return nil, err
		}
		i := slices.IndexFunc(g.calls, func(c string) bool { return strings.Contains(c, " "+socket+" ") })
		if i < 0 {
			return nil, errors.New("forwarded to nobody")
		}
		words := strings.Fields(g.calls[i])
		l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return nil, err
		}
		g.ended = make(chan struct{})
		go g.serve(l, words[len(words)-1])
	case strings.HasPrefix(call, "shell hidumper"):
		return []byte("screen[0]: id=0, render resolution=" + g.size + ", physical"), nil
	}
	return nil, nil
}

func (g *fakeGuest) serve(l net.Listener, token string) {
	defer close(g.ended)
	defer l.Close()
	for range g.early {
		if c, err := l.Accept(); err == nil {
			c.Close()
		}
	}
	c, err := l.Accept()
	if err != nil {
		return
	}
	defer c.Close()
	g.mu.Lock()
	g.stop = func() { c.Close() }
	g.mu.Unlock()
	lines := bufio.NewScanner(c)
	if !lines.Scan() || lines.Text() != token {
		return
	}
	fmt.Fprintln(c, "ready")
	for lines.Scan() {
		g.mu.Lock()
		g.touches = append(g.touches, lines.Text())
		g.mu.Unlock()
	}
}

func TestTouchPanel(t *testing.T) {
	g := &fakeGuest{t: t, early: 2}
	p, err := openTouch(t.Context(), g.run)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []struct {
		kind string
		x, y int
	}{
		{"pointer_move", 1, 1}, // a mouse passing by
		{"pointer_up", 1, 1},
		{"pointer_down", 10, 20},
		{"pointer_move", 10, 20},
		{"pointer_move", 12, 40},
		{"pointer_move", -3, 60},
		{"pointer_up", 0, 60},
		{"tap", 5, 6},
	} {
		if err := p.Input(t.Context(), protocol.RemoteInputEvent{Kind: e.kind, X: e.x, Y: e.y}); err != nil {
			t.Fatal(e, err)
		}
	}
	if err := p.Input(t.Context(), protocol.RemoteInputEvent{Kind: "text"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
	p.Close()
	p.Close()
	<-g.ended
	if want := []string{"d 10 20", "m 12 40", "m 0 60", "u 0 60", "d 5 6", "u 5 6"}; !slices.Equal(g.touches, want) {
		t.Fatalf("got %q", g.touches)
	}
	calls := strings.Join(g.calls, "\n")
	if !strings.Contains(calls, "fport rm tcp:") || !strings.Contains(calls, "shell rm -f /data/local/tmp/clivm-touch-") {
		t.Fatal("left something behind", calls)
	}

	g = &fakeGuest{t: t, broken: true}
	if _, err := openTouch(t.Context(), g.run); err == nil || !strings.Contains(strings.Join(g.calls, "\n"), "shell rm -f") {
		t.Fatal(err, g.calls)
	}
}

type fakeFrames struct {
	img    *image.RGBA
	index  uint64
	closed bool
}

func (f *fakeFrames) Index() uint64 { return f.index }
func (f *fakeFrames) Picture() (*image.RGBA, time.Time, error) {
	return f.img, time.Now(), nil
}
func (f *fakeFrames) Close() error { f.closed = true; return nil }

func TestSharedScreen(t *testing.T) {
	first := &fakeFrames{img: image.NewRGBA(image.Rect(0, 0, 10, 20)), index: 1}
	current := first
	g := &fakeGuest{t: t, size: "100x200"}
	s, err := openSharedScreen(t.Context(), func() (frameSource, error) { return current, nil }, g.run)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	next := func() (image.Rectangle, image.Point) {
		t.Helper()
		f, err := s.next(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if f == nil {
			return image.Rectangle{}, image.Point{}
		}
		if f.Image == current.img {
			t.Fatal("the picture is still the shared memory")
		}
		return f.Dirty, image.Pt(f.Width, f.Height)
	}
	if dirty, size := next(); dirty != image.Rect(0, 0, 10, 20) || size != image.Pt(100, 200) {
		t.Fatal(dirty, size)
	}
	first.img.Set(4, 7, color.White)
	if dirty, _ := next(); !dirty.Empty() {
		t.Fatal("shows a picture that is being written", dirty)
	}
	first.index++
	if dirty, _ := next(); dirty != image.Rect(4, 7, 5, 8) || s.img.RGBAAt(4, 7) != (color.RGBA{255, 255, 255, 255}) {
		t.Fatal(dirty)
	}
	first.index++
	if dirty, _ := next(); !dirty.Empty() {
		t.Fatal("shows the same picture twice", dirty)
	}
	// The device was turned, and the emulator shares other memory.
	current = &fakeFrames{img: image.NewRGBA(image.Rect(0, 0, 20, 10)), index: 1}
	s.checked = time.Time{}
	next()
	if dirty, size := next(); !first.closed || dirty != image.Rect(0, 0, 20, 10) || size != image.Pt(200, 100) {
		t.Fatal(first.closed, dirty, size)
	}

	// The share opens the screen again once the guest is gone.
	g.mu.Lock()
	g.stop()
	g.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := s.NextFrame(ctx); err == nil || ctx.Err() != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := s.next(t.Context()); !errors.Is(err, net.ErrClosed) || !current.closed {
		t.Fatal(err)
	}
}

func TestSharedScreenWithoutTouch(t *testing.T) {
	g := &fakeGuest{t: t, broken: true, size: "10x20"}
	s, err := openSharedScreen(t.Context(), func() (frameSource, error) {
		return &fakeFrames{img: image.NewRGBA(image.Rect(0, 0, 10, 20)), index: 1}, nil
	}, g.run)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if f, err := s.NextFrame(t.Context()); err != nil || f.Width != 10 {
		t.Fatal(f, err)
	}
	if err := s.Input(t.Context(), protocol.RemoteInputEvent{Kind: "pointer_down"}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
}
