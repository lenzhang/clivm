// Package share serves a single guest's preview and virtual input per lease.
package share

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
)

// ControlCallback transfers the daemon's single-writer lock. Returning to
// OwnerAgentControl lets the daemon resync the UI before resuming the agent.
type ControlCallback func(target protocol.ControlOwner) error

// Manager's zero value is ready to use. Set configuration before first use.
type Manager struct {
	LANBaseURL string // Public daemon origin, default http://127.0.0.1:7331
	// FPS limits pictures per second, at most 60. The default is 30, and 60
	// for viewers of hardware-encoded H.264.
	FPS         int
	IdleTimeout time.Duration // Controller inactivity, default two minutes

	mu     sync.Mutex
	shares map[string]*session
	lan    []*lanServer
	// resolveLAN replaces the search for this computer's address in tests.
	resolveLAN func(string) (netip.Addr, error)
	encoding   atomic.Int64
}

func NewManager(lanBaseURL ...string) *Manager {
	m := &Manager{}
	if len(lanBaseURL) > 0 {
		m.LANBaseURL = lanBaseURL[0]
	}
	return m
}

func (m *Manager) Handler() http.Handler    { return http.HandlerFunc(m.serve) }
func (m *Manager) ActiveEncodingCount() int { return int(m.encoding.Load()) }

type session struct {
	lease          protocol.ShareLease
	lan            *lanServer // open to the local network there
	epoch          uint64
	device         adapters.DeviceAdapter
	control        ControlCallback
	interval, idle time.Duration
	fixedRate      bool // interval was set by the owner
	ctx            context.Context
	cancel         context.CancelFunc
	done           chan struct{}
	stopErr        error

	mu          sync.Mutex
	viewers     map[string]*viewer
	stopCapture context.CancelFunc
	captureDone chan struct{}
	encoding    *atomic.Int64
	wake        chan struct{}
	scale       float64
	encoders    sync.WaitGroup // viewers with an encoder process
	screen      *screen
	stats       statistics

	// channel carries input while the guest has a live screen. Its lock is
	// held during one injection, so closing the channel waits for it.
	channelMu sync.Mutex
	channel   adapters.LiveSession
	injected  atomic.Uint64 // number of the last input that reached the guest
	lastInput atomic.Int64  // its time, in Unix nanoseconds
	uiRest    atomic.Int64  // see uiHints.rest, kept between controllers

	// Serialize daemon transitions and guest writes independently of capture.
	writer sync.Mutex
	holder string
	timer  *time.Timer
	repro  recorder
	hints  *uiHints // while someone has control
	// status is what viewers see of holder and repro, readable without
	// waiting for an injection that holds writer.
	status atomic.Pointer[viewerStatus]
}

type viewer struct {
	ctx    context.Context
	frame  chan []byte
	state  chan struct{}
	format string // "live", "video", or the format an event stream asked for
	sent   bool   // owned by the capture loop
}

func secret() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// The registration key is separate from the viewer link. Viewers cannot
// re-register its route on the relay after a disconnect.
func shareID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return base64.RawURLEncoding.EncodeToString(sum[:18])
}

// StartShare uses ctx for startup only. The RPC can finish while the lease
// remains live until StopShare, session expiry or share expiry.
func (m *Manager) StartShare(ctx context.Context, sess protocol.SessionInfo, adapter adapters.DeviceAdapter, cfg protocol.ShareConfig, onControl ControlCallback) (*protocol.ShareLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sid := sess.Identity.SessionID
	if sid == "" || (cfg.SessionID != "" && cfg.SessionID != sid) || adapter == nil {
		return nil, errors.New("invalid share session or device")
	}
	if cfg.Mode == "" {
		cfg.Mode = protocol.ShareViewOnly
	}
	if cfg.Mode != protocol.ShareViewOnly && cfg.Mode != protocol.ShareInteractive {
		return nil, errors.New("invalid share mode")
	}
	if cfg.Mode == protocol.ShareInteractive && onControl == nil {
		return nil, errors.New("interactive share requires a control callback")
	}
	if cfg.TTL < 0 || cfg.MaxViewers < 0 {
		return nil, errors.New("invalid share limits")
	}
	if cfg.TTL == 0 {
		cfg.TTL = 2 * time.Hour
	}
	if cfg.MaxViewers == 0 {
		cfg.MaxViewers = 2
	}
	expires := time.Now().Add(cfg.TTL)
	if !sess.ExpiresAt.IsZero() && sess.ExpiresAt.Before(expires) {
		expires = sess.ExpiresAt
	}
	if !time.Now().Before(expires) {
		return nil, errors.New("session expired")
	}
	base := m.LANBaseURL
	var lan *lanServer
	if cfg.LAN != "" {
		var err error
		if base, lan, err = m.openLAN(cfg.LAN, cfg.LANPort); err != nil {
			return nil, err
		}
	} else if cfg.LANPort != 0 {
		return nil, errors.New("a LAN port requires a share to the local network")
	}
	base = strings.TrimRight(base, "/")
	if base == "" {
		base = fmt.Sprintf("http://127.0.0.1:%d", protocol.DefaultHTTPPort)
	}
	key := secret()
	lease := protocol.ShareLease{
		ShareID: shareID(key), SessionID: sid, Token: secret(), Mode: cfg.Mode,
		MaxViewers: cfg.MaxViewers, ExpiresAt: expires, ControlOwner: protocol.OwnerAgentControl,
	}
	path := "/s/" + lease.ShareID + "?t=" + lease.Token
	lease.LANURL = base + path
	if cfg.RelayURL != "" {
		lease.RelayShareURL = strings.TrimRight(cfg.RelayURL, "/") + path
	}
	fps := m.FPS
	if fps <= 0 {
		fps = 30
	}
	idle := m.IdleTimeout
	if idle <= 0 {
		idle = 2 * time.Minute
	}
	life, cancel := context.WithDeadline(context.Background(), expires)
	s := &session{
		lease: lease, lan: lan, epoch: sess.Identity.Epoch, device: adapter, control: onControl,
		interval: time.Second / time.Duration(min(fps, 60)), fixedRate: m.FPS > 0, idle: idle,
		ctx: life, cancel: cancel, done: make(chan struct{}),
		wake: make(chan struct{}, 1), viewers: make(map[string]*viewer), encoding: &m.encoding,
		screen: newScreen(),
	}
	s.status.Store(&viewerStatus{})
	m.mu.Lock()
	if m.shares == nil {
		m.shares = make(map[string]*session)
	}
	if m.shares[sid] != nil {
		m.mu.Unlock()
		cancel()
		m.closeLAN(lan)
		return nil, errors.New("session already shared")
	}
	m.shares[sid] = s
	m.mu.Unlock()

	go func() {
		<-life.Done()
		s.writer.Lock()
		s.release()
		s.writer.Unlock()
		s.mu.Lock()
		done := s.captureDone
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		s.encoders.Wait()
		m.closeLAN(lan)
		m.mu.Lock()
		delete(m.shares, sid)
		close(s.done)
		m.mu.Unlock()
	}()
	if cfg.RelayURL != "" {
		if err := s.connect(ctx, cfg.RelayURL, key); err != nil {
			cancel()
			<-s.done
			return nil, fmt.Errorf("register share: %w", err)
		}
	}
	return &lease, nil
}

func (m *Manager) StopShare(ctx context.Context, sessionID string) error {
	s := m.lookup(sessionID)
	if s == nil {
		return nil
	}
	s.cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return s.stopErr
	}
}

func (s *session) subscribe(v *viewer, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.viewers) >= s.lease.MaxViewers || s.expired() || v.ctx.Err() != nil {
		return false
	}
	// Shutdown takes mu after cancellation, so every such viewer is
	// registered before it begins waiting for the encoders to exit.
	if v.format == "video" || v.format == "live" {
		s.encoders.Add(1)
	}
	s.viewers[id] = v
	if len(s.viewers) > 1 {
		s.wakeCapture()
	} else {
		ctx, stop := context.WithCancel(s.ctx)
		s.stopCapture = stop
		previous, done := s.captureDone, make(chan struct{})
		s.captureDone = done
		go func() {
			defer close(done)
			// A quick reconnect must not race a still-returning adapter call.
			if previous != nil {
				<-previous
			}
			if ctx.Err() == nil {
				s.capture(ctx)
			}
		}()
	}
	return true
}

func (s *session) unsubscribe(id string) {
	s.mu.Lock()
	delete(s.viewers, id)
	if len(s.viewers) == 0 {
		s.stopCapture()
	}
	s.mu.Unlock()

	s.writer.Lock()
	defer s.writer.Unlock()
	if s.holder == id {
		s.release()
	}
}
