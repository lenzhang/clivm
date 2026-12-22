package adapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"time"

	"clivm/internal/protocol"
)

// LiveScreen is an optional DeviceAdapter capability: a persistent channel
// for a person watching and touching the guest. CaptureFrame and
// InjectRemoteInput may start a process or a guest command per call, which
// suits an agent's occasional screenshot but not a video. An adapter without
// a live channel, or one whose OpenLive fails, falls back to those calls.
type LiveScreen interface {
	// OpenLive connects the channel. ctx bounds only the connection setup.
	// It returns errors.ErrUnsupported when this guest has no such channel.
	OpenLive(ctx context.Context) (LiveSession, error)
}

// LiveSession belongs to one share. NextFrame and Input may run at the same
// time, so a large frame never delays a touch. Neither is called
// concurrently with itself.
type LiveSession interface {
	// NextFrame waits until the screen changes and returns the newest
	// picture. Pictures the caller had no time for are skipped, not queued.
	NextFrame(ctx context.Context) (*LiveFrame, error)
	// Input injects one event and returns once the guest device has it. It
	// returns errors.ErrUnsupported for kinds this channel does not carry,
	// which then go through InjectRemoteInput.
	Input(ctx context.Context, ev protocol.RemoteInputEvent) error
	// Close disconnects and lifts any pointer that is still down.
	Close() error
}

// LiveFrame is the current screen. Image and Data stay valid until the next
// NextFrame call.
type LiveFrame struct {
	// Image has the whole screen and Dirty the part that differs from the
	// previous frame.
	Image *image.RGBA
	Dirty image.Rectangle
	// Data replaces Image when the guest already encodes its screen, as
	// Format ("jpeg" or "png").
	Data   []byte
	Format string
	// Width and Height are the coordinate space of input events, which is
	// larger than the picture when the source scales it down.
	Width, Height int
	Scale         float64
	Captured      time.Time
}

// ErrNoLiveScreen reports a device that is polled instead.
var ErrNoLiveScreen = fmt.Errorf("no live screen channel: %w", errors.ErrUnsupported)

// OpenLive opens the device's live channel, if it has one.
func OpenLive(ctx context.Context, device DeviceAdapter) (LiveSession, error) {
	if live, ok := device.(LiveScreen); ok {
		return live.OpenLive(ctx)
	}
	return nil, ErrNoLiveScreen
}

// ChangedArea returns the bounding box of the pixels that differ. It is all of
// b when a is nil or has another size.
func ChangedArea(a, b *image.RGBA) image.Rectangle {
	r := b.Bounds()
	if a == nil || a.Bounds() != r {
		return r
	}
	row := func(m *image.RGBA, y int) []byte { return m.Pix[m.PixOffset(r.Min.X, y):][:r.Dx()*4] }
	top, bottom := r.Min.Y, r.Max.Y
	for top < bottom && bytes.Equal(row(a, top), row(b, top)) {
		top++
	}
	for bottom > top && bytes.Equal(row(a, bottom-1), row(b, bottom-1)) {
		bottom--
	}
	if top == bottom {
		return image.Rectangle{}
	}
	left, right := r.Dx()*4, 0
	for y := top; y < bottom; y++ {
		p, q := row(a, y), row(b, y)
		for i := 0; i < left; i++ {
			if p[i] != q[i] {
				left = i
				break
			}
		}
		for i := len(p) - 1; i >= right; i-- {
			if p[i] != q[i] {
				right = i + 1
				break
			}
		}
	}
	return image.Rect(r.Min.X+left/4, top, r.Min.X+(right+3)/4, bottom)
}
