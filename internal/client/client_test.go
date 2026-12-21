package client

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	p "clivm/internal/protocol"
)

func TestLongRunningCallsSpareRPCDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, http: &http.Client{Timeout: 30 * time.Millisecond}}
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"up":     func() error { _, err := c.Up(ctx, p.UpRequest{}); return err },
		"deploy": func() error { _, err := c.Deploy(ctx, "abc", p.DeployRequest{}); return err },
		"reset":  func() error { _, err := c.Reset(ctx, "abc", p.ResetRequest{}); return err },
		"act":    func() error { _, err := c.Act(ctx, "abc", p.ActionRequest{}); return err },
		"do":     func() error { _, err := c.Do(ctx, "abc", p.BatchRequest{}); return err },
		"warm":   func() error { _, err := c.SaveWarmSnapshot(ctx, "abc", p.WarmSnapshotRequest{}); return err },
		"down":   func() error { _, err := c.Down(ctx, "abc"); return err },
	} {
		if err := call(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := c.Events(ctx, "abc", 0); err == nil {
		t.Fatal("events should keep the short RPC timeout")
	}
}

func TestTCP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.RequestURI {
		case "GET /v1/sessions/abc/events?since=99":
			w.Write([]byte(`{"cursor":100}`))
		case "POST /v1/sessions/abc/act":
			var req p.ActionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID != "abc" || req.Kind != "tap" {
				t.Errorf("request %+v %v", req, err)
			}
			w.Write([]byte(`{"execution":{"status":"applied"}}`))
		case "DELETE /v1/sessions/abc/share":
			w.WriteHeader(204)
		default:
			w.WriteHeader(409)
			w.Write([]byte(`{"code":"busy","message":"human control"}`))
		}
	}))
	defer srv.Close()
	t.Setenv("CLIVM_SOCKET", "")
	t.Setenv("CLIVM_HOST", srv.URL+"/")
	c := New()
	ctx := context.Background()
	if v, e := c.Events(ctx, "abc", 99); e != nil || v.Cursor != 100 {
		t.Fatal(v, e)
	}
	if v, e := c.Act(ctx, "abc", p.ActionRequest{Kind: "tap"}); e != nil || v.Execution.Status != "applied" {
		t.Fatal(v, e)
	}
	if _, e := c.StopShare(ctx, "abc"); e != nil {
		t.Fatal(e)
	}
	var api *HTTPError
	if _, e := c.Down(ctx, "abc"); !errors.As(e, &api) || api.Code != "busy" {
		t.Fatal(e)
	}
}

func TestSocketAndSession(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("CLIVM_SOCKET", "test.sock")
	l, err := net.Listen("unix", "test.sock")
	if err != nil {
		t.Skip(err)
	}
	s := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"ok":true}`)) })}
	go s.Serve(l)
	defer s.Close()
	if _, err := New().Health(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := SaveSession("file"); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(sessionFile); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, err)
	}
	t.Setenv("CLIVM_SESSION", "env")
	check := func(in, want string) {
		t.Helper()
		if got, err := ResolveSession(in); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	check("explicit", "explicit")
	check("", "env")
	t.Setenv("CLIVM_SESSION", "")
	if err := ForgetSession("other"); err != nil {
		t.Fatal(err)
	}
	check("", "file")
	if err := ForgetSession("file"); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSession(""); err == nil {
		t.Fatal("stale binding")
	}
	if err := SaveSession("../escape"); err == nil {
		t.Fatal("invalid session accepted")
	}
}

func TestConfigs(t *testing.T) {
	r, err := ParseRecipe([]byte(`name: 'Test #1' # comment
target: ios
os_version: 17.0
state_roots:
  "@db": Library/Data
require_capabilities:
  - sql
  - ui
lease_ttl_seconds: 120`))
	if err != nil || r.Name != "Test #1" || r.OSVersion != "17.0" || len(r.RequireCapabilities) != 2 || r.StateRoots["@db"] != "Library/Data" || r.LeaseTTLSeconds != 120 {
		t.Fatal(r, err)
	}
	b, err := ParseBatch([]byte(`fail_fast: false
steps:
  - action:
      kind: tap
      target: {role: button, name: "Save, now"}
      observe: [ui, network]
      wait:
        mode: settle
        budget_ms: 250
  - expect:
      kind: visible
      expr: Saved`))
	if err != nil {
		t.Fatal(err)
	}
	j, err := ParseBatch([]byte(`{"fail_fast":false,"steps":[{"action":{"kind":"tap","target":{"role":"button","name":"Save, now"},"observe":["ui","network"],"wait":{"mode":"settle","budget_ms":250}}},{"expect":{"kind":"visible","expr":"Saved"}}]}`))
	if err != nil || !reflect.DeepEqual(b, j) {
		t.Fatal(b, j, err)
	}
	for _, bad := range []string{"", "steps: []", "steps:\n - action: {knd: tap}", "steps: [", "steps: [{}]", "steps: null"} {
		if _, err := ParseBatch([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
