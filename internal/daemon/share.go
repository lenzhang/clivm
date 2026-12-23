package daemon

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

func (s *session) control(ctx context.Context, owner p.ControlOwner) (p.SessionInfo, error) {
	defer s.publishLocked()
	switch owner {
	case p.OwnerAgentControl, p.OwnerHumanViewOnly, p.OwnerResyncUI:
		// The person's last event ends before the agent looks at the UI.
		if s.stream != nil {
			s.stream.allowInput(false)
		}
	}
	switch owner {
	case p.OwnerAgentControl, p.OwnerHumanViewOnly:
		if s.info.ControlOwner == p.OwnerHumanControl || s.info.ControlOwner == p.OwnerResyncUI {
			s.info.ControlOwner = p.OwnerResyncUI
			if err := s.exec.Resync(ctx); err != nil {
				return s.info, err
			}
		}
	case p.OwnerHumanControl:
	case p.OwnerResyncUI:
		s.info.ControlOwner = owner
		err := s.exec.Resync(ctx)
		return s.info, err
	default:
		return s.info, invalid("unknown control owner")
	}
	s.info.ControlOwner = owner
	if owner == p.OwnerHumanControl && s.stream != nil {
		s.stream.allowInput(true)
	}
	return s.info, nil
}

// sharedDevice is the screen and pointer of one particular share. Neither
// takes the session lock: an agent's action or UI dump can hold that for
// seconds, and a person watching or touching the guest must not wait for it.
// Ending the share cancels ctx, so an old callback cannot reach the guest
// after a stop, reset or replacement share.
type sharedDevice struct {
	adapters.DeviceAdapter
	session  *session
	cfg      p.ShareConfig
	epoch    uint64
	ctx      context.Context
	revoke   context.CancelFunc
	deadline time.Time
	timer    *time.Timer

	// input is held during one injection. Whoever takes control away waits
	// for that event, and no later one passes.
	input   sync.Mutex
	allowed bool
	live    adapters.LiveSession
	pressed *p.RemoteInputEvent

	liveFailure string // the last one logged, used by OpenLive only
}

func (v *sharedDevice) valid() bool {
	return v.ctx.Err() == nil && time.Now().Before(v.deadline)
}

// bind ends ctx with the share.
func (v *sharedDevice) bind(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithDeadline(ctx, v.deadline)
	stop := context.AfterFunc(v.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

// allowInput opens or closes the guest to the person's input. Closing lifts a
// pointer that is still down, for example when the viewer left during a drag.
func (v *sharedDevice) allowInput(allow bool) {
	v.input.Lock()
	defer v.input.Unlock()
	v.allowed = allow
	if allow || v.pressed == nil {
		return
	}
	up := *v.pressed
	up.Kind, v.pressed = "pointer_up", nil
	if v.live != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		v.live.Input(ctx, up)
	}
}

func (v *sharedDevice) control(owner p.ControlOwner) error {
	s := v.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream != v || !v.valid() || owner == p.OwnerHumanControl && v.cfg.Mode != p.ShareInteractive {
		return errors.New("share control unavailable")
	}
	_, err := s.control(s.ctx, owner)
	if s.ctx.Err() != nil && owner != p.OwnerHumanControl {
		// The session ended while the agent was looking at the UI again.
		// Nobody needs that any more, so it is no failure of the end.
		return nil
	}
	return err
}

func (v *sharedDevice) inject(ctx context.Context, ev p.RemoteInputEvent, send func(context.Context, p.RemoteInputEvent) error) error {
	v.input.Lock()
	defer v.input.Unlock()
	if !v.valid() || v.cfg.Mode != p.ShareInteractive || !v.allowed {
		return errors.New("human control required")
	}
	ctx, cancel := v.bind(ctx)
	defer cancel()
	if err := send(ctx, ev); err != nil {
		return err
	}
	switch ev.Kind {
	case "pointer_down":
		v.pressed = &ev
	case "pointer_move":
		if v.pressed != nil {
			v.pressed.X, v.pressed.Y = ev.X, ev.Y
		}
	case "pointer_up":
		v.pressed = nil
	}
	return nil
}

func (v *sharedDevice) InjectRemoteInput(ctx context.Context, ev p.RemoteInputEvent) error {
	return v.inject(ctx, ev, v.DeviceAdapter.InjectRemoteInput)
}

// The share recorder resolves selectors against the pre-input tree.
func (v *sharedDevice) InspectUI(ctx context.Context, epoch uint64, q p.UIQuery) (*p.UISnapshot, error) {
	s := v.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream != v || !v.valid() || epoch != v.epoch {
		return nil, errors.New("inactive share")
	}
	ctx, cancel := v.bind(ctx)
	defer cancel()
	return s.device.InspectUI(ctx, epoch, q)
}

func (v *sharedDevice) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	if !v.valid() || epoch != 0 && epoch != v.epoch {
		return nil, errors.New("inactive share")
	}
	ctx, cancel := v.bind(ctx)
	defer cancel()
	return v.DeviceAdapter.CaptureFrame(ctx, v.epoch)
}

func (v *sharedDevice) OpenLive(ctx context.Context) (adapters.LiveSession, error) {
	if !v.valid() {
		return nil, errors.New("inactive share")
	}
	open, cancel := v.bind(ctx)
	defer cancel()
	live, err := adapters.OpenLive(open, v.DeviceAdapter)
	if err != nil {
		// The share falls back to polling, which looks like a slow guest.
		// It tries again every few seconds, so report each reason once.
		if reason := err.Error(); err != adapters.ErrNoLiveScreen && open.Err() == nil && reason != v.liveFailure {
			v.liveFailure = reason
			log.Printf("Polling a shared screen (%s), as its live channel failed: %v", v.DeviceAdapter.Name(), err)
		}
		return nil, err
	}
	v.input.Lock()
	v.live = live
	v.input.Unlock()
	return &sharedLive{view: v, live: live}, nil
}

type sharedLive struct {
	view *sharedDevice
	live adapters.LiveSession
}

func (l *sharedLive) NextFrame(ctx context.Context) (*adapters.LiveFrame, error) {
	ctx, cancel := l.view.bind(ctx)
	defer cancel()
	return l.live.NextFrame(ctx)
}

func (l *sharedLive) Input(ctx context.Context, ev p.RemoteInputEvent) error {
	return l.view.inject(ctx, ev, l.live.Input)
}

func (l *sharedLive) Close() error {
	l.view.input.Lock()
	if l.view.live == l.live {
		// Close lifts the pointer.
		l.view.live, l.view.pressed = nil, nil
	}
	l.view.input.Unlock()
	return l.live.Close()
}

func (s *session) startShare(ctx context.Context, req p.ShareRequest) (*p.ShareLease, error) {
	if s.share == nil {
		return nil, unsupported("sharing unavailable")
	}
	duration, err := ttl(req.TTLSeconds)
	if err != nil {
		return nil, err
	}
	if req.Mode == "" {
		req.Mode = p.ShareViewOnly
	}
	if req.MaxViewers == 0 {
		req.MaxViewers = 2
	}
	if err = s.stopShare(ctx); err != nil {
		return nil, err
	}
	cfg := p.ShareConfig{SessionID: s.info.Identity.SessionID, TTL: min(duration, time.Until(s.info.ExpiresAt)), Mode: req.Mode, MaxViewers: req.MaxViewers, RelayURL: req.RelayURL, LAN: req.LAN, LANPort: req.LANPort}
	view := &sharedDevice{DeviceAdapter: s.device, session: s, cfg: cfg, epoch: s.info.Identity.Epoch, deadline: time.Now().Add(cfg.TTL)}
	view.ctx, view.revoke = context.WithCancel(s.ctx)
	s.stream = view
	info := s.info
	s.mu.Unlock()
	lease, err := s.share.StartShare(ctx, info, view, cfg, view.control)
	s.mu.Lock()
	if err == nil && lease == nil {
		err = errors.New("missing share lease")
	}
	if err != nil {
		return nil, errors.Join(err, s.stopShare(ctx))
	}
	view.timer = time.AfterFunc(time.Until(view.deadline), func() {
		_, _ = s.run(s.ctx, func(ctx context.Context) (any, error) {
			if s.stream == view {
				return nil, s.stopShare(ctx)
			}
			return nil, nil
		})
	})
	s.info.ShareURL = lease.LANURL
	if lease.RelayShareURL != "" {
		s.info.ShareURL = lease.RelayShareURL
	}
	s.publishLocked()
	return lease, nil
}
func (s *session) stopShare(ctx context.Context) error {
	if s.stream == nil {
		return nil
	}
	if s.stream.timer != nil {
		s.stream.timer.Stop()
	}
	view := s.stream
	view.allowInput(false)
	view.revoke()
	s.stream = nil
	s.info.ShareURL = ""
	id := s.info.Identity.SessionID
	s.mu.Unlock()
	err := s.share.StopShare(ctx, id)
	s.mu.Lock()
	if s.ctx.Err() == nil && s.info.ControlOwner == p.OwnerHumanControl {
		_, syncErr := s.control(ctx, p.OwnerAgentControl)
		err = errors.Join(err, syncErr)
	}
	s.publishLocked()
	return err
}
