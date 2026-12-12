package share

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"image"
	"image/jpeg"
	_ "image/png"
	"time"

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

func (s *session) capture(ctx context.Context) {
	s.encoding.Add(1)
	defer s.encoding.Add(-1)
	var cache frameCache
	var repeats int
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
			key := frameKey{sha256.Sum256(f.Data), f.Width, f.Height, f.Scale, f.Format}
			changed := key != cache.key
			if changed {
				repeats = 0
				cache = frameCache{key: key}
			}
			s.mu.Lock()
			s.scale = f.Scale
			var pending []*viewer
			for _, v := range s.viewers {
				if changed || !v.sent {
					pending = append(pending, v)
				}
			}
			s.mu.Unlock()
			for _, v := range pending {
				if ctx.Err() != nil || v.ctx.Err() != nil {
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
		delay := s.interval
		if repeats >= 3 {
			delay = max(delay, time.Second/4)
		}
		timer.Reset(delay - time.Since(start))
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
		// PNG/JPEG decoders provide RGBA64At. Avoid boxing a color for
		// every pixel of every high-resolution frame.
		pixels, ok := src.(image.RGBA64Image)
		if !ok {
			return nil
		}
		for y := 0; y < height; y++ {
			sy := b.Min.Y + y*b.Dy()/height
			for x := 0; x < width; x++ {
				dst.SetRGBA64(x, y, pixels.RGBA64At(b.Min.X+x*b.Dx()/width, sy))
			}
		}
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
