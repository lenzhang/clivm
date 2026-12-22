package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/engine"
	p "clivm/internal/protocol"
)

type liveStub struct {
	*devStub
	inputs chan p.RemoteInputEvent
	closed chan struct{}
}

func (l *liveStub) OpenLive(context.Context) (adapters.LiveSession, error) { return l, nil }
func (l *liveStub) NextFrame(ctx context.Context) (*adapters.LiveFrame, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (l *liveStub) Input(_ context.Context, ev p.RemoteInputEvent) error {
	l.inputs <- ev
	return nil
}
func (l *liveStub) Close() error { close(l.closed); return nil }

func liveView(t *testing.T) (*session, *sharedDevice, *liveStub, adapters.LiveSession) {
	t.Helper()
	dev := &liveStub{devStub: &devStub{}, inputs: make(chan p.RemoteInputEvent, 10), closed: make(chan struct{})}
	ctx, revoke := context.WithCancel(t.Context())
	s := &session{device: dev, ctx: t.Context()}
	v := &sharedDevice{DeviceAdapter: dev, session: s, cfg: p.ShareConfig{Mode: p.ShareInteractive}, epoch: 1,
		ctx: ctx, revoke: revoke, deadline: time.Now().Add(time.Minute)}
	s.stream = v
	live, err := v.OpenLive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s, v, dev, live
}

func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal(what, "waited for the session lock")
	}
}

// An agent's UI dump holds the session lock for up to a second on some guests.
func TestSharedScreenIgnoresSessionLock(t *testing.T) {
	s, v, dev, live := liveView(t)
	v.allowInput(true)
	s.mu.Lock()
	defer s.mu.Unlock()
	within(t, "live input", func() {
		if err := live.Input(t.Context(), p.RemoteInputEvent{Kind: "tap"}); err != nil {
			t.Error(err)
		}
	})
	<-dev.inputs
	within(t, "input", func() {
		if err := v.InjectRemoteInput(t.Context(), p.RemoteInputEvent{Kind: "tap"}); err != nil {
			t.Error(err)
		}
	})
	within(t, "a frame", func() {
		if _, err := v.CaptureFrame(t.Context(), 1); err != nil {
			t.Error(err)
		}
	})
}

func TestTakingControlBackLiftsPointer(t *testing.T) {
	_, v, dev, live := liveView(t)
	if live.Input(t.Context(), p.RemoteInputEvent{Kind: "tap"}) == nil {
		t.Fatal("input without control")
	}
	v.allowInput(true)
	for _, ev := range []p.RemoteInputEvent{{Kind: "pointer_down", X: 1, Y: 2}, {Kind: "pointer_move", X: 30, Y: 40}} {
		if err := live.Input(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
		<-dev.inputs
	}
	v.allowInput(false)
	if up := <-dev.inputs; up.Kind != "pointer_up" || up.X != 30 || up.Y != 40 {
		t.Fatalf("%+v", up)
	}
	if live.Input(t.Context(), p.RemoteInputEvent{Kind: "pointer_move"}) == nil || len(dev.inputs) != 0 {
		t.Fatal("input after the agent took control")
	}
	// Ending the share ends a frame wait and refuses everything after it.
	time.AfterFunc(20*time.Millisecond, v.revoke)
	within(t, "ending a share", func() {
		if _, err := live.NextFrame(context.Background()); err == nil {
			t.Error("frame after the share ended")
		}
	})
	if _, err := v.OpenLive(t.Context()); err == nil {
		t.Fatal("live channel after the share ended")
	}
	live.Close()
	<-dev.closed
}

type goneDev struct {
	*liveStub
	looking chan struct{}
}

func (dev *goneDev) InspectUI(ctx context.Context, _ uint64, _ p.UIQuery) (*p.UISnapshot, error) {
	close(dev.looking)
	<-ctx.Done()
	return nil, errors.New("hdc: signal: killed")
}

// clivm down right after the last viewer left cuts the agent's look at the
// UI short, which must not make it fail.
func TestSessionEndsDuringHandback(t *testing.T) {
	s, v, stub, live := liveView(t)
	defer live.Close()
	dev := &goneDev{stub, make(chan struct{})}
	ctx, end := context.WithCancel(t.Context())
	s.ctx, s.device = ctx, dev
	s.info.ControlOwner = p.OwnerHumanControl
	s.exec = engine.NewExecutor(&s.info, dev, nil)
	go func() { <-dev.looking; end() }()
	if err := v.control(p.OwnerAgentControl); err != nil {
		t.Fatal(err)
	}
}
