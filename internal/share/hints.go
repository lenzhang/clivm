package share

import (
	"context"
	"image"
	"sync"
	"time"

	p "clivm/internal/protocol"
)

// uiHints keeps a recent UI tree while a person has control, so the recorded
// steps can name controls instead of coordinates. It reads the tree between
// touches, once the screen has settled.
type uiHints struct {
	cancel context.CancelFunc
	screen *screen

	mu    sync.Mutex
	ui    *p.UISnapshot
	scale float64
	at    time.Time
	// rest is how long the screen must be still before the next read. Some
	// guests build the tree on the app's main thread, so a slow read delays
	// a touch that lands during it. The slower it is, the rarer it gets, and
	// a really slow guest records coordinates instead. The first read waits
	// too, as its cost is unknown and people touch the screen right after
	// taking control.
	rest  time.Duration
	abort context.CancelFunc // ends the read under way
}

const (
	hintSettle  = 300 * time.Millisecond
	hintTimeout = 4 * time.Second
	hintMaxAge  = 10 * time.Second
	hintRest    = 8 // times the duration of the last read
	hintSlow    = 300 * time.Millisecond
)

// restAfter returns how long the screen must be still after a read that took
// cost. A failed read may have been cut short by a touch, so its cost says
// little: back off from the rest before it.
func restAfter(before, cost time.Duration, failed bool) time.Duration {
	rest := max(hintSettle, hintRest*cost)
	if cost > hintSlow {
		rest = 100 * cost
	}
	if failed {
		rest = max(rest, 2*before, hintRest*hintSettle)
	}
	return min(rest, 5*time.Minute)
}

func (s *session) readUI() *uiHints {
	ctx, cancel := context.WithCancel(s.ctx)
	h := &uiHints{cancel: cancel, screen: s.screen, rest: hintRest * hintSettle}
	if known := time.Duration(s.uiRest.Load()); known > 0 {
		h.rest = known
	}
	go func() {
		defer cancel()
		tick := time.NewTicker(hintSettle / 3)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if min(s.screen.quiet(), time.Since(time.Unix(0, s.lastInput.Load()))) < h.rest || !h.begin() {
				continue
			}
			start := time.Now()
			step, done := context.WithTimeout(ctx, hintTimeout)
			h.mu.Lock()
			h.abort = done
			h.mu.Unlock()
			ui, err := s.device.InspectUI(step, s.epoch, hintQuery)
			done()
			failed := err != nil || ui == nil || ui.Epoch != 0 && ui.Epoch != s.epoch
			if failed {
				ui = nil
			}
			h.rest = restAfter(h.rest, time.Since(start), failed)
			s.uiRest.Store(int64(h.rest))
			s.mu.Lock()
			scale := max(s.scale, 1)
			s.mu.Unlock()
			h.mu.Lock()
			h.ui, h.scale, h.at = ui, scale, time.Now()
			h.mu.Unlock()
		}
	}()
	return h
}

// begin starts over with the change map, unless the tree is still current.
func (h *uiHints) begin() bool {
	h.mu.Lock()
	missing, age := h.ui == nil, time.Since(h.at)
	h.mu.Unlock()
	h.screen.mu.Lock()
	defer h.screen.mu.Unlock()
	// A blinking cursor spoils only its own area, which current checks.
	if share := h.screen.stale.share(); !missing && (share == 0 || share < 0.02 && age < hintMaxAge) {
		return false
	}
	h.screen.stale.clear()
	// Until the new tree arrives the old one no longer has a change map.
	h.mu.Lock()
	h.ui = nil
	h.mu.Unlock()
	return true
}

// current returns the last tree and a check that an area looks the same as
// when the tree was read.
func (h *uiHints) current() (*p.UISnapshot, func(p.Rect) bool) {
	if h == nil {
		return nil, nil
	}
	h.mu.Lock()
	ui, scale := h.ui, h.scale
	h.mu.Unlock()
	return ui, func(b p.Rect) bool {
		px := func(n int) int { return int(float64(n) * scale) }
		h.screen.mu.Lock()
		defer h.screen.mu.Unlock()
		// Input may use a larger space than the picture.
		if h.screen.img != nil && h.screen.width > 0 {
			full := px
			px = func(n int) int { return full(n) * h.screen.img.Rect.Dx() / h.screen.width }
		}
		return !h.screen.stale.hit(image.Rect(px(b.X), px(b.Y), px(b.X+b.W), px(b.Y+b.H)))
	}
}

// interrupt gives way to a touch.
func (h *uiHints) interrupt() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.abort != nil {
		h.abort()
	}
}

func (h *uiHints) stop() {
	if h != nil {
		h.cancel()
	}
}
