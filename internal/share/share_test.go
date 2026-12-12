package share

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
)

type device struct {
	adapters.DeviceAdapter
	calls  atomic.Int64
	inputs chan protocol.RemoteInputEvent
	frame  atomic.Pointer[protocol.FramePacket]
	ui     atomic.Pointer[protocol.UISnapshot]
	reject atomic.Bool
}

func (d *device) CaptureFrame(ctx context.Context, epoch uint64) (*protocol.FramePacket, error) {
	n := d.calls.Add(1)
	f := protocol.FramePacket{Format: "svg", Data: []byte("<svg/>")}
	if next := d.frame.Load(); next != nil {
		f = *next
	}
	f.Epoch, f.FrameID = epoch, uint64(n)
	return &f, nil
}

func (d *device) InspectUI(context.Context, uint64, protocol.UIQuery) (*protocol.UISnapshot, error) {
	return d.ui.Load(), nil
}

func (d *device) InjectRemoteInput(ctx context.Context, ev protocol.RemoteInputEvent) error {
	if d.reject.Load() {
		return errors.New("rejected")
	}
	d.inputs <- ev
	return nil
}

type fixture struct {
	*Manager
	*protocol.ShareLease
	dev     *device
	changes chan protocol.ControlOwner
}

func start(t *testing.T, cfg protocol.ShareConfig, idle time.Duration) *fixture {
	t.Helper()
	m := NewManager()
	m.IdleTimeout = idle
	srv := httptest.NewServer(m.Handler())
	t.Cleanup(srv.Close)
	m.LANBaseURL = srv.URL
	d := &device{inputs: make(chan protocol.RemoteInputEvent, 10)}
	changes := make(chan protocol.ControlOwner, 20)
	sess := protocol.SessionInfo{Identity: protocol.IdentityTuple{SessionID: "s1", Epoch: 7}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // simulate returning from the daemon's share RPC
	l, err := m.StartShare(ctx, sess, d, cfg, func(owner protocol.ControlOwner) error { changes <- owner; return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.StopShare(context.Background(), "s1") })
	return &fixture{m, l, d, changes}
}

func endpoint(base, action string) string {
	if action == "" {
		return base
	}
	return strings.Replace(base, "?", "/"+action+"?", 1)
}

func request(t *testing.T, base, action, viewer, body string, status int) *http.Response {
	t.Helper()
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	req, err := http.NewRequest(method, endpoint(base, action), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(viewerHeader, viewer)
	res, err := (&http.Client{Timeout: 4 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != status {
		t.Fatalf("%s got %d, want %d", action, res.StatusCode, status)
	}
	if status != 200 {
		res.Body.Close()
	}
	return res
}

type stream struct {
	io.Closer
	*bufio.Scanner
	id string
}

func (s *stream) event(t *testing.T, name string, out any) {
	t.Helper()
	for s.Scan() {
		if s.Text() == "event: "+name && s.Scan() {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(s.Text(), "data: ")), out); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("missing %s event: %v", name, s.Err())
}

func watch(t *testing.T, base string) *stream {
	t.Helper()
	res := request(t, base, "stream", "", "", 200)
	s := &stream{res.Body, bufio.NewScanner(res.Body), ""}
	var hello struct{ Viewer string }
	s.event(t, "hello", &hello)
	if hello.Viewer == "" {
		t.Fatal("no viewer credential")
	}
	s.id = hello.Viewer
	var state struct{ Role protocol.ControlOwner }
	s.event(t, "state", &state)
	if state.Role != protocol.OwnerHumanViewOnly {
		t.Fatal(state.Role)
	}
	var f protocol.FramePacket
	s.event(t, "frame", &f)
	if f.Epoch != 7 || string(f.Data) != "<svg/>" {
		t.Fatalf("wrong guest frame: %+v", f)
	}
	return s
}

func eventually(t *testing.T, timeout time.Duration, ok func() bool) {
	t.Helper()
	end := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(end) {
			t.Fatalf("condition not met in %s", timeout)
		}
		time.Sleep(time.Millisecond)
	}
}

func (f *fixture) expect(t *testing.T, want protocol.ControlOwner) {
	t.Helper()
	select {
	case got := <-f.changes:
		if got != want {
			t.Fatalf("control %v, want %v", got, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("missing %v", want)
	}
}

const (
	take    = `{"target_owner":"HUMAN_CONTROL"}`
	release = `{"target_owner":"AGENT_CONTROL"}`
	tap     = `{"kind":"tap","x":12,"y":34}`
)

func TestRelay(t *testing.T) {
	relay := NewRelayServer()
	srv := httptest.NewServer(relay)
	t.Cleanup(srv.Close)
	f := start(t, protocol.ShareConfig{Mode: protocol.ShareInteractive, RelayURL: srv.URL}, 0)
	base := f.RelayShareURL
	if !strings.HasPrefix(base, srv.URL+"/s/") {
		t.Fatal("wrong relay URL")
	}
	request(t, base, "", "", "", 200).Body.Close()
	request(t, base+"bad", "stream", "", "", 403)
	if f.dev.calls.Load() != 0 {
		t.Fatal("relay captured while idle")
	}
	a := watch(t, base)
	b := watch(t, base)
	request(t, f.LANURL, "stream", "", "", 429)
	request(t, base, "control", a.id, take, 204)
	f.expect(t, protocol.OwnerHumanControl)
	request(t, base, "input", b.id, tap, 403)
	request(t, base, "input", a.id, tap, 204)
	if len(f.dev.inputs) != 1 {
		t.Fatal("expected one guest input")
	}
	if got := <-f.dev.inputs; got.X != 12 || got.Y != 34 {
		t.Fatal(got)
	}
	a.Close()
	f.expect(t, protocol.OwnerAgentControl)
	f.dev.frame.Store(&protocol.FramePacket{Format: "svg", Data: []byte("<svg>changed</svg>")})
	b.event(t, "frame", new(protocol.FramePacket))
	b.Close()
	eventually(t, 100*time.Millisecond, func() bool { return f.ActiveEncodingCount() == 0 })
	if err := f.StopShare(context.Background(), "s1"); err != nil {
		t.Fatal(err)
	}
	eventually(t, time.Second, func() bool {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		return len(relay.routes) == 0
	})
	request(t, base, "", "", "", 404)
}

func TestDemandAndLimit(t *testing.T) {
	f := start(t, protocol.ShareConfig{}, 0)
	if f.MaxViewers != 2 || f.Mode != protocol.ShareViewOnly {
		t.Fatal("bad defaults")
	}
	base := f.LANURL
	page := request(t, base, "", "", "", 200)
	html, err := io.ReadAll(page.Body)
	if err != nil || !strings.Contains(string(html), "new EventSource") || !strings.Contains(string(html), "Take Over") {
		t.Fatal("missing embedded UI", err)
	}
	time.Sleep(150 * time.Millisecond)
	if f.ActiveEncodingCount() != 0 || f.dev.calls.Load() != 0 {
		t.Fatal("page load started capture")
	}
	a := watch(t, base)
	b := watch(t, base)
	if a.id == b.id || f.ActiveEncodingCount() != 1 {
		t.Fatal("expected distinct viewers on a shared loop")
	}
	request(t, base, "stream", "", "", 429)
	a.Close()
	var first, second protocol.FramePacket
	f.dev.frame.Store(&protocol.FramePacket{Format: "svg", Data: []byte("<svg>one</svg>")})
	b.event(t, "frame", &first)
	f.dev.frame.Store(nil)
	b.event(t, "frame", &second)
	if first.FrameID >= second.FrameID {
		t.Fatal("no new frames")
	}
	b.Close()
	eventually(t, 100*time.Millisecond, func() bool { return f.ActiveEncodingCount() == 0 })
	n := f.dev.calls.Load()
	time.Sleep(150 * time.Millisecond)
	if f.dev.calls.Load() != n {
		t.Fatal("capture continued without viewers")
	}
	watch(t, base).Close()
	eventually(t, 100*time.Millisecond, func() bool { return f.ActiveEncodingCount() == 0 })
}

func TestViewOnlyAndAuth(t *testing.T) {
	f := start(t, protocol.ShareConfig{Mode: protocol.ShareViewOnly}, 0)
	base := f.LANURL
	v := watch(t, base)
	noToken, _, _ := strings.Cut(base, "?")
	for _, action := range []string{"", "stream", "input", "control"} {
		body := ""
		if action == "input" || action == "control" {
			body = tap
		}
		request(t, noToken+"?", action, v.id, body, 403)
		request(t, noToken+"?t="+secret(), action, v.id, body, 403)
	}
	request(t, base, "input", v.id, tap, 403)
	request(t, base, "control", v.id, take, 403)
	for _, path := range []string{"shell", "filesystem", "stream/", "../control", "v1/sessions"} {
		request(t, base, path, "", "", 404)
	}
	if len(f.changes) != 0 || len(f.dev.inputs) != 0 {
		t.Fatal("unauthorized write")
	}
}

func TestSingleWriter(t *testing.T) {
	f := start(t, protocol.ShareConfig{Mode: protocol.ShareInteractive}, 0)
	base := f.LANURL
	a, b := watch(t, base), watch(t, base)
	request(t, base, "input", a.id, tap, 403)
	request(t, base, "control", "", take, 403)
	request(t, base, "control", a.id, take, 204)
	f.expect(t, protocol.OwnerHumanControl)
	var state struct{ Role, Owner protocol.ControlOwner }
	a.event(t, "state", &state)
	if state.Role != protocol.OwnerHumanControl {
		t.Fatal(state)
	}
	b.event(t, "state", &state)
	if state.Role != protocol.OwnerHumanViewOnly || state.Owner != protocol.OwnerHumanControl {
		t.Fatal(state)
	}
	request(t, base, "control", b.id, take, 409)
	request(t, base, "control", b.id, release, 403)
	request(t, base, "input", b.id, tap, 403)
	request(t, base, "input", a.id, `{"kind":"unknown"}`, 400)
	request(t, base, "input", a.id, tap+tap, 400)
	request(t, base, "input", a.id, tap, 204)
	if len(f.dev.inputs) != 1 {
		t.Fatal("wrong number of guest inputs")
	}
	request(t, base, "control", a.id, release, 204)
	f.expect(t, protocol.OwnerAgentControl)
	request(t, base, "input", a.id, tap, 403)
	request(t, base, "control", b.id, take, 204)
	f.expect(t, protocol.OwnerHumanControl)
	b.Close()
	f.expect(t, protocol.OwnerAgentControl)
	request(t, base, "control", b.id, take, 403)
	request(t, base, "input", b.id, tap, 403)
}

func TestIdleRelease(t *testing.T) {
	f := start(t, protocol.ShareConfig{Mode: protocol.ShareInteractive}, 80*time.Millisecond)
	v := watch(t, f.LANURL)
	request(t, f.LANURL, "control", v.id, take, 204)
	f.expect(t, protocol.OwnerHumanControl)
	f.expect(t, protocol.OwnerAgentControl)
	request(t, f.LANURL, "input", v.id, tap, 403)
	if f.ActiveEncodingCount() != 1 {
		t.Fatal("inactivity terminated viewer")
	}
}

func TestTTL(t *testing.T) {
	f := start(t, protocol.ShareConfig{Mode: protocol.ShareInteractive, TTL: 350 * time.Millisecond}, 0)
	v := watch(t, f.LANURL)
	request(t, f.LANURL, "control", v.id, take, 204)
	f.expect(t, protocol.OwnerHumanControl)
	f.expect(t, protocol.OwnerAgentControl)
	if time.Now().Before(f.ExpiresAt) {
		t.Fatal("released before expiry")
	}
	eventually(t, 100*time.Millisecond, func() bool { return f.ActiveEncodingCount() == 0 })
	for v.Scan() {
	}
	if err := v.Err(); err != nil {
		t.Fatal(err)
	}
	request(t, f.LANURL, "", "", "", 404)
	request(t, f.LANURL, "stream", "", "", 404)
	request(t, f.LANURL, "input", v.id, tap, 404)
}

func TestRejectedRelayRollsBack(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	m := NewManager()
	sess := protocol.SessionInfo{Identity: protocol.IdentityTuple{SessionID: "test"}}
	ctx := context.Background()
	if _, err := m.StartShare(ctx, sess, new(device), protocol.ShareConfig{RelayURL: srv.URL}, nil); err == nil {
		t.Fatal("expected registration failure")
	}
	if _, err := m.StartShare(ctx, sess, new(device), protocol.ShareConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	defer m.StopShare(ctx, "test")
	if _, err := m.StartShare(ctx, sess, new(device), protocol.ShareConfig{}, nil); err == nil {
		t.Fatal("duplicate share")
	}
}

type slowDevice struct {
	adapters.DeviceAdapter
	calls     atomic.Int64
	cancelled chan struct{}
	resume    chan struct{}
}

func (d *slowDevice) CaptureFrame(ctx context.Context, epoch uint64) (*protocol.FramePacket, error) {
	if d.calls.Add(1) == 1 {
		<-ctx.Done()
		close(d.cancelled)
		<-d.resume
	}
	return nil, ctx.Err()
}

func TestInFlightCaptureCancellation(t *testing.T) {
	m := NewManager()
	srv := httptest.NewServer(m.Handler())
	t.Cleanup(srv.Close)
	m.LANBaseURL = srv.URL
	d := &slowDevice{cancelled: make(chan struct{}), resume: make(chan struct{})}
	ctx := context.Background()
	sess := protocol.SessionInfo{Identity: protocol.IdentityTuple{SessionID: "slow"}}
	l, err := m.StartShare(ctx, sess, d, protocol.ShareConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.StopShare(ctx, "slow") })
	t.Cleanup(func() { close(d.resume) })
	r := request(t, l.LANURL, "stream", "", "", 200)
	eventually(t, time.Second, func() bool { return d.calls.Load() == 1 })
	r.Body.Close()
	select {
	case <-d.cancelled:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("capture context still live")
	}
	second := request(t, l.LANURL, "stream", "", "", 200)
	time.Sleep(80 * time.Millisecond)
	if d.calls.Load() != 1 {
		t.Fatal("overlapping captures")
	}
	d.resume <- struct{}{}
	eventually(t, time.Second, func() bool { return d.calls.Load() > 1 })
	second.Body.Close()
	if err := m.StopShare(ctx, "slow"); err != nil || m.ActiveEncodingCount() != 0 {
		t.Fatal("stop did not drain capture", err)
	}
}

func TestControlFailure(t *testing.T) {
	m := NewManager()
	srv := httptest.NewServer(m.Handler())
	t.Cleanup(srv.Close)
	m.LANBaseURL = srv.URL
	d := &device{inputs: make(chan protocol.RemoteInputEvent, 2)}
	ctx := context.Background()
	sess := protocol.SessionInfo{Identity: protocol.IdentityTuple{SessionID: "failure", Epoch: 7}}
	var attempts atomic.Int64
	l, err := m.StartShare(ctx, sess, d, protocol.ShareConfig{Mode: protocol.ShareInteractive}, func(owner protocol.ControlOwner) error {
		if attempts.Add(1) == 2 && owner == protocol.OwnerHumanControl {
			return nil
		}
		return errors.New("daemon refused")
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.StopShare(ctx, "failure") })
	a := watch(t, l.LANURL)
	request(t, l.LANURL, "control", a.id, take, 409)
	request(t, l.LANURL, "input", a.id, tap, 403)
	request(t, l.LANURL, "control", a.id, take, 204)
	request(t, l.LANURL, "control", a.id, release, 502)
	request(t, l.LANURL, "input", a.id, tap, 404)
	if len(d.inputs) != 0 {
		t.Fatal("unexpected input")
	}
}

func TestRelayReconnect(t *testing.T) {
	relay := NewRelayServer()
	srv := httptest.NewUnstartedServer(relay)
	conns := make(chan net.Conn, 4)
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			conns <- c
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	f := start(t, protocol.ShareConfig{Mode: protocol.ShareInteractive, RelayURL: srv.URL}, 0)
	a := watch(t, f.RelayShareURL)
	request(t, f.RelayShareURL, "control", a.id, take, 204)
	f.expect(t, protocol.OwnerHumanControl)
	select {
	case c := <-conns:
		c.Close()
	case <-time.After(time.Second):
		t.Fatal("no outbound connection")
	}
	f.expect(t, protocol.OwnerAgentControl)
	eventually(t, 100*time.Millisecond, func() bool { return f.ActiveEncodingCount() == 0 })
	select {
	case <-conns:
	case <-time.After(4 * time.Second):
		t.Fatal("no reconnect")
	}
	b := watch(t, f.RelayShareURL)
	request(t, f.RelayShareURL, "control", a.id, take, 403)
	request(t, f.RelayShareURL, "control", b.id, take, 204)
	f.expect(t, protocol.OwnerHumanControl)
}
