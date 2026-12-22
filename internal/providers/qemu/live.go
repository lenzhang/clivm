package qemu

import (
	"context"
	"errors"
	"image"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
	"clivm/internal/qemudisplay"
	"clivm/internal/rfb"
)

// LiveDisplay is the screen and absolute pointer of a QEMU guest, over QEMU's
// own display server. It needs nothing in the guest, so it also shows the lock
// screen and UAC prompts. Windows sees a mouse. The OpenHarmony image turns
// QEMU's tablet into its touch panel.
type LiveDisplay struct {
	screen guestScreen

	mu   sync.Mutex
	x, y int
	held byte // buttons that are down
}

// guestScreen is a connection to QEMU's D-Bus display or to its VNC server.
type guestScreen interface {
	Next(context.Context) (*image.RGBA, image.Rectangle, error)
	Pointer(x, y int, buttons byte) error
	Close() error
}

// DisplayOption returns the value for QEMU's -display option. That is the
// D-Bus display if bin has it, without a window or a bus.
func DisplayOption(ctx context.Context, bin string) string {
	out, _ := exec.CommandContext(ctx, bin, "-display", "help").Output()
	if slices.Contains(strings.Fields(string(out)), "dbus") {
		return dbusDisplay
	}
	return "none"
}

const dbusDisplay = "dbus,p2p=yes"

// OpenLiveDisplay connects to a guest's screen. handOver passes a socket to
// QEMU with AddDisplayClient. If the guest runs without the D-Bus display, it
// is nil or fails, and the VNC server at the given Unix socket or loopback
// address serves the screen, with fewer pictures per second.
func OpenLiveDisplay(ctx context.Context, handOver func(context.Context, *os.File) error, network, address string) (*LiveDisplay, error) {
	var refused error
	if handOver != nil {
		dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		screen, err := qemudisplay.Dial(dctx, handOver)
		if err == nil {
			return &LiveDisplay{screen: screen}, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		refused = err
	}
	screen, err := rfb.Dial(ctx, network, address)
	if err != nil {
		return nil, errors.Join(refused, err)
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
