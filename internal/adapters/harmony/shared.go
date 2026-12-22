package harmony

import (
	"context"
	"errors"
	"image"
	"log"
	"net"
	"sync"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
	provider "clivm/internal/providers/harmony"
)

// frameSource is a provider.SharedFrames.
type frameSource interface {
	Index() uint64
	Picture() (*image.RGBA, time.Time, error)
	Close() error
}

// sharedScreen shows the pictures that DevEco's emulator shares with this
// host. They cost the guest nothing and come at the rate of its display.
type sharedScreen struct {
	open func() (frameSource, error)
	// mu keeps Close from taking the memory away from a running NextFrame.
	mu     sync.Mutex
	closed bool
	frames frameSource
	// screen asks the guest for the size of its screen, which input uses. The
	// emulator scales a large picture down.
	screen  func(context.Context) (image.Point, error)
	size    image.Point
	touch   *touchPanel // nil if the guest cannot have one
	index   uint64
	img     *image.RGBA
	changed time.Time // when a picture came
	checked time.Time // when frames was last compared with the current one
}

func openSharedScreen(ctx context.Context, open func() (frameSource, error), run runFunc) (*sharedScreen, error) {
	frames, err := open()
	if err != nil {
		return nil, err
	}
	s := &sharedScreen{open: open, frames: frames, screen: func(ctx context.Context) (image.Point, error) { return provider.ScreenSize(ctx, run) }}
	if s.touch, err = openTouch(ctx, run); err != nil {
		if ctx.Err() != nil {
			frames.Close()
			return nil, ctx.Err()
		}
		log.Printf("Touches reach the HarmonyOS guest only as whole gestures: %v", err)
	}
	return s, nil
}

func (s *sharedScreen) NextFrame(ctx context.Context) (*adapters.LiveFrame, error) {
	var gone chan struct{}
	if s.touch != nil {
		gone = s.touch.done
	}
	for {
		if f, err := s.next(ctx); f != nil || err != nil {
			return f, err
		}
		// Look often while the screen moves, and seldom while it rests.
		wait := 8 * time.Millisecond
		if time.Since(s.changed) < time.Second {
			wait = time.Millisecond
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-gone:
			return nil, errors.New("the guest closed the touch channel")
		case <-time.After(wait):
		}
	}
}

// next returns nil if the screen has not changed.
func (s *sharedScreen) next(ctx context.Context) (*adapters.LiveFrame, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, net.ErrClosed
	}
	index := s.frames.Index()
	if s.img != nil && index == s.index {
		return nil, s.follow()
	}
	picture, at, err := s.frames.Picture()
	if err != nil {
		if s.img == nil {
			return nil, err
		}
		return nil, s.follow() // being replaced
	}
	dirty := adapters.ChangedArea(s.img, picture)
	s.index = index
	if dirty.Empty() {
		return nil, nil
	}
	if s.img == nil || s.img.Rect != picture.Rect {
		size, err := s.screen(ctx)
		if err != nil {
			return nil, err
		}
		if (size.X > size.Y) != (picture.Rect.Dx() > picture.Rect.Dy()) {
			size.X, size.Y = size.Y, size.X
		}
		s.size, s.img = size, image.NewRGBA(picture.Rect)
	}
	// The emulator may write the next picture meanwhile. Its index then
	// differs from s.index, and the next call shows the rest.
	for y := dirty.Min.Y; y < dirty.Max.Y; y++ {
		from, to := picture.PixOffset(dirty.Min.X, y), picture.PixOffset(dirty.Max.X, y)
		copy(s.img.Pix[from:to], picture.Pix[from:to])
	}
	now := time.Now()
	s.changed = now
	if age := now.Sub(at); age < 0 || age > time.Second {
		at = now
	}
	return &adapters.LiveFrame{Image: s.img, Dirty: dirty, Width: s.size.X, Height: s.size.Y, Scale: 1, Captured: at}, nil
}

// follow looks once a second whether the emulator has replaced the shared
// memory, as for a screen of another size. The old one then stands still.
func (s *sharedScreen) follow() error {
	if time.Since(s.checked) < time.Second {
		return nil
	}
	s.checked = time.Now()
	frames, err := s.open()
	if err != nil {
		return err
	}
	if frames.Index() == s.index {
		return frames.Close()
	}
	s.frames.Close()
	s.frames = frames
	return nil
}

func (s *sharedScreen) Input(ctx context.Context, ev protocol.RemoteInputEvent) error {
	if s.touch == nil {
		return errors.ErrUnsupported
	}
	return s.touch.Input(ctx, ev)
}

func (s *sharedScreen) Close() error {
	if s.touch != nil {
		s.touch.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.frames.Close()
}

// openShared returns ErrUnsupported if the emulator does not share its screen.
func (a *HarmonyAdapter) openShared(ctx context.Context) (adapters.LiveSession, error) {
	if a.SharedFrames == "" {
		return nil, errors.ErrUnsupported
	}
	s, err := openSharedScreen(ctx, func() (frameSource, error) {
		f, err := provider.OpenSharedFrames(a.SharedFrames)
		if err != nil {
			return nil, err // not a nil *SharedFrames in an interface
		}
		return f, nil
	}, a.run)
	if err != nil {
		return nil, err
	}
	return s, nil
}
