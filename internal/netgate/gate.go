// Package netgate provides a loopback test proxy and reverse gateway. HTTP
// and reverse-gateway HTTPS requests support full rules and cassettes.
// Forward-proxy HTTPS uses opaque CONNECT tunnels without TLS interception.
package netgate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

type MockRule struct {
	ID            string            `json:"id"`
	Method        string            `json:"method,omitempty"`
	HostPattern   string            `json:"host_pattern,omitempty"` // shell glob against host or hostname
	PathPrefix    string            `json:"path_prefix,omitempty"`
	PathExact     string            `json:"path_exact,omitempty"`
	Status        int               `json:"status"`
	Headers       map[string]string `json:"headers,omitempty"`
	Body          string            `json:"body,omitempty"`
	DelayMS       int               `json:"delay_ms,omitempty"`
	RemainingHits int               `json:"remaining_hits"`
}

type ThrottleProfile struct {
	Name          string  `json:"name"`
	LatencyMS     int     `json:"latency_ms"`
	JitterMS      int     `json:"jitter_ms"`
	BandwidthKBps int     `json:"bandwidth_kbps"`
	ErrorRate     float64 `json:"error_rate"`
}

type TraceEntry struct {
	Seq        uint64    `json:"seq"`
	Timestamp  time.Time `json:"timestamp"`
	Method     string    `json:"method"`
	URL        string    `json:"url"`
	Status     int       `json:"status"`
	DurationMS int64     `json:"duration_ms"`
	Mocked     bool      `json:"mocked"`
	RuleID     string    `json:"rule_id,omitempty"`
	Error      string    `json:"error,omitempty"`
}

type Gate struct {
	server    *http.Server
	address   string
	upstream  *url.URL
	transport *http.Transport
	mu        sync.Mutex
	rules     []MockRule
	nextRule  uint64
	profile   ThrottleProfile
	rng       *rand.Rand
	seq       uint64
	traces    [1024]TraceEntry
	record    *recording
	replay    *playback
	tunnels   map[net.Conn]struct{}
	closed    bool
}

// NewGate starts a forward proxy. Supply an http(s) origin to also route
// origin-form requests to a fixed upstream, or "" for proxy and mock use.
func NewGate(upstream string) (*Gate, error) {
	g := &Gate{rng: rand.New(rand.NewSource(1)), tunnels: make(map[net.Conn]struct{})}
	if upstream != "" {
		u, err := url.Parse(upstream)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, errors.New("expected an HTTP or HTTPS upstream origin")
		}
		g.upstream = u
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	g.address = l.Addr().String()
	g.transport = &http.Transport{
		DialContext:        (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		DisableCompression: true, IdleConnTimeout: 30 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second,
	}
	g.server = &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	go g.server.Serve(l)
	return g, nil
}

func (g *Gate) URL() string { return "http://" + g.address }

func (g *Gate) Close() error {
	g.mu.Lock()
	g.closed = true
	g.closeTunnels()
	g.mu.Unlock()
	defer g.transport.CloseIdleConnections()
	return g.server.Close()
}

func (g *Gate) closeTunnels() {
	for c := range g.tunnels {
		c.Close()
	}
}

// AddMock appends a rule. Earlier matches take precedence. Hit consumption
// and removal of exhausted rules take place under the same lock.
func (g *Gate) AddMock(rule MockRule) (string, error) {
	if rule.Status == 0 {
		rule.Status = 200
	}
	if rule.Status < 200 || rule.Status > 599 || rule.DelayMS < 0 || rule.RemainingHits < 0 {
		return "", errors.New("invalid mock status, delay or hit count")
	}
	if _, err := path.Match(rule.HostPattern, ""); err != nil {
		return "", err
	}
	rule.Headers = maps.Clone(rule.Headers)
	rule.Method = strings.ToUpper(rule.Method)
	rule.HostPattern = strings.ToLower(rule.HostPattern)
	g.mu.Lock()
	defer g.mu.Unlock()
	if rule.ID == "" {
		g.nextRule++
		rule.ID = fmt.Sprintf("mock-%d", g.nextRule)
	}
	for _, r := range g.rules {
		if r.ID == rule.ID {
			return "", errors.New("duplicate mock id")
		}
	}
	g.rules = append(g.rules, rule)
	return rule.ID, nil
}

func (g *Gate) ClearMocks() { g.mu.Lock(); g.rules = nil; g.mu.Unlock() }

func (g *Gate) ListMocks() []MockRule {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]MockRule, len(g.rules))
	for i, r := range g.rules {
		out[i] = r
		out[i].Headers = maps.Clone(r.Headers)
	}
	return out
}

func (g *Gate) match(method string, u *url.URL) *MockRule {
	for i, r := range g.rules {
		if r.Method != "" && r.Method != method || r.PathExact != "" && r.PathExact != u.Path || !strings.HasPrefix(u.Path, r.PathPrefix) {
			continue
		}
		if r.HostPattern != "" {
			host, _ := path.Match(r.HostPattern, strings.ToLower(u.Host))
			name, _ := path.Match(r.HostPattern, strings.ToLower(u.Hostname()))
			if !host && !name {
				continue
			}
		}
		if r.RemainingHits == 1 {
			g.rules = append(g.rules[:i], g.rules[i+1:]...)
		} else if r.RemainingHits > 1 {
			g.rules[i].RemainingHits--
		}
		return &r
	}
	return nil
}

func (g *Gate) SetSeed(seed int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rng = rand.New(rand.NewSource(seed))
}

// SetProfile accepts name-only presets, or explicit custom parameters.
// Latency and jitter are per request. Bandwidth is per direction per stream.
func (g *Gate) SetProfile(p ThrottleProfile) error {
	if p.LatencyMS < 0 || p.JitterMS < 0 || p.BandwidthKBps < 0 || math.IsNaN(p.ErrorRate) || p.ErrorRate < 0 || p.ErrorRate > 1 {
		return errors.New("invalid network profile")
	}
	if p == (ThrottleProfile{Name: p.Name}) {
		switch p.Name {
		case "3g":
			p.LatencyMS, p.JitterMS, p.BandwidthKBps = 180, 45, 128
		case "weak":
			p.LatencyMS, p.JitterMS, p.BandwidthKBps = 400, 100, 48
		case "flaky":
			p.LatencyMS, p.JitterMS, p.ErrorRate = 100, 50, 0.25
		}
	}
	if p.Name == "offline" {
		p.ErrorRate = 1
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.profile = p
	if p.ErrorRate == 1 {
		g.closeTunnels()
	}
	return nil
}

// Traces returns completed requests ordered by increasing sequence number.
func (g *Gate) Traces(sinceSeq uint64) []TraceEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sinceSeq >= g.seq {
		return nil
	}
	size := uint64(len(g.traces))
	if g.seq-sinceSeq > size {
		sinceSeq = g.seq - size
	}
	out := make([]TraceEntry, 0, g.seq-sinceSeq)
	for i := sinceSeq; i < g.seq; i++ {
		out = append(out, g.traces[i%size])
	}
	return out
}

func (g *Gate) finish(t TraceEntry, entry *Interaction, rec *recording) {
	t.DurationMS = time.Since(t.Timestamp).Milliseconds()
	g.mu.Lock()
	defer g.mu.Unlock()
	t.Seq = g.seq + 1
	g.traces[g.seq%uint64(len(g.traces))] = t
	g.seq++
	if entry != nil {
		entry.DurationMS = t.DurationMS
		rec.pending.Done()
	}
}

func pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
