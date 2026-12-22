package share

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
)

// Wake an idle screen immediately for input or a new subscription.
func (s *session) wakeCapture() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

type frameKey struct {
	sum           [sha256.Size]byte
	width, height int
	scale         float64
	format        string
}

// Cache only the current image. Frame IDs and timestamps change even when
// pixels do not. A late subscriber still gets a complete first frame.
type frameCache struct {
	key                  frameKey
	original, compressed []byte // SSE messages
	jpeg                 []byte // video input
	tried                bool
}

// liveRetry is how long to poll a guest whose live channel failed before
// trying it again.
const liveRetry = 5 * time.Second

// capture feeds s.screen while someone watches, from the guest's own live
// channel if it has one and by polling CaptureFrame otherwise.
func (s *session) capture(ctx context.Context) {
	s.encoding.Add(1)
	defer s.encoding.Add(-1)
	var cache frameCache
	for ctx.Err() == nil && !s.expired() {
		open, cancel := context.WithTimeout(ctx, liveRetry)
		live, err := adapters.OpenLive(open, s.device)
		cancel()
		if err == nil {
			s.stats.setSource("live")
			s.follow(ctx, live)
			continue
		}
		s.stats.setSource("polling")
		poll, cancel := ctx, func() {}
		if !errors.Is(err, errors.ErrUnsupported) {
			poll, cancel = context.WithTimeout(ctx, liveRetry)
		}
		s.poll(poll, &cache)
		cancel()
	}
}

// follow publishes pictures from a live channel until it fails.
func (s *session) follow(ctx context.Context, live adapters.LiveSession) {
	s.setChannel(live)
	ctx, cancel := context.WithCancel(ctx)
	whole := make(chan struct{})
	go func() {
		defer close(whole)
		s.wholePictures(ctx)
	}()
	defer func() {
		cancel()
		<-whole
		s.setChannel(nil)
		live.Close()
	}()
	for {
		f, err := live.NextFrame(ctx)
		if err != nil || ctx.Err() != nil || s.expired() {
			if ctx.Err() == nil {
				// Do not spin on a guest that drops every connection.
				select {
				case <-ctx.Done():
				case <-time.After(time.Second / 2):
				}
			}
			return
		}
		// Viewers pace themselves. Another limit here would beat against
		// theirs and lose pictures.
		s.publish(f)
	}
}

// wholePictures serves event stream and video viewers of a live channel,
// including one who joins while the screen is still.
func (s *session) wholePictures(ctx context.Context) {
	var cache frameCache
	var done uint64
	for {
		seq, next := s.screen.wait()
		if seq != done {
			cache = frameCache{}
		}
		if seq > 0 {
			s.fanOut(func() *protocol.FramePacket { return s.screen.packet(s.epoch, s.lease.SessionID) }, seq != done, &cache)
		}
		done = seq
		select {
		case <-ctx.Done():
			return
		case <-next:
		case <-s.wake:
		}
	}
}

// publish makes f the screen that viewers see.
func (s *session) publish(f *adapters.LiveFrame) {
	s.mu.Lock()
	s.scale = f.Scale
	s.mu.Unlock()
	s.screen.publish(f, s.injected.Load())
}

func (s *session) poll(ctx context.Context, cache *frameCache) {
	var repeats int
	var last *image.RGBA
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
			// Keep active captures capped even during bursts of pointer moves.
			idle := repeats >= 3 && s.interval < time.Second/4
			repeats = 0
			if !idle {
				continue
			}
		case <-timer.C:
		}
		if ctx.Err() != nil || s.expired() {
			return
		}
		start := time.Now()
		f, err := s.device.CaptureFrame(ctx, s.epoch)
		if ctx.Err() != nil {
			return
		}
		repeats++
		if err == nil && f != nil && len(f.Data) > 0 && (f.Epoch == 0 || f.Epoch == s.epoch) &&
			(f.SessionID == "" || f.SessionID == s.lease.SessionID) {
			s.stats.capture.add(time.Since(start))
			key := frameKey{sha256.Sum256(f.Data), f.Width, f.Height, f.Scale, f.Format}
			changed := key != cache.key
			if changed {
				repeats = 0
				*cache = frameCache{key: key}
				last = s.publishPacket(f, last)
			}
			s.fanOut(func() *protocol.FramePacket { return f }, changed, cache)
		}
		delay := s.interval
		if repeats >= 3 {
			delay = max(delay, time.Second/4)
		}
		timer.Reset(delay - time.Since(start))
	}
}

// publishPacket decodes a polled PNG, so that viewers get only the part that
// changed. JPEG goes to them as it is, since coding it again costs detail.
func (s *session) publishPacket(f *protocol.FramePacket, last *image.RGBA) *image.RGBA {
	out := &adapters.LiveFrame{Width: f.Width, Height: f.Height, Scale: f.Scale, Captured: f.Captured}
	if out.Captured.IsZero() {
		out.Captured = time.Now()
	}
	if f.Format == "png" && s.liveViewers() {
		if src, _, err := image.Decode(bytes.NewReader(f.Data)); err == nil {
			b := src.Bounds()
			img, ok := src.(*image.RGBA)
			if !ok || b.Min != (image.Point{}) {
				img = image.NewRGBA(image.Rectangle{Max: b.Size()})
				scaleNearest(img, src, b, b.Dx(), b.Dy())
			}
			out.Image, out.Dirty = img, adapters.ChangedArea(last, img)
			s.publish(out)
			return img
		}
	}
	out.Data, out.Format = f.Data, f.Format
	s.publish(out)
	return nil
}

func (s *session) liveViewers() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.viewers {
		if v.format == "live" {
			return true
		}
	}
	return false
}

// fanOut gives event stream and video viewers a whole picture. Live viewers
// read s.screen themselves.
func (s *session) fanOut(packet func() *protocol.FramePacket, changed bool, cache *frameCache) {
	s.mu.Lock()
	var pending []*viewer
	for _, v := range s.viewers {
		if v.format != "live" && (changed || !v.sent) {
			pending = append(pending, v)
		}
	}
	s.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	f := packet()
	if f == nil {
		return
	}
	for _, v := range pending {
		if v.ctx.Err() != nil {
			continue
		}
		msg := cache.message(f, v.format)
		// Replace stale frames so a slow reader sees the final change.
		select {
		case <-v.frame:
		default:
		}
		v.frame <- msg
		v.sent = true
	}
}

func (c *frameCache) message(f *protocol.FramePacket, format string) []byte {
	if format == "video" || format == "jpeg" || (format == "" && f.Width > 900) {
		if !c.tried {
			c.tried = true
			c.jpeg = previewJPEG(f)
		}
		if format == "video" {
			return c.jpeg
		}
		if c.jpeg != nil {
			if c.compressed == nil {
				// Keep logical input dimensions even when the bitmap is smaller.
				out := *f
				out.Format, out.Data = "jpeg", c.jpeg
				c.compressed = frameMessage(&out)
			}
			return c.compressed
		}
	}
	if c.original == nil {
		c.original = frameMessage(f)
	}
	return c.original
}

func frameMessage(f *protocol.FramePacket) []byte {
	data, err := json.Marshal(f)
	if err != nil {
		return nil
	}
	return append(append([]byte("event: frame\ndata: "), data...), '\n', '\n')
}

// scaleNearest resamples src to width×height with nearest-neighbor sampling,
// writing into dst. The typed paths avoid a method call and color boxing for
// every pixel of a high-resolution frame.
func scaleNearest(dst *image.RGBA, src image.Image, b image.Rectangle, width, height int) {
	switch s := src.(type) {
	case *image.RGBA:
		for y := 0; y < height; y++ {
			sy := b.Min.Y + y*b.Dy()/height
			srcRow := s.PixOffset(b.Min.X, sy)
			dstRow := y * dst.Stride
			for x := 0; x < width; x++ {
				so := srcRow + x*b.Dx()/width*4
				copy(dst.Pix[dstRow+x*4:dstRow+x*4+4], s.Pix[so:so+4])
			}
		}
	case *image.NRGBA:
		for y := 0; y < height; y++ {
			sy := b.Min.Y + y*b.Dy()/height
			srcRow := s.PixOffset(b.Min.X, sy)
			dstRow := y * dst.Stride
			for x := 0; x < width; x++ {
				so := srcRow + x*b.Dx()/width*4
				r, g, bl, a := s.Pix[so], s.Pix[so+1], s.Pix[so+2], s.Pix[so+3]
				d := dst.Pix[dstRow+x*4 : dstRow+x*4+4]
				if a == 0xff {
					d[0], d[1], d[2], d[3] = r, g, bl, a
					continue
				}
				// Match color.NRGBA.RGBA's premultiplication and RGBA's 8-bit
				// conversion exactly so the output matches color.RGBAModel.
				d[0] = uint8((uint32(r) * 0x101 * uint32(a) / 0xff) >> 8)
				d[1] = uint8((uint32(g) * 0x101 * uint32(a) / 0xff) >> 8)
				d[2] = uint8((uint32(bl) * 0x101 * uint32(a) / 0xff) >> 8)
				d[3] = a
			}
		}
	case *image.YCbCr:
		for y := 0; y < height; y++ {
			sy := b.Min.Y + y*b.Dy()/height
			dstRow := y * dst.Stride
			for x := 0; x < width; x++ {
				sx := b.Min.X + x*b.Dx()/width
				r, g, bl := color.YCbCrToRGB(s.Y[s.YOffset(sx, sy)], s.Cb[s.COffset(sx, sy)], s.Cr[s.COffset(sx, sy)])
				d := dst.Pix[dstRow+x*4 : dstRow+x*4+4]
				d[0], d[1], d[2], d[3] = r, g, bl, 0xff
			}
		}
	default:
		for y := 0; y < height; y++ {
			sy := b.Min.Y + y*b.Dy()/height
			for x := 0; x < width; x++ {
				dst.Set(x, y, src.At(b.Min.X+x*b.Dx()/width, sy))
			}
		}
	}
}

func previewJPEG(f *protocol.FramePacket) []byte {
	if f.Format == "jpeg" && f.Width <= 900 {
		return bytes.Clone(f.Data)
	}
	if f.Format != "png" && f.Format != "jpeg" {
		return nil
	}
	src, _, err := image.Decode(bytes.NewReader(f.Data))
	if err != nil {
		return nil
	}
	b := src.Bounds()
	if b.Dx() > 900 {
		const width = 900
		height := max(1, b.Dy()*width/b.Dx())
		dst := image.NewRGBA(image.Rect(0, 0, width, height))
		scaleNearest(dst, src, b, width, height)
		src = dst
	}
	quality := 75
	if b.Dx() > 1800 {
		quality = 70
	}
	var buf bytes.Buffer
	if jpeg.Encode(&buf, src, &jpeg.Options{Quality: quality}) != nil {
		return nil
	}
	return buf.Bytes()
}
