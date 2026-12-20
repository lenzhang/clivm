package adapters

import (
	"sync"

	"clivm/internal/protocol"
)

// DragSlop is how far, in screenshot pixels, a remote pointer may move
// between press and release and still count as a tap.
const DragSlop = 12

// Gesture turns a share viewer's pointer_down and pointer_up into one tap
// or swipe, for devices that take whole gestures rather than pointer events.
// The zero value is ready to use.
type Gesture struct {
	mu   sync.Mutex
	down *protocol.RemoteInputEvent
}

// Pointer records a pointer_down. For a pointer_up it returns where the
// gesture started and whether the pointer moved far enough to be a drag.
// Otherwise it returns ev's own point.
func (g *Gesture) Pointer(ev protocol.RemoteInputEvent) (x, y int, drag bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch ev.Kind {
	case "pointer_down":
		g.down = &ev
	case "pointer_up":
		start := g.down
		g.down = nil
		if start != nil && (abs(ev.X-start.X) > DragSlop || abs(ev.Y-start.Y) > DragSlop) {
			return start.X, start.Y, true
		}
	}
	return ev.X, ev.Y, false
}

func abs(n int) int { return max(n, -n) }
