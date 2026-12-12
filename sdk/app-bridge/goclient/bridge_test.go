package goclient

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBridge(t *testing.T) {
	cases := map[string][2]string{
		"ping":           {`{}`, `{"ok":true}`},
		"capabilities":   {`{}`, `{"capabilities":{"sql":{"status":"available"}}}`},
		"fixture.apply":  {`{"name":"demo","params":{"n":2}}`, `{"applied":true}`},
		"fixture.verify": {`{"name":"demo"}`, `{"verified":false,"detail":"empty"}`},
		"sql.query":      {`{"db_name":"main","query":"select id"}`, `{"rows":[{"id":9007199254740993}]}`},
		"kv.get":         {`{"key":"a","namespace":"prefs"}`, `{"value":null,"found":true}`},
		"clock.freeze":   {`{"freeze_at":"2026-01-01T00:00:00Z"}`, `{"current_time":"2026-01-01T00:00:00Z"}`},
		"clock.advance":  {`{"advance_ms":1000}`, `{"current_time":"2026-01-01T00:00:01Z"}`},
		"events.drain":   {`{"epoch":3,"since":41}`, `{"cursor":42,"events":[{"epoch":3,"seq":42}]}`},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			JSONRPC, Method string
			ID              uint64
			Params          json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || r.URL.Path != "/__clivm/rpc" || r.Method != "POST" || q.JSONRPC != "2.0" {
			t.Errorf("request %+v %v", q, err)
		}
		c, ok := cases[q.Method]
		if !ok || string(q.Params) != c[0] {
			t.Errorf("%s %s", q.Method, q.Params)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, q.ID, c[1])
	}))
	defer srv.Close()
	b := New(srv.URL)
	ctx := t.Context()
	if !b.Available(ctx) || b.Capabilities(ctx)["sql"].Status != "available" {
		t.Fatal("unavailable")
	}
	if err := b.ApplyFixture(ctx, "demo", map[string]any{"n": 2}); err != nil {
		t.Fatal(err)
	}
	if ok, detail, err := b.VerifyFixture(ctx, "demo"); ok || err != nil || detail != "empty" {
		t.Fatal(ok, detail, err)
	}
	if rows, err := b.QueryLiveSQL(ctx, "main", "select id"); err != nil || rows[0]["id"] != json.Number("9007199254740993") {
		t.Fatal(rows, err)
	}
	if v, ok, err := b.GetRuntimeKV(ctx, "prefs", "a"); v != nil || !ok || err != nil {
		t.Fatal(v, ok, err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := b.FreezeClock(ctx, at); err != nil {
		t.Fatal(err)
	}
	if now, err := b.AdvanceClock(ctx, time.Second); err != nil || !now.Equal(at.Add(time.Second)) {
		t.Fatal(now, err)
	}
	if events, cursor, err := b.DrainAppEvents(ctx, 3, 41); err != nil || cursor != 42 || len(events) != 1 {
		t.Fatal(events, cursor, err)
	}
}

func TestBadReply(t *testing.T) {
	for _, s := range []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"unsupported"}}`, `{"jsonrpc":"2.0","id":1,"result":{"events":[{"epoch":1,"seq":4}],"cursor":4}}`, `{"jsonrpc":"2.0","id":2,"result":{"events":[],"cursor":4}}`, "{}"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, s) }))
		if _, cursor, err := New(srv.URL).DrainAppEvents(t.Context(), 2, 3); err == nil || cursor != 3 {
			t.Fatal(cursor, err)
		}
		srv.Close()
	}
}
