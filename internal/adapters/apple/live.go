package apple

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"io"
	"net/textproto"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

// liveDivisor scales the live picture down. Decoding a full-size iPhone
// screen takes 21 ms on an M5 Pro, too long for 60 pictures per second, and
// one of half the size takes 6 ms.
const liveDivisor = 2

const maxLivePicture = 32 << 20

// simLive is the screen and the touch panel of a Simulator while someone
// watches. It has its own input process, so that reading the UI tree, which
// takes most of a second, never delays a touch.
type simLive struct {
	screen baguetteScreen
	cmd    *exec.Cmd
	stderr tail
	stdin  io.Closer
	input  *Baguette

	fresh chan struct{}
	done  chan struct{} // closed when the stream ends, after err is set
	err   error
	mu    sync.Mutex
	data  []byte // newest picture
	at    time.Time

	shown *image.RGBA // owned by NextFrame

	hand hand
}

// hand turns what a person does in the browser into touches and text.
type hand struct {
	scale float64 // pixels per point
	touch func(ctx context.Context, phase string, x, y float64) error
	input interface {
		simInput
		wheel(ctx context.Context, x, y, dx, dy float64) error
		paste(ctx context.Context, text string) error
	}

	down         bool // owned by do, like lastX and lastY
	lastX, lastY float64

	typing struct {
		sync.Mutex
		text string
		busy chan struct{} // closed when nothing is on its way, nil before
		err  error
	}
}

// OpenLive implements adapters.LiveScreen.
func (s *Simulator) OpenLive(ctx context.Context) (adapters.LiveSession, error) {
	if s.Baguette == nil {
		return nil, adapters.ErrNoLiveScreen
	}
	size, err := s.Baguette.size(ctx)
	if err != nil {
		return nil, err
	}
	l := &simLive{screen: size, input: NewBaguette(s.Baguette.Bin, s.UDID), fresh: make(chan struct{}, 1), done: make(chan struct{})}
	l.input.screen = size
	l.hand = hand{scale: size.scale(), input: l.input, touch: func(ctx context.Context, phase string, x, y float64) error {
		return l.input.touch(ctx, map[string]any{"type": "touch1-" + phase, "x": x, "y": y})
	}}
	l.cmd = l.input.command("stream", "--format", "mjpeg", "--fps", "60", "--scale", strconv.Itoa(liveDivisor))
	l.cmd.Stderr = &l.stderr
	// The process takes settings from stdin. It must stay open.
	if l.stdin, err = l.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	out, err := l.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = l.cmd.Start(); err != nil {
		return nil, fmt.Errorf("baguette stream: %w", err)
	}
	go func() {
		err := l.read(out)
		l.cmd.Process.Kill()
		l.cmd.Wait()
		l.err = fmt.Errorf("baguette stream ended: %s: %w", cmp.Or(l.stderr.String(), "no message"), err)
		close(l.done)
	}()
	// The stream starts with the current screen, even if nothing moves.
	select {
	case <-l.fresh:
		// NextFrame takes it, or a newer one that has arrived since.
		select {
		case l.fresh <- struct{}{}:
		default:
		}
		return l, nil
	case <-l.done:
		err = l.err
	case <-ctx.Done():
		err = ctx.Err()
	}
	l.Close()
	return nil, err
}

// read keeps the newest picture of a multipart stream whose parts all have a
// Content-Length.
func (l *simLive) read(out io.Reader) error {
	r := bufio.NewReaderSize(out, 1<<20)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		// Only a part has a length. The rest is boundaries and other headers.
		name, value, _ := strings.Cut(line, ":")
		if textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(name)) != "Content-Length" {
			continue
		}
		size, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || size <= 0 || size > maxLivePicture {
			return fmt.Errorf("picture of %.20q bytes", value)
		}
		for strings.TrimSpace(line) != "" {
			if line, err = r.ReadString('\n'); err != nil {
				return err
			}
		}
		data := make([]byte, size)
		if _, err = io.ReadFull(r, data); err != nil {
			return err
		}
		l.mu.Lock()
		l.data, l.at = data, time.Now()
		l.mu.Unlock()
		select {
		case l.fresh <- struct{}{}:
		default:
		}
	}
}

func (l *simLive) NextFrame(ctx context.Context) (*adapters.LiveFrame, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-l.done:
			return nil, l.err
		case <-l.fresh:
		}
		l.mu.Lock()
		data, at := l.data, l.at
		l.mu.Unlock()
		src, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("baguette stream: %w", err)
		}
		img := image.NewRGBA(image.Rectangle{Max: src.Bounds().Size()})
		draw.Draw(img, img.Rect, src, src.Bounds().Min, draw.Src)
		dirty := adapters.ChangedArea(l.shown, img)
		l.shown = img
		if dirty.Empty() {
			continue
		}
		size := l.screen.Target.PixelSize
		return &adapters.LiveFrame{Image: img, Dirty: dirty, Width: size.Width, Height: size.Height, Scale: l.screen.scale(), Captured: at}, nil
	}
}

func (l *simLive) Input(ctx context.Context, ev p.RemoteInputEvent) error {
	return l.hand.do(ctx, ev)
}

func (h *hand) do(ctx context.Context, ev p.RemoteInputEvent) error {
	if ev.Kind == "text" {
		return h.text(ev.Text)
	}
	// Whatever comes after text must also arrive after it.
	if err := h.typed(ctx); err != nil {
		return err
	}
	x, y := float64(ev.X)/h.scale, float64(ev.Y)/h.scale
	send := func(phase string, x, y float64) error { return h.touch(ctx, phase, x, y) }
	switch ev.Kind {
	case "pointer_down":
		if h.down {
			if err := send("up", h.lastX, h.lastY); err != nil {
				return err
			}
		}
		h.down, h.lastX, h.lastY = true, x, y
		return send("down", x, y)
	case "pointer_move":
		if !h.down {
			return nil
		}
		h.lastX, h.lastY = x, y
		return send("move", x, y)
	case "pointer_up":
		if !h.down {
			return nil
		}
		h.down = false
		return send("up", x, y)
	case "tap":
		return h.input.tap(ctx, x, y)
	case "wheel":
		return h.input.wheel(ctx, x, y, float64(ev.DeltaX)/h.scale, float64(ev.DeltaY)/h.scale)
	case "key":
		return h.input.key(ctx, ev.Key)
	}
	return errors.ErrUnsupported
}

// text collects what a person types while the previous text is still on its
// way. One paste takes more than half a second, however long the text is.
func (h *hand) text(text string) error {
	t := &h.typing
	t.Lock()
	defer t.Unlock()
	if err := t.err; err != nil {
		t.err = nil
		return err
	}
	t.text += text
	if t.busy != nil {
		return nil // the paste that is running takes this text next
	}
	t.busy = make(chan struct{})
	go func() {
		for {
			t.Lock()
			text := t.text
			t.text = ""
			if text == "" || t.err != nil {
				close(t.busy)
				t.busy = nil
				t.Unlock()
				return
			}
			t.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), baguetteTimeout)
			err := h.input.paste(ctx, text)
			cancel()
			t.Lock()
			t.err = err
			t.Unlock()
		}
	}()
	return nil
}

// typed waits for the text sent so far.
func (h *hand) typed(ctx context.Context) error {
	t := &h.typing
	t.Lock()
	busy := t.busy
	t.Unlock()
	if busy != nil {
		select {
		case <-busy:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t.Lock()
	defer t.Unlock()
	err := t.err
	t.err = nil
	return err
}

// release ends what is under way.
func (h *hand) release(ctx context.Context) {
	h.typed(ctx)
	if h.down {
		h.touch(ctx, "up", h.lastX, h.lastY)
		h.down = false
	}
}

func (l *simLive) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	l.hand.release(ctx)
	l.input.Close()
	l.stdin.Close()
	l.cmd.Process.Kill()
	<-l.done
	return nil
}
