package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"clivm/internal/adapters/apple"
	"clivm/internal/adapters/windows"
	p "clivm/internal/protocol"
	"clivm/sdk/app-bridge/goclient"
)

const demo = "clivm.demo"

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func start(t *testing.T, path string) (*windows.Client, apple.GuestBridge) {
	t.Helper()
	a, err := newApp(path)
	check(t, err)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	check(t, err)
	done := make(chan error, 1)
	go func() { done <- a.serve(l) }()
	t.Cleanup(func() {
		l.Close()
		if err := <-done; !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
	})
	addr := l.Addr().String()
	return &windows.Client{Address: addr}, apple.GuestBridge{Dial: func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
	}}
}

func adapter(c *windows.Client) *windows.WindowsAdapter {
	return windows.NewWindowsAdapter(c, p.EnvironmentRecipe{AppID: demo, StateRoots: map[string]string{"demo": `%LOCALAPPDATA%\Demo`}})
}

func TestWindowsAdapter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "state.json")
	c, _ := start(t, path)
	ctx := t.Context()
	a := adapter(c)
	ms, graphics, err := windows.ProbeGuest(ctx, c.Address)
	check(t, err)
	if !graphics || time.Since(time.UnixMilli(ms)).Abs() > 3*time.Second {
		t.Fatalf("probe: %d %v", ms, graphics)
	}
	pid, err := a.LaunchApp(ctx, demo)
	check(t, err)
	group, err := a.ProcessGroup(ctx, demo)
	check(t, err)
	if group.AppID != demo || pid != os.Getpid() || len(group.Members) != 1 || !group.Members[0].Running || group.Members[0].PID != pid {
		t.Fatal(group)
	}
	roots, err := a.StateRoots(ctx, demo)
	check(t, err)
	if len(roots) != 1 || roots[0].RealPath != filepath.Dir(path) {
		t.Fatal(roots)
	}
	var clock p.ClockResponse
	check(t, c.Call(ctx, "clock", object{"operation": "freeze", "freeze_at": "2025-03-01T00:00:00Z"}, &clock))
	read := func(id string) p.UINode {
		t.Helper()
		snap, err := a.InspectUI(ctx, 7, p.UIQuery{})
		check(t, err)
		for _, n := range snap.Nodes {
			if n.TestID == id && strings.HasPrefix(n.Ref, "@e") && n.Enabled && n.Bounds.W > 0 && n.Bounds.H > 0 {
				return n
			}
		}
		t.Fatalf("missing %s in %+v", id, snap)
		return p.UINode{}
	}
	act := func(r p.ActionRequest) {
		t.Helper()
		report, err := a.PerformAction(ctx, 7, r)
		check(t, err)
		if report.Status != p.ExecApplied {
			t.Fatal(report)
		}
	}
	if title := read("title"); !strings.Contains(title.Name, path) {
		t.Fatal(title)
	}
	if read("clock_label").Value != "2025-03-01T00:00:00Z" {
		t.Fatal("wrong clock")
	}
	field := read("name_input")
	act(p.ActionRequest{Kind: p.ActionType, Text: "Ada", Target: p.Selector{Ref: field.Ref}})
	check(t, a.InjectRemoteInput(ctx, p.RemoteInputEvent{Kind: "text", Text: "!"}))
	act(p.ActionRequest{Kind: p.ActionKey, Key: "Backspace"})
	if n := read("name_input"); n.Value != "Ada" || !n.Focused {
		t.Fatal(n)
	}
	act(p.ActionRequest{Kind: p.ActionSwipe, From: &p.Rect{X: 1, Y: 3}, To: &p.Rect{X: 20, Y: 400}})
	act(p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "submit_btn"}})
	if n := read("status_label"); n.Name != "Saving..." {
		t.Fatal(n)
	}
	time.Sleep(90 * time.Millisecond)
	if n := read("status_label"); n.Name != "Submitted: Ada" || n.Value != "1" {
		t.Fatal(n)
	}
	b, err := a.ReadState(ctx, "demo", "state.json")
	check(t, err)
	var disk state
	check(t, json.Unmarshal(b, &disk))
	if disk != (state{"Ada", "Ada", 1}) {
		t.Fatal(disk)
	}
	if err := c.Call(ctx, "read", object{"relative": "../state.json"}, nil); err == nil {
		t.Fatal("accepted arbitrary file")
	}
	events, cursor, err := a.DrainOSEvents(ctx, 7, 3)
	check(t, err)
	if len(events) != 0 || cursor != 3 {
		t.Fatal(events, cursor)
	}
	first, err := a.CaptureFrame(ctx, 7)
	check(t, err)
	second, err := a.CaptureFrame(ctx, 7)
	check(t, err)
	if first.Width != 800 || first.Height != 480 || first.Format != "png" || first.Epoch != 7 || bytes.Equal(first.Data, second.Data) {
		t.Fatal("static or invalid frame")
	}
	img1, err := png.Decode(bytes.NewReader(first.Data))
	check(t, err)
	img2, err := png.Decode(bytes.NewReader(second.Data))
	check(t, err)
	changed := false
	for x := 0; x < 800; x++ {
		if img1.At(x, 475) != img2.At(x, 475) {
			changed = true
		}
	}
	if !changed {
		t.Fatal("canary did not move with clock frozen")
	}
	check(t, a.StopApp(ctx, demo))
	group, err = a.ProcessGroup(ctx, demo)
	check(t, err)
	if group.Members[0].Running {
		t.Fatal("still running")
	}
	restarted, _ := start(t, path)
	a = adapter(restarted)
	if n := read("status_label"); n.Name != "Submitted: Ada" {
		t.Fatal(n)
	}
	act(p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "reset_btn"}})
	if n := read("name_input"); n.Value != "" {
		t.Fatal(n)
	}
	b, err = a.ReadState(ctx, "demo", "state.json")
	check(t, err)
	check(t, json.Unmarshal(b, &disk))
	if disk != (state{}) {
		t.Fatal(disk)
	}
}

func TestAppleAndAppBridge(t *testing.T) {
	c, g := start(t, filepath.Join(t.TempDir(), "state.json"))
	ctx := t.Context()
	a := apple.NewMacOSGuestAdapter(g, demo)
	d, err := a.DeployApp(ctx, "", p.DeployClean)
	check(t, err)
	pid, err := a.LaunchApp(ctx, demo)
	check(t, err)
	if d.PID != pid || pid <= 0 {
		t.Fatal(d, pid)
	}
	group, err := a.ProcessGroup(ctx, demo)
	check(t, err)
	if group.AppID != demo || group.Members[0].PID != pid {
		t.Fatal(group)
	}
	tree, err := a.InspectUI(ctx, 5, p.UIQuery{})
	check(t, err)
	if len(tree.Nodes) != 7 || tree.Nodes[2].Name != "Name" || tree.Nodes[2].Bounds.W != 720 {
		t.Fatal(tree)
	}
	report, err := a.PerformAction(ctx, 5, p.ActionRequest{Kind: p.ActionType, Target: p.Selector{Ref: tree.Nodes[2].Ref}, Text: "Grace"})
	check(t, err)
	if report.Status != p.ExecApplied {
		t.Fatal(report)
	}
	check(t, a.InjectRemoteInput(ctx, p.RemoteInputEvent{Kind: "tap", X: 120, Y: 256}))
	var saved state
	check(t, g.Call(ctx, "GET", "/state", nil, &saved))
	if saved.Submitted != "Grace" || saved.Count != 1 {
		t.Fatal(saved)
	}
	frame, err := a.CaptureFrame(ctx, 5)
	check(t, err)
	if frame.FrameID == 0 || frame.Width != 800 || frame.Captured.IsZero() {
		t.Fatal("invalid frame metadata")
	}
	_, err = png.Decode(bytes.NewReader(frame.Data))
	check(t, err)
	roots, err := a.StateRoots(ctx, demo)
	check(t, err)
	if len(roots) != 1 || roots[0].Status != p.CapAvailable {
		t.Fatal(roots)
	}
	_, cursor, err := a.DrainOSEvents(ctx, 5, 4)
	check(t, err)
	if cursor != 4 {
		t.Fatal(cursor)
	}
	bridge := goclient.New("http://" + c.Address)
	if !bridge.Available(ctx) {
		t.Fatal("missing bridge")
	}
	at := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	check(t, bridge.FreezeClock(ctx, at))
	now, err := bridge.AdvanceClock(ctx, 2*time.Second)
	check(t, err)
	if !now.Equal(at.Add(2 * time.Second)) {
		t.Fatal(now)
	}
	var snapshot p.UISnapshot
	check(t, g.Call(ctx, "GET", "/ui_tree", nil, &snapshot))
	if snapshot.Nodes[5].Value != now.Format(time.RFC3339) {
		t.Fatal(snapshot)
	}
	check(t, g.Call(ctx, "POST", "/back", nil, nil))
	check(t, g.Call(ctx, "POST", "/reset_app", nil, nil))
	check(t, g.Call(ctx, "GET", "/state", nil, &saved))
	if saved != (state{}) {
		t.Fatal(saved)
	}
	check(t, a.StopApp(ctx, demo))
}

func TestMixedConnections(t *testing.T) {
	c, g := start(t, filepath.Join(t.TempDir(), "state.json"))
	ctx := t.Context()
	idle, err := net.Dial("tcp", c.Address)
	check(t, err)
	defer idle.Close()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := g.InjectRemoteInput(ctx, p.RemoteInputEvent{Kind: "text", Text: "x"}); err != nil {
				t.Error(err)
			}
			if err := c.Call(ctx, "input", object{"remote": p.RemoteInputEvent{Kind: "key", Key: "Enter"}}, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var s state
	check(t, g.Call(ctx, "GET", "/state", nil, &s))
	if s.Count != 8 || s.Submitted != "xxxxxxxx" {
		t.Fatal(s)
	}
	res, err := http.Get("http://" + c.Address + "/screenshot")
	check(t, err)
	defer res.Body.Close()
	if res.Header.Get("Content-Type") != "image/png" {
		t.Fatal(res.Header)
	}
	_, err = png.Decode(res.Body)
	check(t, err)
	var rpc *windows.RPCError
	if err := c.Call(ctx, "unknown", nil, nil); !errors.As(err, &rpc) || rpc.Code != -32601 {
		t.Fatal(err)
	}
}

func TestDiskErrorsAreVisible(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	path := filepath.Join(dir, "state.json")
	c, g := start(t, path)
	ctx := t.Context()
	check(t, os.Rename(dir, dir+".offline"))
	if err := c.Call(ctx, "key", object{"key": "Enter"}, nil); err == nil {
		t.Fatal("submission succeeded without the data disk")
	}
	var snapshot p.UISnapshot
	check(t, g.Call(ctx, "GET", "/snapshot", nil, &snapshot))
	if snapshot.Nodes[4].Value != "0" {
		t.Fatal("failed submission advanced the UI counter")
	}
	check(t, os.Mkdir(dir, 0700))
	check(t, os.WriteFile(path, []byte("{invalid"), 0600))
	if _, err := newApp(path); err == nil {
		t.Fatal("silently replaced corrupt disk state")
	}
}

func TestDemoActions(t *testing.T) {
	c, g := start(t, filepath.Join(t.TempDir(), "state.json"))
	ctx := t.Context()
	check(t, c.Call(ctx, "type", object{"text": "Lin"}, nil))
	check(t, c.Call(ctx, "tap", object{"target": object{"test_id": "submit_btn"}}, nil))
	var log struct{ Logs []string }
	check(t, g.Call(ctx, "GET", "/logs", nil, &log))
	if len(log.Logs) != 2 || !strings.HasSuffix(log.Logs[1], " tap") {
		t.Fatal(log)
	}
	check(t, c.Call(ctx, "stop", nil, nil))
	if err := g.Call(ctx, "POST", "/type", object{"text": "x"}, nil); err == nil {
		t.Fatal("stopped app accepted input")
	}
	check(t, g.Call(ctx, "POST", "/launch_app", nil, nil))
	check(t, g.Call(ctx, "POST", "/install_app", nil, nil))
	var disk state
	check(t, g.Call(ctx, "GET", "/state", nil, &disk))
	if disk != (state{}) {
		t.Fatal(disk)
	}
}
