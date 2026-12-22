package apple

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "clivm/internal/protocol"
)

func TestVerifyLabBundle(t *testing.T) {
	path := os.Getenv("CLIVM_TEST_IOS_BUNDLE")
	if path == "" {
		t.Skip("set CLIVM_TEST_IOS_BUNDLE to a built Verify Lab simulator app")
	}
	s := Simulator{}
	if _, err := s.ValidateBundle(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if id, err := s.plist(t.Context(), path, "CFBundleIdentifier"); err != nil || id != "com.clivm.verifylab" {
		t.Fatal(id, err)
	}
}

func TestWDAGestures(t *testing.T) {
	const source = `<App>
	<XCUIElementTypeScrollView name="list" enabled="true" width="100" height="200">
	  <Container><XCUIElementTypeCell name="row" enabled="true">
	    <XCUIElementTypeButton name="lab.submit" label="Send" enabled="true" x="2" y="4" width="20" height="40"/>
	  </XCUIElementTypeCell></Container>
	  <XCUIElementTypeCell visible="false"><XCUIElementTypeButton label="Send"/></XCUIElementTypeCell>
	</XCUIElementTypeScrollView>
	<XCUIElementTypeTextField name="input" label="Task" value="Draft" enabled="true" width="50" height="30"/>
	<XCUIElementTypeSwitch name="dark" enabled="true"/>
	<XCUIElementTypeStaticText name="label_input" label="Count"/>
	</App>`
	calls := make(chan string, 20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.RequestURI == "/source?format=xml" {
			json.NewEncoder(w).Encode(map[string]string{"value": source})
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		calls <- r.Method + " " + r.RequestURI + " " + string(data)
		fmt.Fprint(w, `{"status":0,"value":null}`)
	}))
	defer server.Close()
	s := Simulator{WDA: &WDAClient{BaseURL: server.URL, Scale: 2}, AppID: "app", UDID: "sim"}
	ctx := t.Context()
	for _, tc := range []struct {
		q    p.UIQuery
		refs string
	}{
		{p.UIQuery{WithinRef: "@e1"}, "@e1 @e2 @e3"},
		{p.UIQuery{WithinRef: "@e2", FindText: "SUBMIT"}, "@e3"},
		{p.UIQuery{FindText: "draft"}, "@e4"},
		{p.UIQuery{FindText: "switch"}, "@e5"},
		{p.UIQuery{FindText: "statictext"}, "@e6"},
	} {
		tree, err := s.InspectUI(ctx, 1, tc.q)
		if err != nil {
			t.Fatal(err)
		}
		var refs []string
		for _, n := range tree.Nodes {
			refs = append(refs, n.Ref)
		}
		if tree.TotalNodes != 6 || strings.Join(refs, " ") != tc.refs {
			t.Fatal(tree)
		}
	}
	apply := func(req p.ActionRequest, want p.ExecutionStatus) {
		t.Helper()
		rep, err := s.PerformAction(ctx, 1, req)
		if err != nil || rep.Status != want {
			t.Fatal(rep, err)
		}
	}
	target := p.Selector{Role: "button", Name: "Send", TestID: "submit", Within: &p.Selector{TestID: "list"}, Fingerprint: &p.NodeFingerprint{ParentItem: "row"}}
	apply(p.ActionRequest{Kind: p.ActionTap, Target: target}, p.ExecApplied)
	target.Within.Ref = "@e4"
	apply(p.ActionRequest{Kind: p.ActionTap, Target: target}, p.ExecStaleRef)
	apply(p.ActionRequest{Kind: p.ActionType, Target: p.Selector{TestID: "input"}, Text: "a猫"}, p.ExecApplied)
	apply(p.ActionRequest{Kind: p.ActionSwipe, From: &p.Rect{X: 5, Y: 90}, To: &p.Rect{X: 6, Y: 10}}, p.ExecApplied)
	apply(p.ActionRequest{Kind: p.ActionScroll, Target: p.Selector{TestID: "list"}, To: &p.Rect{X: 50, Y: 0}}, p.ExecApplied)
	for _, key := range []string{"Back", "Enter"} {
		apply(p.ActionRequest{Kind: p.ActionKey, Key: key}, p.ExecApplied)
	}
	for _, ev := range []p.RemoteInputEvent{{Kind: "key", Key: "Escape"}, {Kind: "wheel", X: 80, Y: 200, DeltaX: 10, DeltaY: 120},
		{Kind: "pointer_down", X: 80, Y: 400}, {Kind: "pointer_move", X: 80, Y: 300}, {Kind: "pointer_up", X: 80, Y: 200},
		{Kind: "pointer_down", X: 20, Y: 20}, {Kind: "pointer_up", X: 24, Y: 22}} {
		if err := s.InjectRemoteInput(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.PerformAction(ctx, 1, p.ActionRequest{Kind: p.ActionSwipe}); err == nil {
		t.Fatal("accepted missing endpoints")
	}
	s.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "xcrun" || strings.Join(args, " ") != "simctl launch sim app" {
			t.Fatal(bin, args)
		}
		return []byte("app: 42"), nil
	}
	apply(p.ActionRequest{Kind: p.ActionLaunch}, p.ExecApplied)
	var got []string
	for len(calls) > 0 {
		got = append(got, <-calls)
	}
	want := []string{
		`POST /wda/tap/0 {"x":12,"y":24}`,
		`POST /wda/tap/0 {"x":25,"y":15}`,
		`POST /wda/keys {"value":["a","猫"]}`,
		`POST /wda/dragfromtoforduration {"duration":0.35,"fromX":5,"fromY":90,"toX":6,"toY":10}`,
		`POST /wda/dragfromtoforduration {"duration":0.35,"fromX":50,"fromY":100,"toX":50,"toY":0}`,
		`POST /wda/keys {"value":["Back"]}`,
		`POST /wda/keys {"value":["\n"]}`,
		`POST /wda/keys {"value":["Escape"]}`,
		`POST /wda/dragfromtoforduration {"duration":0.35,"fromX":40,"fromY":100,"toX":35,"toY":40}`,
		`POST /wda/dragfromtoforduration {"duration":0.35,"fromX":40,"fromY":200,"toX":40,"toY":100}`,
		`POST /wda/tap/0 {"x":12,"y":11}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestEnsureSession(t *testing.T) {
	for _, tc := range []struct{ name, status, reply, id string }{
		{"resident", `{"sessionId":"current","value":{"ready":true}}`, "", "current"},
		{"nested", `{"value":{"sessionId":"nested"}}`, "", "nested"},
		{"create", `{"value":{"ready":true}}`, `{"value":{"sessionId":"new"}}`, "new"},
		{"legacy", `{"value":{"ready":true}}`, `{"sessionId":"legacy","value":{}}`, "legacy"},
		{"stateless", `{"status":0,"value":{"ready":true}}`, `{"status":1,"value":"unknownRoute"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var statuses, creates atomic.Int32
			var peer string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" && r.URL.Path == "/status" {
					statuses.Add(1)
					peer = r.RemoteAddr
					fmt.Fprint(w, tc.status)
					return
				}
				if r.RemoteAddr != peer {
					t.Error("did not reuse HTTP connection")
				}
				if r.Method == "POST" && r.URL.Path == "/session" {
					creates.Add(1)
					body, err := io.ReadAll(r.Body)
					if err != nil || string(body) != `{"capabilities":{"alwaysMatch":{"bundleId":"dev.demo"}}}` {
						t.Error(string(body), err)
					}
					if tc.id == "" {
						w.WriteHeader(400)
					}
					fmt.Fprint(w, tc.reply)
					return
				}
				want := "/wda/tap/0"
				if tc.id != "" {
					want = "/session/" + tc.id + want
				}
				if r.URL.Path != want {
					t.Error(r.URL.Path)
				}
				fmt.Fprint(w, `{"value":null}`)
			}))
			defer server.Close()
			w := &WDAClient{BaseURL: server.URL, BundleID: "dev.demo"}
			var group sync.WaitGroup
			for range 12 {
				group.Go(func() {
					if err := w.EnsureSession(t.Context(), w.BundleID); err != nil {
						t.Error(err)
					}
				})
			}
			group.Wait()
			if err := w.tap(t.Context(), 3, 5); err != nil {
				t.Fatal(err)
			}
			if statuses.Load() != 1 || creates.Load() > 1 || (creates.Load() == 1) != (tc.reply != "") || w.SessionID != tc.id {
				t.Fatal(statuses.Load(), creates.Load(), w.SessionID)
			}
		})
	}
}

func TestWDAExpiredSessionDoesNotReplayTap(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/session/old/wda/tap/0":
			w.WriteHeader(404)
			fmt.Fprint(w, `{"value":{"error":"invalid session id"}}`)
		case "/status":
			fmt.Fprint(w, `{"sessionId":"next","value":{"ready":true}}`)
		case "/session/next/wda/tap/0":
			fmt.Fprint(w, `{"value":null}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	w := WDAClient{BaseURL: server.URL, SessionID: "old", BundleID: "dev.demo"}
	if err := w.tap(t.Context(), 1, 2); err == nil || requests.Load() != 1 {
		t.Fatal(err, requests.Load())
	}
	if err := w.tap(t.Context(), 3, 4); err != nil || requests.Load() != 3 {
		t.Fatal(err, requests.Load())
	}
}

func TestSimulatorLaunchWithoutWDA(t *testing.T) {
	s := Simulator{UDID: "sim", AppID: "org.default"}
	for _, tc := range []struct{ text, name, want, pid string }{
		{"", "", "org.default", "42"},
		{"org.positional", "", "org.positional", "43"},
		{"", "org.named", "org.named", "44"},
		{"org.positional", "org.named", "org.positional", "45"},
	} {
		calls := 0
		s.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
			calls++
			if bin != "xcrun" || strings.Join(args, " ") != "simctl launch sim "+tc.want {
				t.Fatal(bin, args)
			}
			return []byte(tc.want + ": " + tc.pid), nil
		}
		r, err := s.PerformAction(t.Context(), 1, p.ActionRequest{Kind: p.ActionLaunch, Text: tc.text, Target: p.Selector{Name: tc.name}})
		if err != nil || r.Status != p.ExecApplied || calls != 1 || s.pid.Load() != 42 {
			t.Fatal(tc, r, err, calls, s.pid.Load())
		}
	}
}

func TestWaitForWDAReportsLastError(t *testing.T) {
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"value":{"ready":false}}`)
	}))
	defer busy.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	for _, tc := range []struct{ url, want string }{
		{busy.URL, `last error: /status replied {"ready":false} without ready=true`},
		{closed.URL, "last error: Get \"" + closed.URL + "/status\""},
		{other.URL, `last error: WDA GET /status: 404 Not Found, not a WebDriverAgent reply: "404 page not found\n"`},
		{"http://localhost:8100", `last error: WebDriverAgent URL "http://localhost:8100": expected http://127.0.0.1:<port>`},
	} {
		s := Simulator{WDA: &WDAClient{BaseURL: tc.url}}
		if err := s.WaitForWDA(t.Context()); err != nil {
			t.Fatal("checked WDA before the app was launched:", err)
		}
		s.pid.Store(42)
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		err := s.WaitForWDA(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		for _, part := range []string{"WebDriverAgent at " + tc.url + " not ready after 500ms", tc.want, "hint: check that CLIVM_IOS_WDA_URL", "(pid 42)"} {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("missing %q in %v", part, err)
			}
		}
	}
}

// screenshots fakes simctl for a 3x device with 300x600 pixel screenshots.
func screenshots(shots *atomic.Int32) Runner {
	return func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[1] == "launch" {
			return []byte("app: 42"), nil
		}
		shots.Add(1)
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 300, 600))); err != nil {
			return nil, err
		}
		return nil, os.WriteFile(args[len(args)-1], buf.Bytes(), 0600)
	}
}

// sourceReply is a WebDriverAgent source whose root has the given attributes.
func sourceReply(w io.Writer, root string) {
	json.NewEncoder(w).Encode(map[string]string{"value": `<?xml version="1.0"?><XCUIElementTypeApplication name="app" ` + root + `><XCUIElementTypeButton width="9999" height="9999"/></XCUIElementTypeApplication>`})
}

// A 3x device: 300x600 pixel screenshots, a 100x200 point WebDriverAgent root.
func TestRemoteInputUsesScreenScale(t *testing.T) {
	for _, tc := range []struct{ name, root, want string }{
		{"portrait", `width="100" height="200"`, ""},
		{"landscape", `width="200.0" height="100.0"`, ""},
		{"split view", `width="100" height="100"`, "100x100 point root does not match the 300x600 pixel screenshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sources atomic.Int32
			calls := make(chan string, 10)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI == "/source?format=xml" {
					sources.Add(1)
					sourceReply(w, tc.root)
					return
				}
				body, _ := io.ReadAll(r.Body)
				calls <- r.RequestURI + " " + string(body)
				fmt.Fprint(w, `{"value":null}`)
			}))
			defer server.Close()
			var shots atomic.Int32
			s := Simulator{UDID: "sim", WDA: &WDAClient{BaseURL: server.URL}, Run: screenshots(&shots)}
			// The first frame already has the scale that remote input uses.
			scale := 3.0
			if tc.want != "" {
				scale = 1
			}
			if frame, err := s.CaptureFrame(t.Context(), 1); err != nil || frame.Scale != scale || sources.Load() != 1 {
				t.Fatal("first frame:", frame, err, sources.Load())
			}
			for _, ev := range []p.RemoteInputEvent{{Kind: "tap", X: 150, Y: 300}, {Kind: "wheel", X: 150, Y: 300, DeltaY: 150}} {
				err := s.InjectRemoteInput(t.Context(), ev)
				if tc.want != "" {
					// Remote input derives the scale again rather than tap with 1.
					if err == nil || !strings.Contains(err.Error(), tc.want) || len(calls) > 0 || sources.Load() != 2 {
						t.Fatal(err, len(calls), sources.Load())
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			for _, want := range []string{`/wda/tap/0 {"x":50,"y":100}`, `/wda/dragfromtoforduration {"duration":0.35,"fromX":50,"fromY":100,"toX":50,"toY":50}`} {
				if got := <-calls; got != want {
					t.Fatalf("got %s, want %s", got, want)
				}
			}
			frame, err := s.CaptureFrame(t.Context(), 1)
			if err != nil || frame.Scale != 3 || sources.Load() != 1 || shots.Load() != 2 {
				t.Fatal(frame, err, sources.Load(), shots.Load())
			}
		})
	}
}

func TestFrameScaleProbe(t *testing.T) {
	t.Run("no session", func(t *testing.T) {
		// Negotiating a session with a bundle ID could launch the app.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method+" "+r.RequestURI != "GET /source?format=xml" {
				t.Error("unexpected request", r.Method, r.RequestURI)
			}
			sourceReply(w, `width="100" height="200"`)
		}))
		defer server.Close()
		var shots atomic.Int32
		s := Simulator{UDID: "sim", AppID: "app", WDA: &WDAClient{BaseURL: server.URL, BundleID: "app"}, Run: screenshots(&shots)}
		if frame, err := s.CaptureFrame(t.Context(), 1); err != nil || frame.Scale != 3 || s.WDA.SessionID != "" {
			t.Fatal(frame, err, s.WDA.SessionID)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		closed := httptest.NewServer(http.NotFoundHandler())
		closed.Close()
		var shots atomic.Int32
		s := Simulator{UDID: "sim", WDA: &WDAClient{BaseURL: closed.URL}, Run: screenshots(&shots)}
		// Capturing itself takes a while on a busy host, so look at the
		// quickest frame: none may wait for a probe that failed at once.
		quickest := time.Hour
		for range 3 {
			start := time.Now()
			if frame, err := s.CaptureFrame(t.Context(), 1); err != nil || frame.Scale != 1 {
				t.Fatal(frame, err)
			}
			quickest = min(quickest, time.Since(start))
		}
		s.scaleMu.Lock()
		backoff := s.scaleBackoff
		s.scaleMu.Unlock()
		if quickest >= scaleProbeWait || backoff == 0 {
			t.Fatal("quickest frame took", quickest, "backoff", backoff)
		}
	})
	t.Run("hung", func(t *testing.T) {
		var sources atomic.Int32
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sources.Add(1)
			<-release
			sourceReply(w, `width="100" height="200"`)
		}))
		defer server.Close()
		var shots atomic.Int32
		s := Simulator{UDID: "sim", WDA: &WDAClient{BaseURL: server.URL}, Run: screenshots(&shots)}
		start := time.Now()
		for range 3 {
			if frame, err := s.CaptureFrame(t.Context(), 1); err != nil || frame.Scale != 1 {
				t.Fatal(frame, err)
			}
		}
		// Only the first frame waits, and the probe stays in flight.
		if elapsed := time.Since(start); elapsed > scaleProbeWait+time.Second || sources.Load() != 1 {
			t.Fatal(elapsed, sources.Load())
		}
		close(release)
		for deadline := time.Now().Add(5 * time.Second); s.knownScale() == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("probe did not finish in the background")
			}
		}
		if frame, err := s.CaptureFrame(t.Context(), 1); err != nil || frame.Scale != 3 || sources.Load() != 1 {
			t.Fatal(frame, err, sources.Load())
		}
	})
	t.Run("retry after launch", func(t *testing.T) {
		var sources atomic.Int32
		var ready atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sources.Add(1)
			if !ready.Load() {
				// The in-app bridge before its window exists.
				w.WriteHeader(400)
				fmt.Fprint(w, `{"status":1,"value":"unavailable"}`)
				return
			}
			sourceReply(w, `width="100" height="200"`)
		}))
		defer server.Close()
		var shots atomic.Int32
		s := Simulator{UDID: "sim", AppID: "app", WDA: &WDAClient{BaseURL: server.URL}, Run: screenshots(&shots)}
		for range 2 {
			if frame, err := s.CaptureFrame(t.Context(), 1); err != nil || frame.Scale != 1 || sources.Load() != 1 {
				t.Fatal("probed again during backoff:", frame, err, sources.Load())
			}
		}
		ready.Store(true)
		if _, err := s.LaunchApp(t.Context(), "app"); err != nil {
			t.Fatal(err)
		}
		if frame, err := s.CaptureFrame(t.Context(), 1); err != nil || frame.Scale != 3 || sources.Load() != 2 {
			t.Fatal(frame, err, sources.Load())
		}
	})
	t.Run("configured", func(t *testing.T) {
		var shots atomic.Int32
		s := Simulator{UDID: "sim", WDA: &WDAClient{BaseURL: "http://127.0.0.1:1", Scale: 2}, Run: screenshots(&shots)}
		if frame, err := s.CaptureFrame(t.Context(), 1); err != nil || frame.Scale != 2 {
			t.Fatal(frame, err)
		}
		s = Simulator{UDID: "sim", Run: screenshots(&shots)}
		if frame, err := s.CaptureFrame(t.Context(), 1); err != nil || frame.Scale != 1 {
			t.Fatal(frame, err)
		}
	})
}
