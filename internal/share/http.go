package share

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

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
	if ((action == "stream" || action == "video.mp4" || action == "repro.yaml") && r.Method == http.MethodGet) ||
		((action == "control" || action == "input" || action == "repro/clear") && r.Method == http.MethodPost) {
		return id, action
	}
	return "", ""
}

func (m *Manager) serve(w http.ResponseWriter, r *http.Request) {
	id, _ := route(r)
	m.mu.Lock()
	for _, s := range m.shares {
		if s.lease.ShareID == id {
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
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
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
	case action == "video.mp4":
		s.video(w, r)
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
			s.writer.Lock()
			owner, role := protocol.OwnerAgentControl, protocol.OwnerHumanViewOnly
			if s.holder != "" {
				owner = protocol.OwnerHumanControl
			}
			if s.holder == id {
				role = protocol.OwnerHumanControl
			}
			count := len(s.repro.steps)
			s.writer.Unlock()
			msg = fmt.Appendf(nil, "event: state\ndata: {\"owner\":%q,\"role\":%q,\"steps\":%d}\n\n", owner, role, count)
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
	s.writer.Lock()
	defer s.writer.Unlock()
	s.mu.Lock()
	v := s.viewers[id]
	s.mu.Unlock()
	if s.expired() || v == nil || v.ctx.Err() != nil || r.Context().Err() != nil {
		http.Error(w, "live viewer required", http.StatusForbidden)
		return
	}
	switch {
	case action == "input":
		if s.holder != id {
			http.Error(w, "take over first", http.StatusForbidden)
			return
		}
		switch ev.Kind {
		case "pointer_down", "pointer_up", "pointer_move", "tap", "wheel", "key", "text":
		default:
			http.Error(w, "unsupported input", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		defer cancel()
		defer context.AfterFunc(v.ctx, cancel)()
		defer context.AfterFunc(r.Context(), cancel)()
		action := s.prepareInput(ctx, ev)
		if err := s.device.InjectRemoteInput(ctx, ev); err != nil {
			http.Error(w, "input failed", http.StatusBadGateway)
			return
		}
		if s.repro.record(ev, action) {
			s.notify()
		}
		s.wakeCapture()
		s.touch()
	case req.TargetOwner == protocol.OwnerHumanControl:
		if s.holder != "" && s.holder != id {
			http.Error(w, "already controlled", http.StatusConflict)
			return
		}
		if s.holder == "" {
			if err := s.control(protocol.OwnerHumanControl); err != nil {
				http.Error(w, "takeover denied", http.StatusConflict)
				return
			}
			s.holder = id
			s.notify()
		}
		s.touch()
	case req.TargetOwner == protocol.OwnerAgentControl:
		if s.holder != id {
			http.Error(w, "not controller", http.StatusForbidden)
			return
		}
		if err := s.release(); err != nil {
			http.Error(w, "release failed", http.StatusBadGateway)
			return
		}
	default:
		http.Error(w, "invalid target_owner", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Called under writer. Coalescing notifications always read the latest state.
func (s *session) notify() {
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
	s.repro.endGesture()
	if err := s.control(protocol.OwnerAgentControl); err != nil {
		// Fail closed: the daemon has not confirmed agent ownership.
		s.stopErr = err
		s.cancel()
		return err
	}
	s.notify()
	return nil
}
