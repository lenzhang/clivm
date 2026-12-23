package apple

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"sync"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

const (
	// The guest takes 26 ms for a picture. Asked for four at once, it makes
	// 36 per second, and no more with eight.
	phoneWorkers = 4
	// A screen that stands still for phoneRest is looked at only every
	// phoneIdle, which leaves the guest's processors to the app.
	phoneRest = 1500 * time.Millisecond
	phoneIdle = 200 * time.Millisecond
	// phoneGone ends a live view whose guest gives no more pictures.
	phoneGone = 10 * time.Second
)

// phoneLive is the screen of a virtual iPhone while someone watches.
type phoneLive struct {
	a    *Phone
	hand hand

	ctx   context.Context
	stop  context.CancelFunc
	work  sync.WaitGroup
	fresh chan struct{}
	done  chan struct{} // closed after err is set
	shown *image.RGBA   // owned by NextFrame

	mu     sync.Mutex
	turn   uint64    // of the newest request for a picture
	seen   uint64    // of the newest picture that came
	raw    []byte    // that picture
	moved  time.Time // when the screen last changed or was touched
	last   time.Time // when a picture last came
	frame  *adapters.LiveFrame
	framed uint64 // the turn of frame
	err    error
}

// OpenLive implements adapters.LiveScreen.
func (a *Phone) OpenLive(ctx context.Context) (adapters.LiveSession, error) {
	s, err := a.size(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	l := &phoneLive{a: a, fresh: make(chan struct{}, 1), done: make(chan struct{}), moved: now, last: now}
	l.hand = hand{scale: s.Scale, input: phoneInput{a}, touch: a.touch}
	l.ctx, l.stop = context.WithCancel(context.Background())
	for n := range phoneWorkers {
		l.work.Go(func() { l.watch(n == 0) })
	}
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

// watch takes one picture after the other. While the screen stands still,
// only the first of the watchers goes on, slowly.
func (l *phoneLive) watch(first bool) {
	for l.ctx.Err() == nil {
		l.mu.Lock()
		still := time.Since(l.moved) > phoneRest
		wait := still && (!first || time.Since(l.last) < phoneIdle)
		if !wait {
			l.turn++
		}
		turn := l.turn
		l.mu.Unlock()
		if wait {
			select {
			case <-l.ctx.Done():
			case <-time.After(15 * time.Millisecond):
			}
			continue
		}
		if err := l.look(turn); err != nil {
			l.mu.Lock()
			if time.Since(l.last) > phoneGone && l.err == nil && l.ctx.Err() == nil {
				l.err = fmt.Errorf("the virtual iPhone shows no picture: %w", err)
				close(l.done)
				l.stop()
			}
			l.mu.Unlock()
			select {
			case <-l.ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}

func (l *phoneLive) look(turn uint64) error {
	shot, err := l.a.screenshot(l.ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	l.mu.Lock()
	l.last = now
	late := turn < l.seen
	same := !late && bytes.Equal(shot.Data, l.raw)
	if !late {
		l.seen, l.raw = turn, shot.Data
	}
	if !late && !same {
		l.moved = now
	}
	l.mu.Unlock()
	if late || same {
		return nil
	}
	src, err := jpeg.Decode(bytes.NewReader(shot.Data))
	if err != nil {
		return err
	}
	f := &adapters.LiveFrame{Image: halve(src), Width: shot.Width, Height: shot.Height, Scale: shot.Scale, Captured: now}
	l.mu.Lock()
	defer l.mu.Unlock()
	if turn < l.framed {
		return nil
	}
	l.frame, l.framed = f, turn
	select {
	case l.fresh <- struct{}{}:
	default:
	}
	return nil
}

func (l *phoneLive) NextFrame(ctx context.Context) (*adapters.LiveFrame, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-l.done:
			return nil, l.err
		case <-l.fresh:
		}
		l.mu.Lock()
		f := *l.frame
		l.mu.Unlock()
		f.Dirty = adapters.ChangedArea(l.shown, f.Image)
		l.shown = f.Image
		if !f.Dirty.Empty() {
			return &f, nil
		}
	}
}

func (l *phoneLive) Input(ctx context.Context, ev p.RemoteInputEvent) error {
	// What follows should be seen at once.
	l.mu.Lock()
	l.moved = time.Now()
	l.mu.Unlock()
	return l.hand.do(ctx, ev)
}

func (l *phoneLive) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	l.hand.release(ctx)
	l.stop()
	l.work.Wait()
	return nil
}

// halve returns a picture of half the width and height, which is what a
// browser shows of an iPhone's screen, and a quarter of the work for the
// video encoder. H.264 needs an even width and height, so an odd last column
// or row is left out.
func halve(src image.Image) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx()/2&^1, b.Dy()/2&^1
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	ycc, ok := src.(*image.YCbCr)
	for y := range h {
		row := out.Pix[y*out.Stride:][:w*4]
		for x := range w {
			sx, sy := b.Min.X+2*x, b.Min.Y+2*y
			var c color.RGBA
			if ok {
				i := ycc.YOffset(sx, sy)
				luma := (int(ycc.Y[i]) + int(ycc.Y[i+1]) + int(ycc.Y[i+ycc.YStride]) + int(ycc.Y[i+ycc.YStride+1]) + 2) / 4
				j := ycc.COffset(sx, sy)
				c.R, c.G, c.B = color.YCbCrToRGB(uint8(luma), ycc.Cb[j], ycc.Cr[j])
			} else {
				c = color.RGBAModel.Convert(src.At(sx, sy)).(color.RGBA)
			}
			row[4*x], row[4*x+1], row[4*x+2], row[4*x+3] = c.R, c.G, c.B, 255
		}
	}
	return out
}

var errNoScreen = errors.New("unexpected screen of the virtual iPhone")
