package adapters

import (
	"testing"

	"clivm/internal/protocol"
)

func TestGesture(t *testing.T) {
	var g Gesture
	ev := func(kind string, x, y int) protocol.RemoteInputEvent {
		return protocol.RemoteInputEvent{Kind: kind, X: x, Y: y}
	}
	if _, _, drag := g.Pointer(ev("pointer_up", 50, 50)); drag {
		t.Fatal("release without press dragged")
	}
	g.Pointer(ev("pointer_down", 100, 200))
	if x, y, drag := g.Pointer(ev("pointer_up", 105, 190)); drag || x != 105 || y != 190 {
		t.Fatal("small move", x, y, drag)
	}
	g.Pointer(ev("pointer_down", 100, 200))
	g.Pointer(ev("pointer_move", 100, 400))
	if x, y, drag := g.Pointer(ev("pointer_up", 100, 600)); !drag || x != 100 || y != 200 {
		t.Fatal("drag", x, y, drag)
	}
	if _, _, drag := g.Pointer(ev("pointer_up", 100, 900)); drag {
		t.Fatal("press was reused")
	}
}
