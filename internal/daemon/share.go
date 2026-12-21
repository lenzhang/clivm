package daemon

import (
	"context"
	"errors"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

func (s *session) control(ctx context.Context, owner p.ControlOwner) (p.SessionInfo, error) {
	defer s.publishLocked()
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
	return s.info, nil
}

// Bind frame and remote input calls to this particular share. An old callback
// cannot reacquire control after stop, reset, or a replacement share.
type sharedDevice struct {
	adapters.DeviceAdapter
	session  *session
	cfg      p.ShareConfig
	deadline time.Time
	timer    *time.Timer
}

func (v *sharedDevice) valid() bool {
	s := v.session
	return s.stream == v && s.ctx.Err() == nil && time.Now().Before(v.deadline)
}
func (v *sharedDevice) control(owner p.ControlOwner) error {
	s := v.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if !v.valid() || owner == p.OwnerHumanControl && v.cfg.Mode != p.ShareInteractive {
		return errors.New("share control unavailable")
	}
	_, err := s.control(s.ctx, owner)
	return err
}
func (v *sharedDevice) InjectRemoteInput(ctx context.Context, ev p.RemoteInputEvent) error {
	s := v.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if !v.valid() || v.cfg.Mode != p.ShareInteractive || s.info.ControlOwner != p.OwnerHumanControl {
		return errors.New("human control required")
	}
	ctx, cancel := context.WithDeadline(ctx, v.deadline)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	return s.device.InjectRemoteInput(ctx, ev)
}

// The share recorder resolves selectors against the pre-input tree.
func (v *sharedDevice) InspectUI(ctx context.Context, epoch uint64, q p.UIQuery) (*p.UISnapshot, error) {
	s := v.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if !v.valid() || epoch != s.info.Identity.Epoch {
		return nil, errors.New("inactive share")
	}
	return s.device.InspectUI(ctx, epoch, q)
}
func (v *sharedDevice) CaptureFrame(ctx context.Context, epoch uint64) (*p.FramePacket, error) {
	s := v.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if !v.valid() || epoch != 0 && epoch != s.info.Identity.Epoch {
		return nil, errors.New("inactive share")
	}
	ctx, cancel := context.WithDeadline(ctx, v.deadline)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	return s.device.CaptureFrame(ctx, s.info.Identity.Epoch)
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
	cfg := p.ShareConfig{SessionID: s.info.Identity.SessionID, TTL: min(duration, time.Until(s.info.ExpiresAt)), Mode: req.Mode, MaxViewers: req.MaxViewers, RelayURL: req.RelayURL}
	view := &sharedDevice{DeviceAdapter: s.device, session: s, cfg: cfg, deadline: time.Now().Add(cfg.TTL)}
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
