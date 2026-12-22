package harmony

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"io"
	"sync"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
)

// screenScript prints the screen as JPEG in base64, ending with a dot, each
// time it changes. One shell runs for the whole share, so a picture costs no
// hdc process, no file transfer and no separate cleanup. The dot is also
// printed for an unchanged screen: once hdc is gone, printing it fails and
// ends the loop, so nothing keeps running in the guest.
const screenScript = `f=/data/local/tmp/clivm-live-$$.jpeg
trap 'rm -f $f' EXIT
trap 'exit 1' HUP INT PIPE TERM
old=
while snapshot_display -t jpeg -f $f >/dev/null 2>&1; do
new=$(cksum <$f)
if [ "$new" != "$old" ]; then old=$new; base64 <$f || exit 1; else sleep 0.1; fi
echo . || exit 1
done`

const maxShellPicture = 32 << 20

// shellScreen carries pictures only. Input goes through uitest, one command
// per gesture, and no longer waits for a picture.
type shellScreen struct {
	out   io.ReadCloser
	fresh chan struct{}
	done  chan struct{} // closed when the shell ends, after err is set
	err   error
	close sync.Once

	mu       sync.Mutex
	data     []byte // newest JPEG not yet returned
	captured time.Time

	shown *image.RGBA // owned by NextFrame
}

func openShellScreen(ctx context.Context, start func(...string) (io.ReadCloser, error)) (adapters.LiveSession, error) {
	if start == nil {
		return nil, adapters.ErrNoLiveScreen
	}
	out, err := start("shell", screenScript)
	if err != nil {
		return nil, err
	}
	s := &shellScreen{out: out, fresh: make(chan struct{}, 1), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		s.err = s.read()
	}()
	// A guest without these tools ends at once and is polled instead.
	select {
	case <-s.fresh:
		s.fresh <- struct{}{}
		return s, nil
	case <-s.done:
		s.Close()
		return nil, fmt.Errorf("%w: %w", adapters.ErrNoLiveScreen, s.err)
	case <-ctx.Done():
		s.Close()
		return nil, ctx.Err()
	}
}

func (s *shellScreen) read() error {
	lines := bufio.NewScanner(s.out)
	lines.Buffer(nil, maxShellPicture)
	var text []byte
	for lines.Scan() {
		line := bytes.TrimSpace(lines.Bytes())
		if !bytes.Equal(line, []byte(".")) {
			if len(text)+len(line) > maxShellPicture {
				return errors.New("oversized screen picture")
			}
			text = append(text, line...)
			continue
		}
		if len(text) == 0 {
			continue
		}
		data, err := base64.StdEncoding.AppendDecode(nil, text)
		if err != nil {
			return fmt.Errorf("screen shell printed %.200q", text)
		}
		text = text[:0]
		s.mu.Lock()
		s.data, s.captured = data, time.Now()
		s.mu.Unlock()
		select {
		case s.fresh <- struct{}{}:
		default:
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return fmt.Errorf("screen shell ended: %.200q", text)
}

func (s *shellScreen) NextFrame(ctx context.Context) (*adapters.LiveFrame, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.done:
			return nil, s.err
		case <-s.fresh:
		}
		s.mu.Lock()
		data, at := s.data, s.captured
		s.data = nil
		s.mu.Unlock()
		if data == nil {
			continue
		}
		src, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		img := image.NewRGBA(image.Rectangle{Max: src.Bounds().Size()})
		draw.Draw(img, img.Rect, src, src.Bounds().Min, draw.Src)
		dirty := adapters.ChangedArea(s.shown, img)
		s.shown = img
		if dirty.Empty() {
			continue
		}
		return &adapters.LiveFrame{Image: img, Dirty: dirty, Width: img.Rect.Dx(), Height: img.Rect.Dy(), Scale: 1, Captured: at}, nil
	}
}

func (*shellScreen) Input(context.Context, protocol.RemoteInputEvent) error {
	return errors.ErrUnsupported
}

func (s *shellScreen) Close() error {
	s.close.Do(func() { s.out.Close() })
	<-s.done
	return nil
}
