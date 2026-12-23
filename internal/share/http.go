package share

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
)

//go:embed preview.html
var preview []byte

const viewerHeader = "X-Clivm-Viewer"

func route(r *http.Request) (id, action string) {
	path, ok := strings.CutPrefix(r.URL.Path, "/s/")
	if !ok || r.URL.RawPath != "" {
		return "", ""
	}
	id, action, sub := strings.Cut(path, "/")
	if !sub && r.Method == http.MethodGet {
		return id, ""
	}
	// A relay turns the viewer's WebSocket into an HTTP/2 POST.
	if action == "live" && (r.Method == http.MethodGet || r.Method == http.MethodPost && r.ProtoMajor == 2 && r.TLS == nil) {
		return id, action
	}
	if ((action == "stream" || action == "stats" || action == "video.mp4" || action == "repro.yaml") && r.Method == http.MethodGet) ||
		((action == "control" || action == "input" || action == "repro/clear") && r.Method == http.MethodPost) {
		return id, action
	}
	return "", ""
}

func (m *Manager) serve(w http.ResponseWriter, r *http.Request) { m.route(w, r, nil) }

// route finds the share of the request. A server for the local network has
// only the shares that were opened to it.
func (m *Manager) route(w http.ResponseWriter, r *http.Request, lan *lanServer) {
	id, _ := route(r)
	m.mu.Lock()
	for _, s := range m.shares {
		if s.lease.ShareID == id && (lan == nil || s.lan == lan) {
			m.mu.Unlock()
			s.ServeHTTP(w, r)
			return
		}
	}
	m.mu.Unlock()
	http.NotFound(w, r)
}

func (s *session) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id, action := route(r)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	switch {
	case id != s.lease.ShareID || s.expired():
		http.NotFound(w, r)
	case subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("t")), []byte(s.lease.Token)) != 1:
		http.Error(w, "invalid share token", http.StatusForbidden)
	case action == "":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(preview)
	case action == "stream":
		s.stream(w, r)
	case action == "live":
		s.live(w, r)
	case action == "video.mp4":
		s.video(w, r)
	case action == "stats":
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.stats.snapshot())
	case s.lease.Mode != protocol.ShareInteractive:
		http.Error(w, "view only", http.StatusForbidden)
	case action == "repro.yaml":
		data, err := exportYAML(s.recordedSteps())
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("Content-Disposition", `attachment; filename="bug-repro.yaml"`)
		w.Write(data)
	case action == "repro/clear":
		s.clearRecording()
		w.WriteHeader(http.StatusNoContent)
	default:
		s.post(w, r, action)
	}
}

func (s *session) expired() bool {
	return s.ctx.Err() != nil || !time.Now().Before(s.lease.ExpiresAt)
}

// The stream issues a fresh, unguessable capability for this connection only.
// It never goes in a URL or another viewer's state update.
func (s *session) stream(w http.ResponseWriter, r *http.Request) {
	id := secret()
	format := r.URL.Query().Get("format")
	if format != "png" && format != "jpeg" {
		format = ""
	}
	v := &viewer{format: format, ctx: r.Context(), frame: make(chan []byte, 1), state: make(chan struct{}, 1)}
	if !s.subscribe(v, id) {
		http.Error(w, "viewer limit reached", http.StatusTooManyRequests)
		return
	}
	defer s.unsubscribe(id)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	send := func(data []byte) bool {
		rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, err := w.Write(data)
		ok := err == nil && rc.Flush() == nil
		rc.SetWriteDeadline(time.Time{})
		return ok
	}
	if !send(fmt.Appendf(nil, "event: hello\ndata: {\"viewer\":%q,\"mode\":%q}\n\n", id, s.lease.Mode)) {
		return
	}
	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
	var msg []byte
	for !s.expired() && r.Context().Err() == nil {
		if msg == nil {
			state := s.stateFor(id)
			msg = fmt.Appendf(nil, "event: state\ndata: {\"owner\":%q,\"role\":%q,\"steps\":%d}\n\n", state.Owner, state.Role, state.Steps)
		}
		if !send(msg) {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case <-ping.C:
			msg = []byte(": keepalive\n\n")
		case <-v.state:
			msg = nil
		case msg = <-v.frame:
		}
	}
}

func (s *session) post(w http.ResponseWriter, r *http.Request, action string) {
	var ev protocol.RemoteInputEvent
	var req protocol.ControlRequest
	var body any = &req
	if action == "input" {
		body = &ev
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(body) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid message", http.StatusBadRequest)
		return
	}
	id := r.Header.Get(viewerHeader)
	s.mu.Lock()
	v := s.viewers[id]
	s.mu.Unlock()
	var err error
	if action == "input" {
		err = s.input(r.Context(), v, id, ev, 0)
	} else {
		err = s.changeControl(r.Context(), v, id, req.TargetOwner)
	}
	var refused *refusal
	switch {
	case errors.As(err, &refused):
		http.Error(w, refused.message, refused.status)
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadGateway)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// refusal is an HTTP status with a message that is safe to show a viewer.
type refusal struct {
	status  int
	message string
}

func (r *refusal) Error() string { return r.message }

var errNoViewer = &refusal{http.StatusForbidden, "live viewer required"}

// input injects one event for viewer id. n is the viewer's own number for it,
// or 0 from a viewer that uses the event stream.
func (s *session) input(ctx context.Context, v *viewer, id string, ev protocol.RemoteInputEvent, n uint64) error {
	s.writer.Lock()
	defer s.writer.Unlock()
	if s.expired() || v == nil || v.ctx.Err() != nil || ctx.Err() != nil {
		return errNoViewer
	}
	if s.holder != id {
		return &refusal{http.StatusForbidden, "take over first"}
	}
	switch ev.Kind {
	case "pointer_down", "pointer_up", "pointer_move", "tap", "wheel", "key", "text":
	default:
		return &refusal{http.StatusBadRequest, "unsupported input"}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	defer context.AfterFunc(v.ctx, cancel)()
	defer context.AfterFunc(s.ctx, cancel)()
	// An event stream viewer already waits for each reply, so it can wait
	// for the UI tree too. Live input never does.
	step := s.prepareInput(ctx, ev, n == 0)
	if ev.Kind != "pointer_move" {
		s.hints.interrupt()
	}
	start := time.Now()
	if err := s.inject(ctx, ev); err != nil {
		return &refusal{http.StatusBadGateway, "input failed"}
	}
	s.stats.inject.add(time.Since(start))
	s.lastInput.Store(time.Now().UnixNano())
	if n > 0 {
		s.injected.Store(n)
	}
	if s.repro.record(ev, step) {
		s.notify()
	}
	s.wakeCapture()
	s.touch()
	return nil
}

func (s *session) setChannel(live adapters.LiveSession) {
	s.channelMu.Lock()
	defer s.channelMu.Unlock()
	s.channel = live
}

// inject prefers the live channel, which takes real presses and moves.
func (s *session) inject(ctx context.Context, ev protocol.RemoteInputEvent) error {
	s.channelMu.Lock()
	if s.channel != nil {
		err := s.channel.Input(ctx, ev)
		if !errors.Is(err, errors.ErrUnsupported) {
			s.channelMu.Unlock()
			return err
		}
	}
	s.channelMu.Unlock()
	return s.device.InjectRemoteInput(ctx, ev)
}

func (s *session) changeControl(ctx context.Context, v *viewer, id string, owner protocol.ControlOwner) error {
	s.writer.Lock()
	defer s.writer.Unlock()
	if s.expired() || v == nil || v.ctx.Err() != nil || ctx.Err() != nil {
		return errNoViewer
	}
	if s.lease.Mode != protocol.ShareInteractive {
		return &refusal{http.StatusForbidden, "view only"}
	}
	switch owner {
	case protocol.OwnerHumanControl:
		if s.holder != "" && s.holder != id {
			return &refusal{http.StatusConflict, "already controlled"}
		}
		if s.holder == "" {
			if err := s.control(protocol.OwnerHumanControl); err != nil {
				return &refusal{http.StatusConflict, "takeover denied"}
			}
			s.holder = id
			s.injected.Store(0)
			// People touch the screen right after taking control. Count that
			// moment as a touch, so the first read waits like any other.
			s.lastInput.Store(time.Now().UnixNano())
			s.hints = s.readUI()
			s.notify()
		}
		s.touch()
	case protocol.OwnerAgentControl:
		if s.holder != id {
			return &refusal{http.StatusForbidden, "not controller"}
		}
		if err := s.release(); err != nil {
			return &refusal{http.StatusBadGateway, "release failed"}
		}
	default:
		return &refusal{http.StatusBadRequest, "invalid target_owner"}
	}
	return nil
}

type viewerStatus struct {
	holder string
	steps  int
}

type viewerState struct {
	Owner protocol.ControlOwner `json:"owner"`
	Role  protocol.ControlOwner `json:"role"`
	Steps int                   `json:"steps"`
}

func (s *session) stateFor(id string) viewerState {
	status := s.status.Load()
	out := viewerState{Owner: protocol.OwnerAgentControl, Role: protocol.OwnerHumanViewOnly, Steps: status.steps}
	if status.holder != "" {
		out.Owner = protocol.OwnerHumanControl
	}
	if status.holder == id {
		out.Role = protocol.OwnerHumanControl
	}
	return out
}

// Called under writer. Coalescing notifications always read the latest state.
func (s *session) notify() {
	s.status.Store(&viewerStatus{s.holder, len(s.repro.steps)})
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.viewers {
		select {
		case v.state <- struct{}{}:
		default:
		}
	}
}

func (s *session) touch() {
	if s.timer != nil {
		s.timer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(s.idle, func() {
		s.writer.Lock()
		defer s.writer.Unlock()
		if s.timer == timer {
			s.release()
		}
	})
	s.timer = timer
}

func (s *session) release() error {
	if s.holder == "" {
		return nil
	}
	s.timer.Stop()
	s.timer = nil
	s.holder = ""
	s.status.Store(&viewerStatus{"", len(s.repro.steps)})
	s.repro.endGesture()
	// Reading the UI would hold up the handover to the agent.
	s.hints.stop()
	s.hints = nil
	if err := s.control(protocol.OwnerAgentControl); err != nil {
		// Fail closed: the daemon has not confirmed agent ownership.
		s.stopErr = err
		s.cancel()
		return err
	}
	s.notify()
	return nil
}
