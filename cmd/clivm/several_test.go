package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	p "clivm/internal/protocol"
)

// fakeDaemon keeps sessions by name and logs the requests.
type fakeDaemon struct {
	t        *testing.T
	dir      string
	mu       sync.Mutex
	log      []string
	sessions []p.SessionInfo
	refuse   string        // the name that does not start
	hold     chan struct{} // closed when as many sessions run as it has room for
}

func (d *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	path := strings.TrimPrefix(r.URL.Path, "/v1/sessions")
	d.mu.Lock()
	d.log = append(d.log, r.Method+" "+path)
	d.mu.Unlock()
	if path != "" {
		if dir, _ := url.PathUnescape(r.Header.Get(p.HeaderWorkspace)); dir != d.dir {
			d.t.Errorf("workspace %q, want %q", dir, d.dir)
		}
	}
	switch {
	case path == "" && r.Method == "GET":
		d.mu.Lock()
		defer d.mu.Unlock()
		json.NewEncoder(w).Encode(d.sessions)
	case path == "":
		var req p.UpRequest
		if err := json.Unmarshal(body, &req); err != nil {
			d.t.Error(err)
		}
		if req.SessionName == d.refuse {
			<-d.hold
			w.WriteHeader(409)
			fmt.Fprint(w, `{"code":"host_busy","message":"2 virtual iPhones are running"}`)
			return
		}
		s := p.SessionInfo{Name: req.SessionName, WorkspaceDir: req.WorkspaceDir, CreatedAt: time.Now()}
		s.Identity.SessionID = "ID" + req.SessionName
		d.mu.Lock()
		d.sessions = append(d.sessions, s)
		n := len(d.sessions)
		d.mu.Unlock()
		if n == cap(d.hold) {
			close(d.hold)
		}
		json.NewEncoder(w).Encode(s)
	case strings.HasSuffix(path, "/down"):
		id := strings.Split(path, "/")[1]
		d.mu.Lock()
		d.sessions = slices.DeleteFunc(d.sessions, func(s p.SessionInfo) bool { return s.Identity.SessionID == id || s.Name == id })
		d.mu.Unlock()
		json.NewEncoder(w).Encode(p.DownResponse{OK: true, SessionID: "ID" + strings.TrimPrefix(id, "ID")})
	case strings.HasSuffix(path, "/screenshot"):
		json.NewEncoder(w).Encode(p.ScreenshotResponse{Data: []byte(path), Format: "png"})
	case strings.HasSuffix(path, "/do"):
		var req p.BatchRequest
		if err := json.Unmarshal(body, &req); err != nil {
			d.t.Error(err)
		}
		out := p.BatchResult{Total: len(req.Steps)}
		for i, s := range req.Steps {
			if s.On != "" {
				d.t.Error("the daemon got a step for a named session")
			}
			r := p.ActionResult{Execution: p.ExecutionReport{Status: p.ExecApplied}}
			r.Assertion.Status = p.AssertPassed
			if s.Expect != nil && s.Expect.Expr == "never" {
				r.Assertion.Status = p.AssertFailed
			}
			out.StepResults = append(out.StepResults, r)
			out.Completed++
			if r.Assertion.Status == p.AssertFailed && req.FailFast {
				out.AbortedAt = i + 1
				break
			}
		}
		json.NewEncoder(w).Encode(out)
	case strings.HasPrefix(path, "/gone/"):
		w.WriteHeader(404)
		fmt.Fprint(w, `{"code":"session_not_found","message":"no such session"}`)
	default:
		fmt.Fprintf(w, `{"app_id":%q}`, path)
	}
}

func severalRig(t *testing.T) (*fakeDaemon, func(stdin string, args ...string) (int, string, string)) {
	t.Helper()
	t.Chdir(t.TempDir())
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	d := &fakeDaemon{t: t, dir: dir, hold: make(chan struct{})}
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	t.Setenv("CLIVM_HOST", srv.URL)
	t.Setenv("CLIVM_SOCKET", "")
	t.Setenv("CLIVM_SESSION", "")
	return d, func(stdin string, args ...string) (int, string, string) {
		var out, stderr bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(stdin), &out, &stderr)
		return code, out.String(), stderr.String()
	}
}

func TestSeveralSessions(t *testing.T) {
	d, clivm := severalRig(t)
	code, out, stderr := clivm("", "up", "--target", "ios", "--as", "sender,receiver")
	if code != 0 || !strings.Contains(out, "== sender ==\nIDsender") || !strings.Contains(out, "== receiver ==") {
		t.Fatal(code, out, stderr)
	}
	// Neither is the default. A tap must not go to one of them by chance.
	if code, _, stderr := clivm("", "proc"); code != 1 || !strings.Contains(stderr, "no session") {
		t.Error(code, stderr)
	}
	d.sessions = append(d.sessions, p.SessionInfo{Name: "other", WorkspaceDir: "/elsewhere"})

	if code, out, _ := clivm("", "proc", "sender"); code != 0 || strings.Contains(out, "==") {
		t.Error(code, out)
	}
	var got []struct {
		Session string
		Result  struct {
			AppID string `json:"app_id"`
		}
		Error *p.APIError
	}
	code, out, _ = clivm("", "--json", "proc", "sender,gone")
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 1 || len(got) != 2 || got[0].Result.AppID != "/sender/proc" || got[1].Session != "gone" || got[1].Error.Code != "session_not_found" {
		t.Error(code, out, err)
	}
	code, out, _ = clivm("", "--json", "proc", "all")
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || len(got) != 2 || got[0].Session != "receiver" || got[1].Session != "sender" {
		t.Error(code, out, err)
	}

	// Every session writes a file of its own.
	if code, _, stderr := clivm("", "screenshot", "all", "shot.v1.png"); code != 0 {
		t.Error(code, stderr)
	}
	for _, name := range []string{"sender", "receiver"} {
		if data, err := os.ReadFile("shot.v1-" + name + ".png"); err != nil || !strings.Contains(string(data), "/"+name+"/") {
			t.Error(string(data), err)
		}
	}
	// The same batch from stdin reaches each.
	if code, out, stderr := clivm("steps:\n  - expect: {kind: visible, expr: OK}\n", "do", "all", "-"); code != 0 || strings.Count(out, "BATCH 1/1") != 2 {
		t.Error(code, out, stderr)
	}
	for _, bad := range []string{"sender,sender", "sender,", "sender,all"} {
		if code, _, _ := clivm("", "proc", bad); code != 1 {
			t.Errorf("%s: code %d", bad, code)
		}
	}
	if code, out, stderr := clivm("", "down", "all"); code != 0 || len(d.sessions) != 1 {
		t.Error(code, out, stderr, d.sessions)
	}
	if code, _, stderr := clivm("", "down", "all"); code != 1 || !strings.Contains(stderr, "no session was started in") {
		t.Error(code, stderr)
	}
}

func TestOneNamedSession(t *testing.T) {
	d, clivm := severalRig(t)
	if code, out, stderr := clivm("", "up", "--as", "手机"); code != 0 || strings.Contains(out, "==") {
		t.Fatal(code, out, stderr)
	}
	if code, out, _ := clivm("", "proc"); code != 0 || !strings.Contains(out, "/ID手机/proc") {
		t.Error("not the default session", code, out)
	}
	if code, _, _ := clivm("", "down", "手机"); code != 0 || len(d.sessions) != 0 {
		t.Error(code, d.sessions)
	}
	if _, err := os.Stat(".clivm/current_session"); !os.IsNotExist(err) {
		t.Error("still bound", err)
	}
	for _, bad := range []string{"a,a", "a,b c.d", "all,b", "a," + strings.Repeat("x", 26)} {
		if code, _, _ := clivm("", "up", "--as", bad); code != 1 || len(d.sessions) != 0 {
			t.Errorf("%q: code %d", bad, code)
		}
	}
}

// A test that needs three phones has no use for two.
func TestUpSeveralIsAllOrNothing(t *testing.T) {
	d, clivm := severalRig(t)
	d.refuse = "c"
	d.sessions = []p.SessionInfo{{Name: "a", WorkspaceDir: "/elsewhere", CreatedAt: time.Now().Add(time.Hour)}}
	d.sessions[0].Identity.SessionID = "keep"
	d.hold = make(chan struct{}, 3) // a and b are up before c is refused
	code, out, stderr := clivm("", "up", "--as", "a,b,c")
	if code != 1 || out != "" || !strings.Contains(stderr, "c did not start") || !strings.Contains(stderr, "2 virtual iPhones are running") {
		t.Error(code, out, stderr)
	}
	if len(d.sessions) != 1 || d.sessions[0].Identity.SessionID != "keep" {
		t.Errorf("left %+v", d.sessions)
	}
}

func TestBatchAcrossSessions(t *testing.T) {
	d, clivm := severalRig(t)
	const flow = `steps:
  - on: sender
    action: {kind: tap, target: {name: Send}}
  - on: sender
    expect: {kind: visible, expr: Sent}
  - on: receiver
    expect: {kind: visible, expr: %s}
  - on: sender
    expect: {kind: visible, expr: Read}
`
	code, out, stderr := clivm(fmt.Sprintf(flow, "Hello"), "do", "-")
	want := []string{"POST /sender/do", "POST /receiver/do", "POST /sender/do"}
	if code != 0 || !slices.Equal(d.log, want) || !strings.Contains(out, "BATCH 4/4") {
		t.Errorf("code %d %v\n%s%s", code, d.log, out, stderr)
	}
	d.log = nil
	code, out, _ = clivm(fmt.Sprintf(flow, "never"), "do", "-")
	if code != 2 || !slices.Equal(d.log, want[:2]) || !strings.Contains(out, "BATCH 3/4") || !strings.Contains(out, "aborted_at=3 step=3 on=receiver") {
		t.Errorf("code %d %v\n%s", code, d.log, out)
	}
	d.log = nil
	mixed := "steps:\n  - on: receiver\n    expect: {kind: visible, expr: a}\n  - expect: {kind: visible, expr: b}\n"
	if code, _, stderr := clivm(mixed, "do", "-"); code != 1 || !strings.Contains(stderr, "step 2 needs on") {
		t.Error(code, stderr)
	}
	if code, _, stderr := clivm(mixed, "do", "sender,receiver", "-"); code != 1 || !strings.Contains(stderr, "no more than one session") {
		t.Error(code, stderr)
	}
	if code, _, stderr := clivm("steps:\n  - on: all\n    expect: {kind: visible, expr: a}\n", "do", "-"); code != 1 || !strings.Contains(stderr, "one session only") {
		t.Error(code, stderr)
	}
	if len(d.log) != 0 {
		t.Error("ran", d.log)
	}
	if code, _, _ := clivm(mixed, "do", "sender", "-"); code != 0 || !slices.Equal(d.log, []string{"POST /receiver/do", "POST /sender/do"}) {
		t.Error(code, d.log)
	}
}
