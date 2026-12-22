package share

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"net/http"
	"sync"
	"time"

	"clivm/internal/protocol"
)

// A live viewer has one WebSocket. The server sends pictures as binary
// messages and everything else as JSON text. The viewer sends JSON: input
// events, control requests and an acknowledgement for each picture drawn.
// One connection keeps input in order without waiting for a reply to each
// event, which costs a round trip per pointer move on a relay.
type viewerMessage struct {
	Type string `json:"t"` // "input", "control", "ack", "seen", "video" or "hide"
	// N numbers inputs from 1.
	N     uint64                     `json:"n,omitempty"`
	Input *protocol.RemoteInputEvent `json:"input,omitempty"`
	Owner protocol.ControlOwner      `json:"owner,omitempty"`
	Seq   uint32                     `json:"seq,omitempty"`
	// MS is the time from a press to the first picture drawn after it.
	MS float64 `json:"ms,omitempty"`
	// On asks for H.264, starting with a key picture. A viewer repeats it
	// after its decoder failed, and clears it to go back to JPEG.
	// With "hide" it says that the page is in the background.
	On bool `json:"on,omitempty"`
}

// pictureHeader precedes the image in a binary message, big endian.
type pictureHeader struct {
	Kind, Format  uint8 // Kind 1, Format from formats
	AgeMS         uint16
	Seq           uint32
	Input         uint32 // the viewer's last input that reached the guest first
	Width, Height uint16 // coordinate space of input events
	FullW, FullH  uint16 // size of the whole picture
	X, Y, W, H    uint16 // the region this image replaces
}

// An H.264 picture is an Annex B access unit and always covers the screen.
// It builds on the H.264 picture before it, whatever was sent in between.
var formats = map[string]uint8{"jpeg": 0, "png": 1, "webp": 2, "svg": 3, "h264-key": 4, "h264": 5}

func (p *picture) header() []byte {
	h := pictureHeader{Kind: 1, Format: formats[p.format], Seq: uint32(p.seq), Input: uint32(p.input),
		AgeMS: uint16(min(max(time.Since(p.captured).Milliseconds(), 0), 0xffff)),
		Width: uint16(p.width), Height: uint16(p.height), FullW: uint16(p.size.X), FullH: uint16(p.size.Y),
		X: uint16(p.rect.Min.X), Y: uint16(p.rect.Min.Y), W: uint16(p.rect.Dx()), H: uint16(p.rect.Dy())}
	b, _ := binary.Append(nil, binary.BigEndian, h)
	return b
}

// pace decides when a viewer may get another picture, and how detailed.
// Without it a slow link fills with pictures that are stale on arrival, and
// every touch then appears behind all of them.
type pace struct {
	mu       sync.Mutex
	inflight []sentPicture
	base     time.Duration // shortest round trip seen, the link without a queue
	level    int
	calm     int
	hidden   bool
	ready    chan struct{}
}

type sentPicture struct {
	seq uint32
	at  time.Time
}

func (p *pace) sent(seq uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inflight = append(p.inflight, sentPicture{seq, time.Now()})
}

// acked frees the pictures up to seq and returns the round trip.
func (p *pace) acked(seq uint32) (rtt time.Duration, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for n < len(p.inflight) && p.inflight[n].seq <= seq {
		if p.inflight[n].seq == seq {
			rtt, ok = time.Since(p.inflight[n].at), true
		}
		n++
	}
	p.inflight = p.inflight[n:]
	if ok {
		if p.base == 0 || rtt < p.base {
			p.base = rtt
		} else {
			// Follow a link that became slower for good.
			p.base += (rtt - p.base) / 64
		}
		switch queued := rtt - p.base; {
		case queued > 120*time.Millisecond:
			p.level, p.calm = min(p.level+1, len(details)-1), 0
		case queued < 40*time.Millisecond:
			if p.calm++; p.calm >= 30 && p.level > 0 {
				p.level, p.calm = p.level-1, 0
			}
		default:
			p.calm = 0
		}
	}
	p.wake()
	return rtt, ok
}

func (p *pace) wake() {
	select {
	case p.ready <- struct{}{}:
	default:
	}
}

func (p *pace) hide(on bool) {
	p.mu.Lock()
	p.hidden = on
	p.mu.Unlock()
	p.wake()
}

func (p *pace) unwatched() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hidden
}

// open reports whether another picture may go out, and the detail level. A
// long link needs several pictures under way to keep its frame rate.
func (p *pace) open(interval time.Duration) (bool, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	window := 2 + min(int(p.base/interval), 6)
	if p.level > 0 {
		window = max(1, window/2)
	}
	return len(p.inflight) < window, p.level
}

// idleRefine is how long a region stays still before it is sent again in
// full quality.
const idleRefine = 350 * time.Millisecond

// liveInterval is the picture rate for live viewers. Only pictures that differ
// are sent, and pace lowers the rate for a link or viewer that cannot follow.
const liveInterval = time.Second / 60

// nextPicture returns when another picture may go out after one at now. due is the
// value it returned last. A guest that draws at the same rate is never quite
// even, so a picture may be early by half an interval if the ones before it
// were late.
func nextPicture(due, now time.Time, interval time.Duration) time.Time {
	if early := now.Add(-interval / 2); due.Before(early) {
		due = early
	}
	return due.Add(interval)
}

// A still picture repeated as H.264 costs a few hundred bytes, unless the bit
// rate left it blurred. Then the encoder spends them on what is missing.
const (
	videoRepeats = 3
	videoRest    = 100 * time.Millisecond
)

func (s *session) live(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	sock := &socket{deadline: rc.SetWriteDeadline, flush: rc.Flush, w: w, close: func() {}}
	tunnelled := r.Method == http.MethodPost && r.ProtoMajor == 2
	var key string
	if !tunnelled {
		var err error
		if key, err = wsKey(r); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	id := secret()
	v := &viewer{format: "live", ctx: ctx, frame: make(chan []byte, 1), state: make(chan struct{}, 1)}
	if !s.subscribe(v, id) {
		http.Error(w, "viewer limit reached", http.StatusTooManyRequests)
		return
	}
	defer s.encoders.Done()
	defer s.unsubscribe(id)
	if tunnelled {
		// The relay has the browser's connection and forwards its bytes.
		defer context.AfterFunc(r.Context(), cancel)()
		sock.r = bufio.NewReader(r.Body)
		if rc.Flush() != nil {
			return
		}
	} else {
		conn, rw, err := rc.Hijack()
		if err != nil {
			http.Error(w, "upgrade unavailable", http.StatusBadRequest)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Time{})
		sock.r, sock.w, sock.deadline = rw.Reader, conn, conn.SetWriteDeadline
		sock.flush = func() error { return nil }
		sock.close = func() { conn.Close() }
		if wsReply(conn, key) != nil {
			return
		}
	}
	defer context.AfterFunc(ctx, sock.close)()

	queue := &inputQueue{ready: make(chan struct{}, 1)}
	gate := &pace{ready: make(chan struct{}, 1)}
	enc := newCoder()
	defer enc.close()
	var work sync.WaitGroup
	defer work.Wait()
	defer cancel()
	work.Add(1)
	go func() {
		defer work.Done()
		s.drain(ctx, v, id, sock, queue)
	}()
	work.Add(1)
	go func() {
		defer work.Done()
		defer cancel()
		s.pictures(ctx, v, id, sock, gate, enc)
	}()
	if tunnelled {
		// Reading an HTTP/2 body does not end with ctx, only with the
		// handler, so return without waiting for it.
		done := make(chan struct{})
		go func() { defer close(done); s.listen(sock, queue, gate, enc) }()
		select {
		case <-ctx.Done():
		case <-done:
		}
		return
	}
	s.listen(sock, queue, gate, enc)
}

// listen reads the viewer's messages until the connection ends.
func (s *session) listen(sock *socket, queue *inputQueue, gate *pace, enc *coder) {
	for {
		data, err := sock.read()
		if err != nil {
			return
		}
		var m viewerMessage
		if json.Unmarshal(data, &m) != nil {
			return
		}
		switch m.Type {
		case "ack":
			if rtt, ok := gate.acked(m.Seq); ok {
				s.stats.roundTrip.add(rtt)
			}
		case "seen":
			if m.MS > 0 && m.MS < 60000 {
				s.stats.visible.add(time.Duration(m.MS * float64(time.Millisecond)))
			}
		case "video":
			enc.key.Store(true)
			enc.video.Store(m.On)
		case "hide":
			gate.hide(m.On)
		case "input", "control":
			queue.push(m)
		default:
			return
		}
	}
}

// pictures sends state changes and the newest picture whenever the link has
// room for it.
func (s *session) pictures(ctx context.Context, v *viewer, id string, sock *socket, gate *pace, enc *coder) {
	text := func(event string, data any) bool {
		b, err := json.Marshal(map[string]any{"event": event, "data": data})
		return err == nil && sock.write(wsText, b) == nil
	}
	if !text("hello", map[string]any{"viewer": id, "mode": s.lease.Mode}) || !text("state", s.stateFor(id)) {
		return
	}
	var shown uint64
	var rough image.Rectangle // drawn below full quality
	var repeats int           // H.264 pictures still to send for a sharper result
	var roughAt, due time.Time
	send := func(pic *picture, start time.Time) bool {
		s.stats.encode.add(time.Since(start))
		gate.sent(uint32(pic.seq))
		if sock.write(wsBinary, pic.header(), pic.data) != nil {
			return false
		}
		s.stats.sent(pic)
		shown = pic.seq
		return true
	}
	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for ctx.Err() == nil {
		seq, next := s.screen.wait()
		interval := liveInterval
		if s.fixedRate {
			interval = s.interval
		}
		open, level := gate.open(interval)
		var wake <-chan time.Time
		after := func(d time.Duration) {
			timer.Reset(max(d, time.Millisecond))
			wake = timer.C
		}
		switch {
		case gate.unwatched():
			// Send nothing to a background tab. The first picture after
			// that has all that changed since.
			next = nil
		case !open:
			// An ack reopens the window. Drop a viewer that stopped
			// reading, or it keeps its place and possibly control.
			next = nil
			after(writeTimeout * 2)
		case seq != shown:
			if d := time.Until(due); d > 0 {
				next = nil
				after(d)
				break
			}
			start := time.Now()
			// Count from the start, so that coding time does not lower the rate.
			due = nextPicture(due, start, interval)
			pic, ok := enc.next(s.screen, shown, details[level])
			if !ok {
				continue
			}
			if pic == nil {
				shown = seq
				continue
			}
			if !send(pic, start) {
				return
			}
			roughAt = time.Now()
			switch pic.format {
			case "jpeg":
				rough = rough.Union(pic.rect)
			case "h264", "h264-key":
				rough, repeats = image.Rectangle{}, videoRepeats
			}
			continue
		case !rough.Empty():
			if d := idleRefine - time.Since(roughAt); d > 0 {
				after(d)
				break
			}
			start := time.Now()
			pic, pixels := s.screen.grab(shown, rough, &enc.scratch)
			if pic = still(pic, pixels, refinedQuality, false); pic != nil && !send(pic, start) {
				return
			}
			rough = image.Rectangle{}
			continue
		case repeats > 0:
			if d := videoRest - time.Since(roughAt); d > 0 {
				after(d)
				break
			}
			repeats, roughAt = repeats-1, time.Now()
			start := roughAt
			if pic := enc.again(s.screen, shown, details[level]); pic != nil && !send(pic, start) {
				return
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-next:
		case <-gate.ready:
		case <-wake:
			if !open && !gate.unwatched() {
				return
			}
		case <-v.state:
			if !text("state", s.stateFor(id)) {
				return
			}
		case <-ping.C:
			if sock.write(wsPing) != nil {
				return
			}
		}
	}
}

// inputQueue orders one viewer's requests. Pointer moves that wait behind a
// slower event collapse into the newest one.
type inputQueue struct {
	mu    sync.Mutex
	items []queuedInput
	ready chan struct{}
}

type queuedInput struct {
	viewerMessage
	at time.Time
}

const maxQueuedInputs = 256

func (q *inputQueue) push(m viewerMessage) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if n := len(q.items); n > 0 && m.Input != nil && m.Input.Kind == "pointer_move" {
		if last := &q.items[n-1]; last.Input != nil && last.Input.Kind == "pointer_move" {
			last.viewerMessage = m
			return
		}
	}
	if len(q.items) < maxQueuedInputs {
		q.items = append(q.items, queuedInput{m, time.Now()})
	}
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *inputQueue) pop() (queuedInput, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return queuedInput{}, false
	}
	m := q.items[0]
	q.items = q.items[1:]
	return m, true
}

func (q *inputQueue) clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = nil
}

// drain runs the viewer's requests in order.
func (s *session) drain(ctx context.Context, v *viewer, id string, sock *socket, queue *inputQueue) {
	for {
		m, ok := queue.pop()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-queue.ready:
			}
			continue
		}
		s.stats.queue.add(time.Since(m.at))
		var err error
		if m.Type == "control" {
			err = s.changeControl(ctx, v, id, m.Owner)
		} else if m.Input != nil {
			err = s.input(ctx, v, id, *m.Input, m.N)
		}
		if err == nil {
			continue
		}
		// What follows was aimed at a screen this input did not produce.
		queue.clear()
		var refused *refusal
		message := err.Error()
		if errors.As(err, &refused) {
			message = refused.message
		}
		b, _ := json.Marshal(map[string]any{"event": "error", "data": message})
		if sock.write(wsText, b) != nil {
			return
		}
	}
}
