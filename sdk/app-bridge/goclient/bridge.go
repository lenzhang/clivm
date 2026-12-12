// Package goclient implements the debug-only in-process App Bridge adapter.
package goclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

type Bridge struct {
	url    string
	client *http.Client
	next   atomic.Uint64
}

var _ adapters.AppAdapter = (*Bridge)(nil)

func New(baseURL string) *Bridge {
	return &Bridge{url: strings.TrimRight(baseURL, "/") + "/__clivm/rpc",
		client: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("app bridge %d: %s", e.Code, e.Message) }

func (b *Bridge) call(ctx context.Context, method string, params map[string]any, result any) error {
	id := b.next.Add(1)
	if params == nil {
		params = map[string]any{}
	}
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", b.url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("app bridge %s: HTTP %d", method, resp.StatusCode)
	}
	var reply struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      uint64          `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *RPCError       `json:"error"`
	}
	const maxResponse = 8 << 20
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return err
	}
	if len(payload) > maxResponse {
		return errors.New("app bridge response exceeds 8 MiB")
	}
	if err = json.Unmarshal(payload, &reply); err != nil {
		return err
	}
	if reply.JSONRPC != "2.0" || reply.ID != id || (reply.Error != nil) == (reply.Result != nil) {
		return errors.New("invalid app bridge response envelope")
	}
	if reply.Error != nil {
		return reply.Error
	}
	if len(reply.Result) == 0 || reply.Result[0] != '{' {
		return errors.New("expected app bridge result object")
	}
	dec := json.NewDecoder(bytes.NewReader(reply.Result))
	dec.UseNumber()
	return dec.Decode(result)
}

func (b *Bridge) Available(ctx context.Context) bool {
	var r struct {
		OK bool `json:"ok"`
	}
	return b.call(ctx, "ping", nil, &r) == nil && r.OK
}
func (b *Bridge) Capabilities(ctx context.Context) map[string]p.CapabilityDescriptor {
	var r struct {
		Capabilities map[string]p.CapabilityDescriptor `json:"capabilities"`
	}
	if err := b.call(ctx, "capabilities", nil, &r); err != nil {
		return nil
	}
	return r.Capabilities
}
func (b *Bridge) ApplyFixture(ctx context.Context, name string, params map[string]any) error {
	if params == nil {
		params = map[string]any{}
	}
	var r p.FixtureResponse
	if err := b.call(ctx, "fixture.apply", map[string]any{"name": name, "params": params}, &r); err != nil {
		return err
	}
	if !r.Applied {
		return fmt.Errorf("fixture %q not applied: %s", name, r.Detail)
	}
	return nil
}
func (b *Bridge) VerifyFixture(ctx context.Context, name string) (bool, string, error) {
	var r struct {
		Verified *bool  `json:"verified"`
		Detail   string `json:"detail"`
	}
	err := b.call(ctx, "fixture.verify", map[string]any{"name": name}, &r)
	if err != nil {
		return false, "", err
	}
	if r.Verified == nil {
		return false, "", errors.New("missing verified")
	}
	return *r.Verified, r.Detail, nil
}
func (b *Bridge) QueryLiveSQL(ctx context.Context, dbName, query string) ([]map[string]any, error) {
	var r p.SQLQueryResponse
	err := b.call(ctx, "sql.query", map[string]any{"db_name": dbName, "query": query}, &r)
	if err == nil && r.Rows == nil {
		err = errors.New("missing rows")
	}
	return r.Rows, err
}
func (b *Bridge) GetRuntimeKV(ctx context.Context, namespace, key string) (any, bool, error) {
	var r struct {
		Found *bool `json:"found"`
		Value any   `json:"value"`
	}
	err := b.call(ctx, "kv.get", map[string]any{"namespace": namespace, "key": key}, &r)
	if err != nil {
		return nil, false, err
	}
	if r.Found == nil {
		return nil, false, errors.New("missing found")
	}
	return r.Value, *r.Found, nil
}
func (b *Bridge) clock(ctx context.Context, method string, args map[string]any) (time.Time, error) {
	var r p.ClockResponse
	err := b.call(ctx, method, args, &r)
	if err == nil && r.CurrentTime.IsZero() {
		err = errors.New("missing current_time")
	}
	return r.CurrentTime, err
}
func (b *Bridge) FreezeClock(ctx context.Context, at time.Time) error {
	_, err := b.clock(ctx, "clock.freeze", map[string]any{"freeze_at": at.UTC()})
	return err
}
func (b *Bridge) AdvanceClock(ctx context.Context, delta time.Duration) (time.Time, error) {
	return b.clock(ctx, "clock.advance", map[string]any{"advance_ms": delta.Milliseconds()})
}
func (b *Bridge) DrainAppEvents(ctx context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	var r struct {
		Events []p.ObservedEvent `json:"events"`
		Cursor *uint64           `json:"cursor"`
	}
	err := b.call(ctx, "events.drain", map[string]any{"epoch": epoch, "since": since}, &r)
	if err != nil {
		return nil, since, err
	}
	if r.Cursor == nil || *r.Cursor < since || r.Events == nil {
		return nil, since, errors.New("invalid events page")
	}
	last := since
	for _, e := range r.Events {
		if e.Epoch != epoch || e.Seq <= last || e.Seq > *r.Cursor {
			return nil, since, errors.New("unexpected event epoch or sequence")
		}
		last = e.Seq
	}
	return r.Events, *r.Cursor, nil
}
