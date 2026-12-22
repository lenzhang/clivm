package share

import (
	"bytes"
	"image"
	"image/draw"
	"image/jpeg"
	"sync"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
)

// screen holds the guest's current picture. The capture loop writes it and
// each viewer reads whatever changed since the picture it last sent. Nothing
// is queued: a slow viewer skips pictures instead of falling behind.
type screen struct {
	mu   sync.Mutex
	img  *image.RGBA // current pixels, nil if data cannot be decoded
	data []byte      // the picture as captured, for sources that encode it
	// format of data. A guest that sends JPEG is passed on as it is.
	format        string
	width, height int // coordinate space of input events
	scale         float64
	captured      time.Time
	seq           uint64 // number of the current picture, 0 before the first
	input         uint64 // last input that reached the guest before it
	log           [32]change
	stale         tiles // what changed since the UI tree was last read
	lastBig       time.Time
	// next is closed when a new picture arrives.
	next chan struct{}
}

type change struct {
	seq  uint64
	rect image.Rectangle
}

func newScreen() *screen { return &screen{next: make(chan struct{})} }

// publish makes f the current picture. It copies what it keeps.
func (c *screen) publish(f *adapters.LiveFrame, input uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	dirty := f.Dirty
	c.data, c.format = nil, ""
	if f.Image != nil {
		b := f.Image.Bounds()
		if c.img == nil || c.img.Bounds() != b {
			c.img, dirty = image.NewRGBA(b), b
		}
		draw.Draw(c.img, dirty, f.Image, dirty.Min, draw.Src)
	} else {
		c.img = nil
		c.data, c.format = bytes.Clone(f.Data), f.Format
		dirty = image.Rect(0, 0, f.Width, f.Height)
	}
	c.width, c.height, c.scale, c.captured, c.input = f.Width, f.Height, f.Scale, f.Captured, input
	c.seq++
	c.log[c.seq%uint64(len(c.log))] = change{c.seq, dirty}
	if c.img != nil {
		b := c.img.Bounds()
		c.stale.mark(dirty, b)
		// A blinking cursor or a clock does not make the screen busy.
		if dirty.Dx()*dirty.Dy()*50 > b.Dx()*b.Dy() {
			c.lastBig = time.Now()
		}
	} else {
		c.stale.mark(dirty, dirty)
		c.lastBig = time.Now()
	}
	close(c.next)
	c.next = make(chan struct{})
}

// wait returns the current picture number and a channel for the next one.
func (c *screen) wait() (uint64, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seq, c.next
}

// since returns the area that changed after picture seq. Called with c.mu
// held and c.img set.
func (c *screen) since(seq uint64) image.Rectangle {
	if seq == 0 || c.seq-seq >= uint64(len(c.log)) {
		return c.img.Bounds()
	}
	var r image.Rectangle
	for n := seq + 1; n <= c.seq; n++ {
		r = r.Union(c.log[n%uint64(len(c.log))].rect)
	}
	return r.Intersect(c.img.Bounds())
}

// picture is one encoded region for one viewer.
type picture struct {
	seq, input    uint64
	width, height int             // coordinate space of input events
	size          image.Point     // full picture size
	rect          image.Rectangle // region that data replaces
	format        string
	data          []byte
	captured      time.Time
	hardware      bool // compressed by the media engine
}

// changed returns the area that differs from picture seq, and the bounds.
// Both are empty for pictures that cannot be decoded.
func (c *screen) changed(seq uint64) (area, bounds image.Rectangle) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.img == nil {
		return
	}
	bounds = c.img.Bounds()
	if c.seq != seq {
		area = c.since(seq)
	}
	return
}

// grab copies the region that differs from picture seq, and also covers
// extra. It returns nil when nothing changed. A picture that the guest
// encoded comes with its data and no pixels. The pixels stay valid until the
// next call with the same scratch memory.
func (c *screen) grab(seq uint64, extra image.Rectangle, scratch *[]byte) (*picture, *image.RGBA) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seq == 0 || c.seq == seq && extra.Empty() {
		return nil, nil
	}
	p := &picture{seq: c.seq, input: c.input, width: c.width, height: c.height, captured: c.captured}
	if c.img == nil {
		p.size = image.Pt(c.width, c.height)
		p.rect = image.Rectangle{Max: p.size}
		p.format, p.data = c.format, c.data
		return p, nil
	}
	b := c.img.Bounds()
	p.size = b.Size()
	// Whole 16-pixel blocks keep JPEG from bleeding colour into the edges
	// of neighbouring content that is not redrawn.
	r := extra
	if c.seq != seq {
		r = r.Union(c.since(seq))
	}
	p.rect = image.Rect(r.Min.X&^15, r.Min.Y&^15, (r.Max.X+15)&^15, (r.Max.Y+15)&^15).Intersect(b)
	w, h := p.rect.Dx(), p.rect.Dy()
	if cap(*scratch) < w*h*4 {
		*scratch = make([]byte, w*h*4)
	}
	pixels := &image.RGBA{Pix: (*scratch)[:w*h*4], Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
	draw.Draw(pixels, pixels.Rect, c.img, p.rect.Min, draw.Src)
	return p, pixels
}

// halve averages each 2×2 block, which keeps small text readable.
func halve(src *image.RGBA, r image.Rectangle) *image.RGBA {
	w, h := r.Dx()/2, r.Dy()/2
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		a := src.Pix[src.PixOffset(r.Min.X, r.Min.Y+2*y):][:w*8]
		b := src.Pix[src.PixOffset(r.Min.X, r.Min.Y+2*y+1):][:w*8]
		d := dst.Pix[y*dst.Stride:][:w*4]
		for x := range w {
			for i := range 4 {
				o := x*8 + i
				d[x*4+i] = uint8((uint(a[o]) + uint(a[o+4]) + uint(b[o]) + uint(b[o+4]) + 2) / 4)
			}
		}
	}
	return dst
}

// packet returns the whole picture for the event stream and video, which
// predate regions.
func (c *screen) packet(epoch uint64, sessionID string) *protocol.FramePacket {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := &protocol.FramePacket{SessionID: sessionID, Epoch: epoch, FrameID: c.seq, Width: c.width, Height: c.height,
		Scale: c.scale, Captured: c.captured, Format: c.format, Data: c.data}
	if c.img != nil {
		var buf bytes.Buffer
		if jpeg.Encode(&buf, c.img, &jpeg.Options{Quality: 75}) != nil {
			return nil
		}
		f.Format, f.Data = "jpeg", buf.Bytes()
	}
	return f
}

// quiet reports how long the screen has shown no large change.
func (c *screen) quiet() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seq == 0 {
		return 0
	}
	return time.Since(c.lastBig)
}

// tiles is a coarse map of the screen that remembers where it changed.
type tiles struct {
	cols, rows int
	set        []bool
	all        bool
}

const tileSize = 32

func (t *tiles) mark(r, bounds image.Rectangle) {
	cols, rows := (bounds.Dx()+tileSize-1)/tileSize, (bounds.Dy()+tileSize-1)/tileSize
	if cols != t.cols || rows != t.rows {
		*t = tiles{cols: cols, rows: rows, set: make([]bool, cols*rows), all: true}
	}
	t.each(r, func(i int) bool { t.set[i] = true; return false })
}

// hit reports whether any part of r changed.
func (t *tiles) hit(r image.Rectangle) bool {
	return t.all || t.each(r, func(i int) bool { return t.set[i] })
}

// share returns the part of the screen that changed, from 0 to 1.
func (t *tiles) share() float64 {
	if t.all || len(t.set) == 0 {
		return 1
	}
	n := 0
	for _, set := range t.set {
		if set {
			n++
		}
	}
	return float64(n) / float64(len(t.set))
}

func (t *tiles) clear() {
	clear(t.set)
	t.all = false
}

func (t *tiles) each(r image.Rectangle, fn func(int) bool) bool {
	r = r.Intersect(image.Rect(0, 0, t.cols*tileSize, t.rows*tileSize))
	if r.Empty() {
		return false
	}
	for y := r.Min.Y / tileSize; y <= (r.Max.Y-1)/tileSize; y++ {
		for x := r.Min.X / tileSize; x <= (r.Max.X-1)/tileSize; x++ {
			if fn(y*t.cols + x) {
				return true
			}
		}
	}
	return false
}
