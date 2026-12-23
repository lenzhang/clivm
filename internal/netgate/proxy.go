package netgate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Decide once at admission so a concurrent rule/profile change cannot
// partially affect a request, and cassette order follows request arrival.
type plan struct {
	rule    *MockRule
	latency time.Duration
	kbps    int
	fail    bool
	rec     *recording
	entry   *Interaction
	replay  *playback
}

func (g *Gate) begin(method string, u *url.URL) plan {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.profile
	action := plan{kbps: p.BandwidthKBps, replay: g.replay}
	if g.replay != nil {
		return action
	}
	delay := float64(p.LatencyMS)
	if p.JitterMS > 0 {
		delay += (2*g.rng.Float64() - 1) * float64(p.JitterMS)
	}
	action.latency = time.Duration(max(0, delay) * float64(time.Millisecond))
	action.fail = p.ErrorRate > 0 && g.rng.Float64() < p.ErrorRate
	if !action.fail {
		action.rule = g.match(method, u)
		if action.rule != nil {
			action.latency += time.Duration(action.rule.DelayMS) * time.Millisecond
		}
	}
	if g.record != nil && method != http.MethodConnect {
		action.rec = g.record
		action.entry = &Interaction{Method: method, URL: u.String()}
		action.rec.pending.Add(1)
		action.rec.entries = append(action.rec.entries, action.entry)
	}
	return action
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u := *r.URL
	connect := r.Method == http.MethodConnect
	if connect {
		u = url.URL{Scheme: "https", Host: r.Host}
	} else if !u.IsAbs() {
		if g.upstream != nil {
			u.Scheme, u.Host = g.upstream.Scheme, g.upstream.Host
		} else {
			u.Scheme, u.Host = "http", r.Host
		}
	}
	if u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		http.Error(w, "invalid proxy destination", http.StatusBadRequest)
		return
	}
	trace := TraceEntry{Timestamp: time.Now(), Method: r.Method, URL: u.String()}
	action := g.begin(r.Method, &u)
	defer func() { g.finish(trace, action.entry, action.rec) }()
	req := r.Clone(r.Context())
	req.URL = &u
	req.Host = u.Host
	req.RequestURI = ""
	req.Close = false
	stripHopHeaders(req.Header)
	var hash string
	var err error
	if action.entry != nil || action.replay != nil {
		hash, err = hashBody(req)
		if action.entry != nil {
			action.entry.ReqBodyHash = hash
		}
	}
	if err == nil {
		err = pause(r.Context(), action.latency)
	}
	var resp *http.Response
	switch {
	case err != nil:
	case action.replay != nil:
		if entry, ok := action.replay.next(key{r.Method, u.String(), hash}); ok && !connect {
			resp = response(entry.Status, entry.RespHeaders.Clone(), entry.RespBody)
		} else {
			err = errors.New("unrecorded request during replay")
		}
	case action.fail:
		err = errors.New("network profile refused request")
	case action.rule != nil:
		rule := action.rule
		trace.Mocked, trace.RuleID = true, rule.ID
		headers := make(http.Header)
		for k, v := range rule.Headers {
			headers.Set(k, v)
		}
		if connect && rule.Status/100 == 2 {
			err = errors.New("CONNECT mocks require a failure status")
			break
		}
		resp = response(rule.Status, headers, []byte(rule.Body))
	case u.Host == g.address || (!connect && !r.URL.IsAbs() && g.upstream == nil):
		err = errors.New("reverse gateway needs an upstream: start clivmd with CLIVM_NET_UPSTREAM, or use the forward proxy")
	case connect:
		if g.tunnel(w, r, &trace, action.kbps) {
			return
		}
		err = errors.New(trace.Error)
	default:
		if action.kbps > 0 && req.Body != http.NoBody {
			req.Body = &pacedReader{ReadCloser: req.Body, ctx: r.Context(), rate: float64(action.kbps) * 1024}
		}
		resp, err = g.transport.RoundTrip(req)
	}
	if resp != nil {
		defer resp.Body.Close()
		stripHopHeaders(resp.Header)
		if action.entry != nil {
			var data []byte
			data, err = readBody(resp.Body)
			if err == nil {
				resp.Body = io.NopCloser(bytes.NewReader(data))
				action.entry.RespBody = data
			}
		}
	}
	if err != nil {
		trace.Error = err.Error()
		data := []byte("Bad Gateway\n")
		resp = response(http.StatusBadGateway, http.Header{"Content-Type": {"text/plain; charset=utf-8"}}, data)
		if action.entry != nil {
			action.entry.RespBody = data
		}
	}
	trace.Status = resp.StatusCode
	if entry := action.entry; entry != nil {
		entry.Status = trace.Status
		entry.RespHeaders = resp.Header.Clone()
		for _, name := range []string{"Set-Cookie", "Authorization", "Proxy-Authorization", "Authentication-Info"} {
			entry.RespHeaders.Del(name)
		}
	}
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(trace.Status)
	if r.Method != http.MethodHead && trace.Status != 204 && trace.Status != 304 {
		if err := transfer(r.Context(), w, resp.Body, action.kbps); err != nil {
			trace.Error = err.Error()
		}
	}
}

func response(status int, h http.Header, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewReader(body))}
}

func stripHopHeaders(h http.Header) {
	for _, line := range h.Values("Connection") {
		for _, name := range strings.Split(line, ",") {
			h.Del(strings.TrimSpace(name))
		}
	}
	for _, k := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(k)
	}
}

// Pace chunks against a cumulative deadline, so scheduling delays don't
// compound. Limit each burst to around 50 ms at the requested rate.
type pacedReader struct {
	io.ReadCloser
	ctx   context.Context
	rate  float64
	start time.Time
	total int64
}

func (p *pacedReader) Read(buf []byte) (int, error) {
	if p.start.IsZero() {
		p.start = time.Now()
	}
	chunk := max(1, int(min(32768, p.rate/20)))
	n, err := p.ReadCloser.Read(buf[:min(len(buf), chunk)])
	if n > 0 {
		p.total += int64(n)
		elapsed := time.Duration(float64(p.total) / p.rate * float64(time.Second))
		if e := pause(p.ctx, time.Until(p.start.Add(elapsed))); e != nil {
			return 0, e
		}
	}
	return n, err
}

func transfer(ctx context.Context, dst io.Writer, src io.Reader, kbps int) error {
	if kbps <= 0 {
		_, err := io.Copy(dst, src)
		return err
	}
	reader := &pacedReader{ReadCloser: io.NopCloser(src), ctx: ctx, rate: float64(kbps) * 1024}
	buf := make([]byte, 32768)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			if _, e := dst.Write(buf[:n]); e != nil {
				return e
			}
			if f, ok := dst.(http.Flusher); ok {
				f.Flush()
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// tunnel returns true after taking ownership of the client connection.
func (g *Gate) tunnel(w http.ResponseWriter, r *http.Request, t *TraceEntry, kbps int) bool {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Error = "CONNECT unavailable"
		return false
	}
	upstream, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(r.Context(), "tcp", r.Host)
	if err != nil {
		t.Error = err.Error()
		return false
	}
	defer upstream.Close()
	g.mu.Lock()
	if g.closed || g.replay != nil || g.profile.ErrorRate == 1 {
		g.mu.Unlock()
		t.Error = "CONNECT canceled"
		return false
	}
	g.tunnels[upstream] = struct{}{}
	g.mu.Unlock()
	defer func() { g.mu.Lock(); delete(g.tunnels, upstream); g.mu.Unlock() }()
	client, rw, err := hijacker.Hijack()
	if err != nil {
		t.Error = err.Error()
		return false
	}
	defer client.Close()
	if _, err = fmt.Fprint(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		t.Error = err.Error()
		return true
	}
	t.Status = 200
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	done := make(chan error, 2)
	go func() { done <- transfer(ctx, upstream, rw.Reader, kbps) }()
	go func() { done <- transfer(ctx, client, upstream, kbps) }()
	if err = <-done; err != nil {
		t.Error = err.Error()
	}
	cancel()
	client.Close()
	upstream.Close()
	<-done
	return true
}
