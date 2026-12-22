package qemu

import (
	"context"
	"errors"
	"sync"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
	"clivm/internal/rfb"
)

// LiveDisplay is the screen and absolute pointer of a QEMU guest, over QEMU's
// own VNC server. It needs nothing in the guest, so it also shows the lock
// screen and UAC prompts. Windows sees a mouse. The OpenHarmony image turns
// QEMU's tablet into its touch panel.
type LiveDisplay struct {
	screen *rfb.Client

	mu   sync.Mutex
	x, y int
	held byte // buttons that are down
}

// OpenLiveDisplay connects to a guest's VNC server, on a Unix socket or a
// loopback address.
func OpenLiveDisplay(ctx context.Context, network, address string) (*LiveDisplay, error) {
	screen, err := rfb.Dial(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &LiveDisplay{screen: screen}, nil
}

func (l *LiveDisplay) NextFrame(ctx context.Context) (*adapters.LiveFrame, error) {
	img, dirty, err := l.screen.Next(ctx)
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	return &adapters.LiveFrame{Image: img, Dirty: dirty, Width: b.Dx(), Height: b.Dy(), Scale: 1, Captured: time.Now()}, nil
}

// tapHold is how long a tap keeps the button down. A guest that samples its
// pointer can miss a press and release that arrive together.
const tapHold = 30 * time.Millisecond

func button(n int) byte {
	switch n {
	case 1:
		return rfb.ButtonMiddle
	case 2:
		return rfb.ButtonRight
	}
	return rfb.ButtonLeft
}

func (l *LiveDisplay) Input(ctx context.Context, ev protocol.RemoteInputEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	point := func(buttons byte) error {
		l.x, l.y = ev.X, ev.Y
		// Arrive first, press second: a touch panel starts its contact
		// where the pointer already is.
		if buttons&^l.held != 0 {
			if err := l.screen.Pointer(ev.X, ev.Y, l.held); err != nil {
				return err
			}
		}
		l.held = buttons
		return l.screen.Pointer(ev.X, ev.Y, buttons)
	}
	switch ev.Kind {
	case "pointer_down":
		return point(l.held | button(ev.Button))
	case "pointer_move":
		return point(l.held)
	case "pointer_up":
		return point(l.held &^ button(ev.Button))
	case "tap":
		if err := point(l.held | button(ev.Button)); err != nil {
			return err
		}
		time.Sleep(tapHold)
		return point(l.held &^ button(ev.Button))
	}
	return errors.ErrUnsupported
}

// Close lifts the pointer, so a viewer who disconnects during a drag does
// not leave the guest holding it.
func (l *LiveDisplay) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held != 0 {
		l.held = 0
		l.screen.Pointer(l.x, l.y, 0)
	}
	return l.screen.Close()
}
