package windows

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"clivm/internal/protocol"
)

type rpcRequest struct {
	JSONRPC string
	ID      uint64
	Method  string
	Params  json.RawMessage
}

func helper(t *testing.T, dispatch func(rpcRequest) (any, *RPCError)) *Client {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			var req rpcRequest
			if err = json.NewDecoder(conn).Decode(&req); err != nil {
				t.Error(err)
				conn.Close()
				return
			}
			if req.JSONRPC != "2.0" || req.ID == 0 {
				t.Errorf("invalid request %+v", req)
			}
			result, rpcErr := dispatch(req)
			reply := map[string]any{"id": req.ID, "jsonrpc": "2.0"}
			if rpcErr != nil {
				reply["error"] = rpcErr
			} else {
				reply["result"] = result
			}
			if err = json.NewEncoder(conn).Encode(reply); err != nil {
				t.Error(err)
			}
			conn.Close()
		}
	}()
	t.Cleanup(func() { l.Close(); <-done })
	return &Client{Address: l.Addr().String()}
}
func TestSecureDesktopAndStaleHandles(t *testing.T) {
	var mode, inputs atomic.Int32
	client := helper(t, func(req rpcRequest) (any, *RPCError) {
		switch req.Method {
		case "uia":
			if mode.Load() == 1 {
				return nil, &RPCError{-32001, "Winlogon"}
			}
			name := "Save"
			if mode.Load() == 2 {
				name = "Delete"
			}
			return protocol.UISnapshot{FocusedWindow: "123", Nodes: []protocol.UINode{{Role: "Window", Children: []protocol.UINode{{Role: "Button", Name: name, Interactive: true, Enabled: true, Bounds: protocol.Rect{X: 10, Y: 20, W: 40, H: 80}}}}}}, nil
		case "input":
			inputs.Add(1)
			var params struct {
				Action protocol.ActionRequest
				Window string
			}
			if err := json.Unmarshal(req.Params, &params); err != nil || params.Window != "123" || params.Action.From == nil || params.Action.From.X != 30 || params.Action.From.Y != 60 {
				t.Error(string(req.Params), err)
			}
			if mode.Load() == 3 {
				return nil, &RPCError{-32001, "UAC"}
			}
			return true, nil
		default:
			t.Error(req.Method)
			return nil, nil
		}
	})
	a := NewWindowsAdapter(client, protocol.EnvironmentRecipe{AppID: "demo"})
	ctx := t.Context()
	s, err := a.InspectUI(ctx, 3, protocol.UIQuery{Interactive: true})
	if err != nil || s.TotalNodes != 2 || s.ReturnedNodes != 1 || s.Nodes[0].Ref != "@e2" || s.Nodes[0].WindowID != "123" {
		t.Fatal(s, err)
	}
	r := protocol.ActionRequest{Kind: protocol.ActionTap, Target: protocol.Selector{Ref: "@e2"}}
	for _, tc := range []struct {
		mode   int32
		status protocol.ExecutionStatus
	}{{0, protocol.ExecApplied}, {3, protocol.ExecBlocked}, {2, protocol.ExecStaleRef}, {1, protocol.ExecBlocked}} {
		mode.Store(tc.mode)
		rep, err := a.PerformAction(ctx, 3, r)
		if err != nil || rep.Status != tc.status {
			t.Fatal(rep, err)
		}
	}
	s, err = a.InspectUI(ctx, 3, protocol.UIQuery{})
	if err != nil || s.SystemModal == nil || s.SystemModal.Status != protocol.OverlayBlockingInaccessible || inputs.Load() != 2 {
		t.Fatal(s, err, inputs.Load())
	}
}

func TestGestureFromSelector(t *testing.T) {
	for _, kind := range []protocol.ActionKind{protocol.ActionScroll, protocol.ActionSwipe} {
		t.Run(string(kind), func(t *testing.T) {
			var inputs atomic.Int32
			to := protocol.Rect{X: 200, Y: 100}
			client := helper(t, func(req rpcRequest) (any, *RPCError) {
				switch req.Method {
				case "uia":
					return protocol.UISnapshot{Nodes: []protocol.UINode{{
						Name: "List", Enabled: true, Bounds: protocol.Rect{X: 10, Y: 20, W: 40, H: 80},
					}}}, nil
				case "input":
					inputs.Add(1)
					var params struct{ Action protocol.ActionRequest }
					if err := json.Unmarshal(req.Params, &params); err != nil {
						t.Error(err)
					}
					a := params.Action
					if a.Kind != kind || a.From == nil || *a.From != (protocol.Rect{X: 30, Y: 60}) || a.To == nil || *a.To != to {
						t.Errorf("unexpected gesture: %s", req.Params)
					}
					return true, nil
				default:
					t.Error(req.Method)
					return nil, nil
				}
			})
			adapter := NewWindowsAdapter(client, protocol.EnvironmentRecipe{AppID: "demo"})
			r := protocol.ActionRequest{Kind: kind, Target: protocol.Selector{Name: "List"}, To: &to}
			if rep, err := adapter.PerformAction(t.Context(), 1, r); err != nil || rep.Status != protocol.ExecApplied {
				t.Fatal(rep, err)
			}
			r.To = nil
			if _, err := adapter.PerformAction(t.Context(), 1, r); err == nil || inputs.Load() != 1 {
				t.Fatalf("missing destination: err=%v inputs=%d", err, inputs.Load())
			}
		})
	}
}

func TestWindowsProbes(t *testing.T) {
	var b bytes.Buffer
	png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 5)))
	c := helper(t, func(req rpcRequest) (any, *RPCError) {
		switch req.Method {
		case "wer":
			return []map[string]any{{"cursor": 3, "path": "demo.exe.123.dmp", "timestamp": time.Now()}}, nil
		case "probe":
			return map[string]any{"unix_ms": 111, "graphics_ok": true}, nil
		case "root":
			return "C:/Users/Tester/AppData/Local/Demo", nil
		case "read":
			return []byte("hello"), nil
		case "dxgi":
			return b.Bytes(), nil
		default:
			t.Error(req.Method)
			return nil, nil
		}
	})
	a := NewWindowsAdapter(c, protocol.EnvironmentRecipe{AppID: "demo", StateRoots: map[string]string{"@local": "%LOCALAPPDATA%/Demo", "@prefs": "%APPDATA%\\Demo", "@bad": "%APPDATA%/../Windows"}})
	ctx := t.Context()
	roots, err := a.StateRoots(ctx, "demo")
	if err != nil || len(roots) != 3 || roots[0].Status != protocol.CapDenied || roots[1].Access != "ro" || roots[2].Access != "ro" {
		t.Fatal(roots, err)
	}
	for _, path := range []string{"../file", "C:\\file", "/file", "a/.. /file", "\\\\share", "x:stream"} {
		if _, err = a.ReadState(ctx, "@prefs", path); err == nil {
			t.Fatal(path)
		}
	}
	data, err := a.ReadState(ctx, "@prefs", "folder/file")
	if err != nil || string(data) != "hello" {
		t.Fatal(string(data), err)
	}
	frame, err := a.CaptureFrame(ctx, 7)
	if err != nil || frame.Width != 4 || frame.Height != 5 || frame.Epoch != 7 {
		t.Fatal(frame, err)
	}
	events, n, err := a.DrainOSEvents(ctx, 7, 0)
	if err != nil || n != 3 || len(events) != 1 || events[0].Epoch != 7 || events[0].EvidenceRef != "demo.exe.123.dmp" {
		t.Fatal(events, err)
	}
	unix, ok, err := a.Probe(ctx, c.Address)
	if err != nil || !ok || unix != 111 {
		t.Fatal(unix, ok, err)
	}
}

// SyncGuestClock sends the host time and returns the offset the helper applied.
func TestSyncGuestClock(t *testing.T) {
	c := helper(t, func(req rpcRequest) (any, *RPCError) {
		var p struct {
			UnixMS int64 `json:"unix_ms"`
		}
		if req.Method != "clock" || json.Unmarshal(req.Params, &p) != nil || time.Since(time.UnixMilli(p.UnixMS)).Abs() > time.Second {
			t.Errorf("%s %s", req.Method, req.Params)
		}
		return map[string]any{"offset_ms": 640}, nil
	})
	if offset, err := SyncGuestClock(t.Context(), c.Address); err != nil || offset != 640 {
		t.Fatal(offset, err)
	}
}

// Any answer shows that the guest is up, also that of a helper without the
// method.
func TestReachGuest(t *testing.T) {
	var refuse *RPCError
	c := helper(t, func(req rpcRequest) (any, *RPCError) {
		if req.Method != "version" {
			t.Error(req.Method)
		}
		return map[string]any{}, refuse
	})
	for range 2 {
		if err := ReachGuest(t.Context(), c.Address); err != nil {
			t.Fatal(err)
		}
		refuse = &RPCError{Code: -32601, Message: "Unknown method"}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ReachGuest(ctx, c.Address); err == nil {
		t.Fatal("reached a guest after the end")
	}
}

// A target the engine resolved stays valid when the tree then changes
// elsewhere: the adapter finds the same element by its fingerprint, and
// only a unique one.
func TestTargetAfterUnrelatedChange(t *testing.T) {
	var reads, twins atomic.Int32
	client := helper(t, func(req rpcRequest) (any, *RPCError) {
		switch req.Method {
		case "uia":
			save := protocol.UINode{Role: "Button", Name: "Save", Interactive: true, Enabled: true, Bounds: protocol.Rect{X: 10, Y: 20, W: 40, H: 80}}
			children := []protocol.UINode{save}
			if reads.Add(1)%2 == 0 {
				children = append(children, protocol.UINode{Role: "Text", Name: "12:01"})
			}
			if twins.Load() == 1 {
				children = append(children, save)
			}
			return protocol.UISnapshot{FocusedWindow: "123", Nodes: []protocol.UINode{{Role: "Window", Children: children}}}, nil
		case "input":
			return true, nil
		default:
			t.Error(req.Method)
			return nil, nil
		}
	})
	a := NewWindowsAdapter(client, protocol.EnvironmentRecipe{AppID: "demo"})
	ctx := t.Context()
	fp := protocol.NodeFingerprint{Role: "Button", Label: "Save"}
	for _, tc := range []struct {
		twins  int32
		status protocol.ExecutionStatus
	}{{0, protocol.ExecApplied}, {1, protocol.ExecStaleRef}} {
		twins.Store(tc.twins)
		reads.Store(0)
		if _, err := a.InspectUI(ctx, 3, protocol.UIQuery{}); err != nil {
			t.Fatal(err)
		}
		rep, err := a.PerformAction(ctx, 3, protocol.ActionRequest{Kind: protocol.ActionTap, Target: protocol.Selector{Ref: "@e2", Fingerprint: &fp}})
		if err != nil || rep.Status != tc.status {
			t.Fatal(tc, rep, err)
		}
	}
}

func TestWindowsEqualCursorDumps(t *testing.T) {
	at := time.Unix(1700000000, 0)
	c := helper(t, func(req rpcRequest) (any, *RPCError) {
		if req.Method != "wer" {
			t.Error(req.Method)
		}
		return []map[string]any{
			{"cursor": 5, "path": "demo.exe.1.dmp", "timestamp": at},
			{"cursor": 5, "path": "demo.exe.2.dmp", "timestamp": at},
		}, nil
	})
	a := NewWindowsAdapter(c, protocol.EnvironmentRecipe{AppID: "demo"})
	events, next, err := a.DrainOSEvents(t.Context(), 1, 0)
	if err != nil || next != 5 || len(events) != 2 || events[0].EvidenceRef != "demo.exe.1.dmp" || events[1].EvidenceRef != "demo.exe.2.dmp" {
		t.Fatal(events, next, err)
	}
	if events, next, err = a.DrainOSEvents(t.Context(), 1, next); err != nil || len(events) != 0 || next != 5 {
		t.Fatal(events, next, err)
	}
}
