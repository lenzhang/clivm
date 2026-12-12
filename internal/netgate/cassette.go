package netgate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

// Interaction contains no request headers. RespBody uses JSON's base64
// encoding for lossless binary replay. Use synthetic test data, as URLs
// and response bodies are preserved verbatim.
type Interaction struct {
	Method      string      `json:"method"`
	URL         string      `json:"url"`
	ReqBodyHash string      `json:"req_body_hash"`
	Status      int         `json:"status"`
	RespHeaders http.Header `json:"resp_headers"`
	RespBody    []byte      `json:"resp_body"`
	DurationMS  int64       `json:"duration_ms"`
}

type recording struct {
	pending sync.WaitGroup
	entries []*Interaction
}

type key struct{ method, url, hash string }
type playback struct {
	mu        sync.Mutex
	byRequest map[key][]Interaction
}

// Responses for the same request are consumed in order, then the final
// response repeats. A miss never falls through to the live upstream.
func (p *playback) next(k key) (Interaction, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entries := p.byRequest[k]
	if len(entries) == 0 {
		return Interaction{}, false
	}
	if len(entries) > 1 {
		p.byRequest[k] = entries[1:]
	}
	return entries[0], true
}

func (g *Gate) StartRecord() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.record != nil || g.replay != nil {
		return errors.New("cassette already active")
	}
	g.record = &recording{entries: make([]*Interaction, 0)}
	return nil
}

// StopRecord closes admission and waits for in-flight HTTP exchanges. A
// temporary sibling keeps a failed write from truncating an existing fixture.
func (g *Gate) StopRecord(fixturePath string) error {
	return g.StopRecordContext(context.Background(), fixturePath)
}

// StopRecordContext lets a closing session interrupt the drain before
// it closes the proxy and cancels any outstanding exchanges.
func (g *Gate) StopRecordContext(ctx context.Context, fixturePath string) error {
	g.mu.Lock()
	rec := g.record
	g.record = nil
	g.mu.Unlock()
	if rec == nil {
		return errors.New("no recording active")
	}
	done := make(chan struct{})
	go func() { rec.pending.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}
	f, err := os.CreateTemp(filepath.Dir(fixturePath), ".cassette-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	err = enc.Encode(rec.entries)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), fixturePath)
}

func (g *Gate) StartReplay(fixturePath string) error {
	data, err := os.ReadFile(fixturePath)
	if err != nil {
		return err
	}
	var entries []Interaction
	if err = json.Unmarshal(data, &entries); err != nil {
		return err
	}
	p := &playback{byRequest: make(map[key][]Interaction)}
	for _, e := range entries {
		if e.Status < 200 || e.Status > 599 || e.Method == "" || e.URL == "" {
			return errors.New("invalid cassette entry")
		}
		k := key{e.Method, e.URL, e.ReqBodyHash}
		p.byRequest[k] = append(p.byRequest[k], e)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.record != nil {
		return errors.New("recording active")
	}
	g.replay = p
	g.closeTunnels()
	return nil
}

func (g *Gate) StopReplay() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.replay = nil
}

// Bound per-exchange buffering in cassette mode. Live traffic streams.
func readBody(r io.Reader) ([]byte, error) {
	const limit = 32 << 20
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("cassette body exceeds 32 MiB")
	}
	return data, nil
}

func hashBody(req *http.Request) (string, error) {
	body, err := readBody(req.Body)
	if err != nil {
		return "", err
	}
	if len(body) > 0 {
		req.Body = io.NopCloser(bytes.NewReader(body))
	} else {
		req.Body = http.NoBody
	}
	hash := sha256.Sum256(body)
	return hex.EncodeToString(hash[:]), nil
}
