package harmony

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
)

// screenLoops is how many loops capture at once. snapshot_display takes 40 ms
// or more, nearly all of it to start and connect, so one loop gives 20
// pictures per second at best.
const screenLoops = 5

// screenScript is loop number $k. It prints the screen as JPEG in base64 each
// time it changes, after the time when it was captured and ending with a dot.
// One shell runs for the whole share, so a picture costs no hdc process, no
// file transfer and no separate cleanup.
//
// The loops take turns with a line in the pipe $m-turn. Whoever has it starts
// a capture and passes it on 16 ms later. Left alone they would all ask for
// the same frame and then leave a gap. $m holds the word "still" once a
// capture found nothing new, and the loop whose turn it is then keeps the
// line until the next capture, 100 ms later. A change or an input writes
// another word. Pauses read from the pipe, which starts no process. File times
// cannot replace $m: the guest's shell compares whole seconds. Without a pipe,
// or a shell that reads with a timeout, the first loop works alone.
//
// The dot is also printed for an unchanged screen: once hdc is gone, printing
// it fails and ends the loop, so nothing keeps running in the guest.
const screenScript = `f=$m-$k.jpeg p=$m-turn
trap 'rm -f $f $m $p' EXIT
trap 'exit 1' HUP INT PIPE TERM
word() { v=; { read v <$m; } 2>/dev/null; }
pause() { read -t $1 x <&3; }
turn() { until read -t 2 x <&3; do echo . || exit 1; [ $k = 1 ] && break; done; }
pass() { echo >&3; }
if [ $k = 1 ]; then
command -v uinput >/dev/null && echo touch
{ mkfifo $p && exec 3<>$p && pass && read -t 0.5 x <&3 && pass; } 2>/dev/null || rm -f $p
fi
if [ ! -p $p ]; then
[ $k = 1 ] || exit 1
pause() { sleep $1; }
turn() { :; }
pass() { :; }
elif [ $k != 1 ]; then exec 3<>$p; fi
old=
while :; do
turn
word
for i in 1 2 3 4; do
[ "$v" = still ] || break
pause 0.025
word
done
seen=$v
t=${EPOCHREALTIME:-$(date +%s.%N)}
snapshot_display -t jpeg -f $f >/dev/null 2>&1 &
[ "$seen" = still ] || { pause 0.016; pass; }
wait $! || exit 1
new=$(cksum <$f)
if [ "$new" != "$old" ]; then old=$new; echo $t >$m; echo "at $t"; base64 <$f || exit 1
else word; [ "$v" = "$seen" ] && echo still >$m; fi
[ "$seen" = still ] && pass
echo . || exit 1
done`

const maxShellPicture = 32 << 20

// shellScreen is the screen and touch panel of a guest that offers nothing
// but a shell, such as DevEco's emulator.
type shellScreen struct {
	run   func(context.Context, ...string) ([]byte, error)
	mark  string // $m
	loops []io.ReadCloser
	fresh chan struct{}
	done  chan struct{} // closed when the first loop ends, after err is set
	err   error
	close sync.Once
	work  sync.WaitGroup

	mu       sync.Mutex
	img      *image.RGBA // newest picture
	taken    float64     // when the guest captured it, on its clock
	captured time.Time
	touch    bool // the guest has uinput

	shown *image.RGBA // owned by NextFrame

	// Input is called by one goroutine at a time.
	held bool
	x, y int
}

func openShellScreen(ctx context.Context, start func(...string) (io.ReadCloser, error), run func(context.Context, ...string) ([]byte, error)) (adapters.LiveSession, error) {
	if start == nil {
		return nil, adapters.ErrNoLiveScreen
	}
	s := &shellScreen{run: run, mark: "/data/local/tmp/clivm-live-" + rand.Text(), fresh: make(chan struct{}, 1), done: make(chan struct{})}
	loop := func(k int) error {
		out, err := start("shell", fmt.Sprintf("m=%s k=%d\n%s", s.mark, k, screenScript))
		if err != nil {
			return err
		}
		s.loops = append(s.loops, out)
		s.work.Go(func() {
			err := s.read(out)
			if k == 1 {
				s.err = err
				close(s.done)
			}
		})
		return nil
	}
	if err := loop(1); err != nil {
		return nil, err
	}
	// A guest without these tools ends at once and is polled instead.
	select {
	case <-s.fresh:
		s.fresh <- struct{}{}
	case <-s.done:
		s.Close()
		return nil, fmt.Errorf("%w: %w", adapters.ErrNoLiveScreen, s.err)
	case <-ctx.Done():
		s.Close()
		return nil, ctx.Err()
	}
	for k := 2; k <= screenLoops; k++ {
		if loop(k) != nil {
			break // fewer pictures per second
		}
	}
	return s, nil
}

// read handles the output of one loop. Each loop decodes its own pictures, so
// that a large screen does not hold up the others.
func (s *shellScreen) read(out io.Reader) error {
	lines := bufio.NewScanner(out)
	lines.Buffer(nil, maxShellPicture)
	var text []byte
	var at float64
	for lines.Scan() {
		line := bytes.TrimSpace(lines.Bytes())
		if string(line) == "touch" {
			s.mu.Lock()
			s.touch = true
			s.mu.Unlock()
			continue
		}
		if t, ok := strings.CutPrefix(string(line[:min(len(line), 40)]), "at "); ok {
			at, _ = strconv.ParseFloat(t, 64)
			continue
		}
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
		now := time.Now()
		src, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("screen shell: %w", err)
		}
		img := image.NewRGBA(image.Rectangle{Max: src.Bounds().Size()})
		draw.Draw(img, img.Rect, src, src.Bounds().Min, draw.Src)
		s.mu.Lock()
		// Loops can finish in another order than they captured.
		newer := s.img == nil || at >= s.taken
		if newer {
			s.img, s.taken, s.captured = img, at, now
		}
		s.mu.Unlock()
		if !newer {
			continue
		}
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
		img, at := s.img, s.captured
		s.mu.Unlock()
		dirty := adapters.ChangedArea(s.shown, img)
		s.shown = img
		if dirty.Empty() {
			continue
		}
		return &adapters.LiveFrame{Image: img, Dirty: dirty, Width: img.Rect.Dx(), Height: img.Rect.Dy(), Scale: 1, Captured: at}, nil
	}
}

// Input presses, moves and lifts a finger with uinput as the viewer does it.
// Without uinput the adapter runs one command per gesture instead, after the
// finger is lifted.
func (s *shellScreen) Input(ctx context.Context, ev protocol.RemoteInputEvent) error {
	s.mu.Lock()
	touch := s.touch
	s.mu.Unlock()
	if !touch {
		return errors.ErrUnsupported
	}
	x, y := max(0, ev.X), max(0, ev.Y)
	switch ev.Kind {
	case "pointer_down":
		s.held, s.x, s.y = true, x, y
		return s.inject(ctx, fmt.Sprintf("-d %d %d", x, y))
	case "pointer_move":
		if !s.held || x == s.x && y == s.y {
			return nil
		}
		// Glide for about as long as it takes to send the next move.
		args := fmt.Sprintf("-m %d %d %d %d 20", s.x, s.y, x, y)
		s.x, s.y = x, y
		return s.inject(ctx, args)
	case "pointer_up":
		s.held = false
		return s.inject(ctx, fmt.Sprintf("-u %d %d", x, y))
	case "tap":
		return s.inject(ctx, fmt.Sprintf("-c %d %d", x, y))
	}
	return errors.ErrUnsupported
}

// inject starts uinput and does not wait for it. It sends its event at once,
// but then lingers for 80 ms, during which a finger would stand still.
func (s *shellScreen) inject(ctx context.Context, args string) error {
	// hdc waits for a plain ( ... ) & to end, but not for another program.
	_, err := s.run(ctx, "shell", fmt.Sprintf("echo $$ >%[1]s; sh -c 'uinput -T %[2]s; [ -f %[1]s ] && echo $$ >%[1]s' >/dev/null 2>&1 &", s.mark, args))
	return err
}

func (s *shellScreen) Close() error {
	s.close.Do(func() {
		if s.held {
			// Do not leave the guest with a finger down.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			s.Input(ctx, protocol.RemoteInputEvent{Kind: "pointer_up", X: s.x, Y: s.y})
			cancel()
		}
		for _, out := range s.loops {
			out.Close()
		}
	})
	s.work.Wait()
	return nil
}
