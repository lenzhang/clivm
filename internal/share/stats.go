package share

import (
	"slices"
	"sync"
	"time"
)

// samples keeps the newest durations of one step.
type samples struct {
	mu    sync.Mutex
	ring  [256]time.Duration
	count int
}

func (s *samples) add(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ring[s.count%len(s.ring)] = d
	s.count++
}

// Percentiles summarizes one step in milliseconds.
type Percentiles struct {
	Count int     `json:"count"`
	P50   float64 `json:"p50_ms"`
	P95   float64 `json:"p95_ms"`
}

func (s *samples) percentiles() Percentiles {
	s.mu.Lock()
	v := slices.Clone(s.ring[:min(s.count, len(s.ring))])
	out := Percentiles{Count: s.count}
	s.mu.Unlock()
	if len(v) == 0 {
		return out
	}
	slices.Sort(v)
	at := func(q float64) float64 {
		d := v[min(int(q*float64(len(v))), len(v)-1)]
		return float64(d.Microseconds()) / 1000
	}
	out.P50, out.P95 = at(.5), at(.95)
	return out
}

// Stats tells where time goes between a viewer's touch and the picture that
// shows it. It holds durations and counts only, never input or pixels.
type Stats struct {
	// Source is "live" for a persistent channel and "polling" for one
	// capture command per picture.
	Source string `json:"source"`
	// Queue is the wait behind earlier input, Inject the time to reach the
	// guest, Visible the viewer's own measurement of the whole path.
	Queue     Percentiles `json:"queue"`
	Inject    Percentiles `json:"inject"`
	Capture   Percentiles `json:"capture"`
	Encode    Percentiles `json:"encode"`
	RoundTrip Percentiles `json:"round_trip"`
	Visible   Percentiles `json:"visible"`
	Pictures  int64       `json:"pictures"`
	// Hardware counts pictures compressed by the host's media engine, and
	// Video those sent as H.264.
	Hardware int64 `json:"hardware_pictures"`
	Video    int64 `json:"video_pictures"`
	Bytes    int64 `json:"bytes"`
}

type statistics struct {
	queue, inject, capture, encode, roundTrip, visible samples

	mu                               sync.Mutex
	source                           string
	pictures, bytes, hardware, video int64
}

func (s *statistics) sent(p *picture) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pictures++
	s.bytes += int64(len(p.data))
	if p.hardware {
		s.hardware++
	}
	if p.format == "h264" || p.format == "h264-key" {
		s.video++
	}
}

func (s *statistics) setSource(source string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.source = source
}

func (s *statistics) snapshot() Stats {
	s.mu.Lock()
	out := Stats{Source: s.source, Pictures: s.pictures, Bytes: s.bytes, Hardware: s.hardware, Video: s.video}
	s.mu.Unlock()
	out.Queue, out.Inject, out.Capture = s.queue.percentiles(), s.inject.percentiles(), s.capture.percentiles()
	out.Encode, out.RoundTrip, out.Visible = s.encode.percentiles(), s.roundTrip.percentiles(), s.visible.percentiles()
	return out
}
