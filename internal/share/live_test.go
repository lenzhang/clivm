package share

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
)

// liveDevice paints the area around each press.
type liveDevice struct {
	device
	mu     sync.Mutex
	img    *image.RGBA
	dirty  image.Rectangle
	wake   chan struct{}
	closed chan struct{}
	broken error
	hold   chan struct{} // blocks Input when set
}

func newLiveDevice() *liveDevice {
	d := &liveDevice{img: image.NewRGBA(image.Rect(0, 0, 320, 640)), wake: make(chan struct{}, 1), closed: make(chan struct{}, 10)}
	d.inputs = make(chan protocol.RemoteInputEvent, 100)
	d.paint(d.img.Rect, color.White)
	return d
}

func (d *liveDevice) paint(r image.Rectangle, c color.Color) {
	d.mu.Lock()
	draw.Draw(d.img, r, image.NewUniform(c), image.Point{}, draw.Src)
	d.dirty = d.dirty.Union(r)
	d.mu.Unlock()
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *liveDevice) OpenLive(context.Context) (adapters.LiveSession, error) {
	if d.broken != nil {
		return nil, d.broken
	}
	d.mu.Lock()
	d.dirty = d.img.Rect
	d.mu.Unlock()
	select {
	case d.wake <- struct{}{}:
	default:
	}
	return (*liveSession)(d), nil
}

type liveSession liveDevice

func (l *liveSession) NextFrame(ctx context.Context) (*adapters.LiveFrame, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.wake:
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	img := image.NewRGBA(l.img.Rect)
	copy(img.Pix, l.img.Pix)
	f := &adapters.LiveFrame{Image: img, Dirty: l.dirty, Width: 640, Height: 1280, Scale: 1, Captured: time.Now()}
	l.dirty = image.Rectangle{}
	return f, nil
}

func (l *liveSession) Input(ctx context.Context, ev protocol.RemoteInputEvent) error {
	if l.hold != nil {
		<-l.hold
	}
	if ev.Kind == "text" {
		return errors.ErrUnsupported
	}
	l.inputs <- ev
	if ev.Kind == "pointer_down" {
		(*liveDevice)(l).paint(image.Rect(ev.X/2, ev.Y/2, ev.X/2+20, ev.Y/2+20), color.Black)
	}
	return nil
}

func (l *liveSession) Close() error { l.closed <- struct{}{}; return nil }

func startLive(t *testing.T, d adapters.DeviceAdapter, cfg protocol.ShareConfig) (*Manager, *protocol.ShareLease) {
	t.Helper()
	m := NewManager()
	srv := httptest.NewServer(m.Handler())
	t.Cleanup(srv.Close)
	m.LANBaseURL = srv.URL
	sess := protocol.SessionInfo{Identity: protocol.IdentityTuple{SessionID: "s1", Epoch: 7}}
	l, err := m.StartShare(t.Context(), sess, d, cfg, func(protocol.ControlOwner) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.StopShare(context.Background(), "s1") })
	return m, l
}

type wsViewer struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader
	n    uint64
}

func dialLive(t *testing.T, link string, header http.Header) (*wsViewer, *http.Response) {
	t.Helper()
	u, err := url.Parse(endpoint(link, "live"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	req := &http.Request{Method: "GET", URL: u, Host: u.Host, Header: http.Header{
		"Connection": {"keep-alive, Upgrade"}, "Upgrade": {"websocket"},
		"Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {"dGhlIHNhbXBsZSBub25jZQ=="}}}
	for k, v := range header {
		req.Header[k] = v
	}
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	res, err := http.ReadResponse(r, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode == 101 && res.Header.Get("Sec-WebSocket-Accept") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatal("wrong accept key")
	}
	return &wsViewer{t: t, conn: conn, r: r}, res
}

func (v *wsViewer) send(m map[string]any) {
	v.t.Helper()
	body, _ := json.Marshal(m)
	head := []byte{0x81}
	if len(body) < 126 {
		head = append(head, 0x80|byte(len(body)))
	} else {
		head = binary.BigEndian.AppendUint16(append(head, 0x80|126), uint16(len(body)))
	}
	mask := []byte{1, 2, 3, 4}
	for i := range body {
		body[i] ^= mask[i%4]
	}
	if _, err := v.conn.Write(append(append(head, mask...), body...)); err != nil {
		v.t.Fatal(err)
	}
}

func (v *wsViewer) input(kind string, x, y int) {
	v.t.Helper()
	v.n++
	v.send(map[string]any{"t": "input", "n": v.n, "input": map[string]any{"kind": kind, "x": x, "y": y}})
}

// next returns the next message, a text body or a picture.
func (v *wsViewer) next() (string, *pictureHeader, []byte, error) {
	v.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var h [2]byte
		if _, err := io.ReadFull(v.r, h[:]); err != nil {
			return "", nil, nil, err
		}
		size := uint64(h[1])
		switch size {
		case 126:
			var n uint16
			binary.Read(v.r, binary.BigEndian, &n)
			size = uint64(n)
		case 127:
			binary.Read(v.r, binary.BigEndian, &size)
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(v.r, body); err != nil {
			return "", nil, nil, err
		}
		switch h[0] & 15 {
		case wsText:
			return string(body), nil, nil, nil
		case wsBinary:
			var p pictureHeader
			n, err := binary.Decode(body, binary.BigEndian, &p)
			return "", &p, body[n:], err
		}
	}
}

func (v *wsViewer) text(want string) string {
	v.t.Helper()
	for {
		text, _, _, err := v.next()
		if err != nil {
			v.t.Fatalf("waiting for %s: %v", want, err)
		}
		if bytes.Contains([]byte(text), []byte(want)) {
			return text
		}
	}
}

// picture acknowledges and returns the next picture that ok accepts.
func (v *wsViewer) picture(ok func(*pictureHeader) bool) (*pictureHeader, []byte) {
	v.t.Helper()
	for {
		_, p, data, err := v.next()
		if err != nil {
			v.t.Fatal(err)
		}
		if p == nil {
			continue
		}
		v.send(map[string]any{"t": "ack", "seq": p.Seq})
		if ok(p) {
			return p, data
		}
	}
}

func TestLiveRegionAndInput(t *testing.T) {
	relay := httptest.NewServer(NewRelayServer())
	t.Cleanup(relay.Close)
	for _, via := range []string{"direct", "relay"} {
		t.Run(via, func(t *testing.T) {
			d := newLiveDevice()
			cfg := protocol.ShareConfig{Mode: protocol.ShareInteractive}
			if via == "relay" {
				cfg.RelayURL = relay.URL
			}
			m, l := startLive(t, d, cfg)
			link := l.LANURL
			if via == "relay" {
				link = l.RelayShareURL
			}
			v, res := dialLive(t, link, nil)
			if res.StatusCode != 101 {
				t.Fatal(res.Status)
			}
			v.text(`"hello"`)
			first, data := v.picture(func(*pictureHeader) bool { return true })
			if first.W != 320 || first.H != 640 || first.Width != 640 || first.Height != 1280 {
				t.Fatalf("first picture %+v", first)
			}
			if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
			v.input("pointer_down", 100, 100)
			v.text("take over first")
			v.send(map[string]any{"t": "control", "owner": "HUMAN_CONTROL"})
			v.text(`"role":"HUMAN_CONTROL"`)
			v.input("pointer_down", 200, 400)
			v.input("pointer_up", 200, 400)
			p, data := v.picture(func(p *pictureHeader) bool { return p.Input >= 2 && p.W < 320 })
			// Only the blocks around the press are sent.
			if p.X != 96 || p.Y != 192 || p.W != 32 || p.H != 32 {
				t.Fatalf("region %+v", p)
			}
			img, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if r, _, _, _ := img.At(14, 18).RGBA(); r > 0x4000 {
				t.Fatal("the press is not in the picture")
			}
			if down, up := <-d.inputs, <-d.inputs; down.Kind != "pointer_down" || up.Kind != "pointer_up" {
				t.Fatal(down, up)
			}
			// Kinds that the channel lacks go through the adapter.
			v.send(map[string]any{"t": "input", "n": 9, "input": map[string]any{"kind": "text", "text": "hi"}})
			if ev := <-d.inputs; ev.Text != "hi" {
				t.Fatal(ev)
			}
			if d.calls.Load() != 0 {
				t.Fatal("polled a device with a live screen")
			}
			res2 := request(t, link, "stats", "", "", 200)
			var stats Stats
			if json.NewDecoder(res2.Body).Decode(&stats) != nil || stats.Source != "live" || stats.Inject.Count < 3 || stats.RoundTrip.Count == 0 {
				t.Fatalf("%+v", stats)
			}
			v.conn.Close()
			select {
			case <-d.closed:
			case <-time.After(2 * time.Second):
				t.Fatal("live channel left open without viewers")
			}
			eventually(t, time.Second, func() bool { return m.ActiveEncodingCount() == 0 })
		})
	}
}

func TestLiveAuth(t *testing.T) {
	_, l := startLive(t, newLiveDevice(), protocol.ShareConfig{MaxViewers: 1})
	for name, tc := range map[string]struct {
		link   string
		header http.Header
		status int
	}{
		"token":  {l.LANURL + "x", nil, 403},
		"origin": {l.LANURL, http.Header{"Origin": {"https://evil.example"}}, 400},
		"plain":  {l.LANURL, http.Header{"Upgrade": {"other"}}, 400},
	} {
		if _, res := dialLive(t, tc.link, tc.header); res.StatusCode != tc.status {
			t.Errorf("%s: %s, want %d", name, res.Status, tc.status)
		}
	}
	u, _ := url.Parse(l.LANURL)
	a, res := dialLive(t, l.LANURL, http.Header{"Origin": {"http://" + u.Host}})
	if res.StatusCode != 101 {
		t.Fatal(res.Status)
	}
	if _, res := dialLive(t, l.LANURL, nil); res.StatusCode != 429 {
		t.Fatal(res.Status)
	}
	a.text(`"hello"`)
	a.send(map[string]any{"t": "control", "owner": "HUMAN_CONTROL"})
	a.text("view only")
}

// A viewer that stops acknowledging gets no backlog, then the newest picture.
func TestSlowViewerSkipsPictures(t *testing.T) {
	d := newLiveDevice()
	_, l := startLive(t, d, protocol.ShareConfig{})
	v, _ := dialLive(t, l.LANURL, nil)
	var last uint32
	n := 0
	for ; ; n++ {
		// No ack: only the window may arrive.
		v.conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
		d.paint(image.Rect(0, 0, 50+n, 50), color.Gray{uint8(n * 10)})
		var h [2]byte
		if _, err := io.ReadFull(v.r, h[:]); err != nil {
			break
		}
		size := int(h[1])
		if size == 126 {
			var s uint16
			binary.Read(v.r, binary.BigEndian, &s)
			size = int(s)
		}
		body := make([]byte, size)
		io.ReadFull(v.r, body)
		if h[0]&15 == wsBinary {
			last = binary.BigEndian.Uint32(body[4:])
		}
	}
	if n > 6 {
		t.Fatal("pictures kept coming without acknowledgements", n)
	}
	for i := range 10 {
		d.paint(image.Rect(100+i, 100, 120+i, 120), color.Black)
		time.Sleep(40 * time.Millisecond)
	}
	v.send(map[string]any{"t": "ack", "seq": last})
	p, _ := v.picture(func(*pictureHeader) bool { return true })
	if p.Seq < last+8 {
		t.Fatalf("got picture %d after %d, want the newest", p.Seq, last)
	}
}

func TestHiddenViewerGetsNoPictures(t *testing.T) {
	d := newLiveDevice()
	_, l := startLive(t, d, protocol.ShareConfig{})
	v, _ := dialLive(t, l.LANURL, nil)
	d.paint(image.Rect(0, 0, 50, 50), color.Black)
	first, _ := v.picture(func(*pictureHeader) bool { return true })
	v.send(map[string]any{"t": "ack", "seq": first.Seq})
	v.send(map[string]any{"t": "hide", "on": true})
	time.Sleep(600 * time.Millisecond) // past the sharper repeat of the first
	for i := range 10 {
		d.paint(image.Rect(100+i*10, 100, 110+i*10, 120), color.Gray{uint8(i * 20)})
		time.Sleep(20 * time.Millisecond)
	}
	v.send(map[string]any{"t": "hide", "on": false})
	seen := 0
	for {
		p, _ := v.picture(func(*pictureHeader) bool { return true })
		v.send(map[string]any{"t": "ack", "seq": p.Seq})
		if p.Seq >= first.Seq+10 {
			if seen > 2 { // the first one and its repeat may be under way
				t.Fatal("got", seen, "pictures while hidden")
			}
			if p.X > 100 || p.X+p.W < 200 {
				t.Fatalf("the picture lacks changes made while hidden: %+v", p)
			}
			return
		}
		seen++
	}
}

func TestBrokenLiveChannelFallsBackToPolling(t *testing.T) {
	d := newLiveDevice()
	d.broken = errors.New("refused")
	d.frame.Store(pngPacket(t, 256))
	_, l := startLive(t, d, protocol.ShareConfig{Mode: protocol.ShareInteractive})
	v, _ := dialLive(t, l.LANURL, nil)
	p, data := v.picture(func(*pictureHeader) bool { return true })
	if p.W != 256 || p.H != 128 || p.Format != 0 || len(data) == 0 || d.calls.Load() == 0 {
		t.Fatalf("%+v", p)
	}
	v.send(map[string]any{"t": "control", "owner": "HUMAN_CONTROL"})
	v.text(`"role":"HUMAN_CONTROL"`)
	v.input("tap", 3, 4)
	if ev := <-d.inputs; ev.X != 3 {
		t.Fatal(ev)
	}
}

func TestPointerMovesCollapse(t *testing.T) {
	d := newLiveDevice()
	d.hold = make(chan struct{})
	_, l := startLive(t, d, protocol.ShareConfig{Mode: protocol.ShareInteractive})
	v, _ := dialLive(t, l.LANURL, nil)
	v.picture(func(*pictureHeader) bool { return true })
	v.send(map[string]any{"t": "control", "owner": "HUMAN_CONTROL"})
	v.text(`"role":"HUMAN_CONTROL"`)
	v.input("pointer_down", 0, 0)
	for i := range 50 {
		v.input("pointer_move", i, 0)
	}
	v.input("pointer_up", 49, 0)
	time.Sleep(100 * time.Millisecond)
	close(d.hold)
	var got []string
	for {
		ev := <-d.inputs
		got = append(got, fmt.Sprint(ev.Kind, ev.X))
		if ev.Kind == "pointer_up" {
			break
		}
	}
	if len(got) > 4 || got[len(got)-2] != "pointer_move49" {
		t.Fatal(got)
	}
}

func TestNextPicture(t *testing.T) {
	const interval = time.Second / 60
	start := time.Now()
	count := func(gaps ...time.Duration) (sent int) {
		var due time.Time
		now := start
		for i := range 600 {
			now = now.Add(gaps[i%len(gaps)])
			// A picture that is early waits until it is due.
			now = later(now, due)
			due = nextPicture(due, now, interval)
			sent++
		}
		return int(float64(sent) / now.Sub(start).Seconds())
	}
	// Uneven pictures at 60 per second all pass, and faster ones do not.
	if n := count(13*time.Millisecond, 20*time.Millisecond, 17*time.Millisecond); n < 59 || n > 60 {
		t.Error("uneven guest gets", n)
	}
	if n := count(4 * time.Millisecond); n < 59 || n > 61 {
		t.Error("fast guest gets", n)
	}
	// A still screen saves up no more than half a picture.
	if due := nextPicture(start, start.Add(time.Minute), interval); due.Sub(start.Add(time.Minute)) != interval-interval/2 {
		t.Error("after a pause", due.Sub(start.Add(time.Minute)))
	}
}

func later(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}

func TestPace(t *testing.T) {
	p := &pace{ready: make(chan struct{}, 1)}
	p.sent(1)
	p.sent(2)
	if open, _ := p.open(33 * time.Millisecond); open {
		t.Fatal("more than two pictures under way on a fast link")
	}
	if _, ok := p.acked(2); !ok || len(p.inflight) != 0 {
		t.Fatal("ack must cover earlier pictures")
	}
	p.base = 200 * time.Millisecond
	for i := range 6 {
		p.sent(uint32(10 + i))
	}
	if open, level := p.open(33 * time.Millisecond); !open || level != 0 {
		t.Fatal("a long link needs more pictures under way")
	}
	p.base = time.Millisecond
	p.inflight = []sentPicture{{20, time.Now().Add(-time.Second)}}
	p.acked(20)
	if _, level := p.open(33 * time.Millisecond); level != 1 {
		t.Fatal("a queue on the link must lower the detail")
	}
}

func TestTilesAndArea(t *testing.T) {
	var m tiles
	full := image.Rect(0, 0, 100, 100)
	m.mark(image.Rectangle{}, full)
	if !m.hit(image.Rect(0, 0, 1, 1)) {
		t.Fatal("an unknown screen counts as changed")
	}
	m.clear()
	m.mark(image.Rect(40, 40, 41, 41), full)
	if m.hit(image.Rect(0, 0, 32, 32)) || !m.hit(image.Rect(33, 33, 35, 35)) || m.share() != 1.0/16 {
		t.Fatal(m)
	}
	a, b := image.NewRGBA(full), image.NewRGBA(full)
	if r := adapters.ChangedArea(a, b); !r.Empty() {
		t.Fatal(r)
	}
	b.Set(7, 9, color.White)
	b.Set(30, 11, color.White)
	if r := adapters.ChangedArea(a, b); r != image.Rect(7, 9, 31, 12) {
		t.Fatal(r)
	}
	if adapters.ChangedArea(nil, b) != full {
		t.Fatal("no earlier picture")
	}
}

// The relay's HTTP/2 stream ends when a write deadline passes, even if the
// write is long done and the screen is merely still.
func TestSocketClearsWriteDeadline(t *testing.T) {
	var last time.Time
	s := &socket{w: io.Discard, flush: func() error { return nil }, deadline: func(at time.Time) error { last = at; return nil }}
	if err := s.write(wsText, []byte("hi")); err != nil || !last.IsZero() {
		t.Fatal(last, err)
	}
}

func TestSlowTreeReadsBackOff(t *testing.T) {
	const ms = time.Millisecond
	for _, c := range []struct {
		before, cost time.Duration
		failed       bool
		want         time.Duration
	}{
		{2400 * ms, 20 * ms, false, 300 * ms},
		{300 * ms, 200 * ms, false, 1600 * ms},
		{2400 * ms, 900 * ms, false, 90 * time.Second},
		{2400 * ms, 100 * ms, true, 4800 * ms}, // a touch ended it
		{300 * ms, 4 * time.Second, true, 5 * time.Minute},
	} {
		if got := restAfter(c.before, c.cost, c.failed); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}
