package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"clivm/internal/adapters/apple"
	"clivm/internal/adapters/windows"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

func labServer(t *testing.T, profile string) (*windows.Client, apple.GuestBridge, string) {
	t.Helper()
	_, c, g, path := labApp(t, profile)
	return c, g, path
}

// labApp is labServer that also returns the app behind it.
func labApp(t *testing.T, profile string) (*app, *windows.Client, apple.GuestBridge, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	a, err := newApp(path, profile)
	check(t, err)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	check(t, err)
	done := make(chan error, 1)
	go func() { done <- a.serve(listener) }()
	t.Cleanup(func() { listener.Close(); <-done })
	addr := listener.Addr().String()
	return a, &windows.Client{Address: addr}, apple.GuestBridge{Dial: func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
	}}, path
}

func TestProfiles(t *testing.T) {
	if guestProfile("", "") != "desktop" || guestProfile("", "console=ttyAMA0 clivm.profile=mobile") != "mobile" || guestProfile("desktop", "clivm.profile=mobile") != "desktop" {
		t.Fatal("profile precedence")
	}
	if _, err := newApp(filepath.Join(t.TempDir(), "state"), "other"); err == nil {
		t.Fatal("invalid profile accepted")
	}
}

func TestVerifyLabProtocols(t *testing.T) {
	for profile, size := range map[string]image.Point{"desktop": image.Pt(1024, 640), "mobile": image.Pt(432, 864)} {
		t.Run(profile, func(t *testing.T) {
			c, g, path := labServer(t, profile)
			win := adapter(c)
			mac := apple.NewMacOSGuestAdapter(g, demo)
			ctx := t.Context()
			var barrier providers.BarrierReport
			check(t, g.Call(ctx, "POST", "/barrier", nil, &barrier))
			if !barrier.ChannelOK || !barrier.NetworkResetOK || !barrier.GraphicsCanaryOK {
				t.Fatal(barrier)
			}
			d, err := mac.DeployApp(ctx, "", p.DeployClean)
			check(t, err)
			pid, err := mac.LaunchApp(ctx, demo)
			check(t, err)
			if d.PID != 4242 || pid != 4242 {
				t.Fatal(d, pid)
			}
			for _, device := range []interface {
				CaptureFrame(context.Context, uint64) (*p.FramePacket, error)
			}{win, mac} {
				f, err := device.CaptureFrame(ctx, 17)
				check(t, err)
				config, err := png.DecodeConfig(bytes.NewReader(f.Data))
				check(t, err)
				if f.Epoch != 17 || f.Format != "png" || f.Scale != 1 || image.Pt(f.Width, f.Height) != size || image.Pt(config.Width, config.Height) != size {
					t.Fatal("frame mismatch")
				}
			}
			tree, err := win.InspectUI(ctx, 17, p.UIQuery{})
			check(t, err)
			var list p.Rect
			for _, n := range tree.Nodes {
				if n.TestID == "scroll_list" {
					list = n.Bounds
				}
				if n.TestID == "item_12" {
					t.Fatal("hidden item in tree")
				}
			}
			act := func(kind p.ActionKind, id, text string) {
				t.Helper()
				result, err := win.PerformAction(ctx, 17, p.ActionRequest{Kind: kind, Target: p.Selector{TestID: id}, Text: text})
				check(t, err)
				if result.Status != p.ExecApplied {
					t.Fatal(result)
				}
			}
			act(p.ActionTap, "btn_inc1", "")
			act(p.ActionType, "input_task", "First task")
			act(p.ActionTap, "btn_submit", "")
			ax, err := mac.InspectUI(ctx, 17, p.UIQuery{})
			check(t, err)
			for _, n := range ax.Nodes {
				if strings.Contains(n.Name, "[btn_inc5]") {
					rep, err := mac.PerformAction(ctx, 17, p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Name: n.Name, Ref: n.Ref}})
					check(t, err)
					if rep.Status != p.ExecApplied || rep.InputMethod != p.InputAccessibility {
						t.Fatal(rep)
					}
				}
			}
			check(t, g.InjectRemoteInput(ctx, p.RemoteInputEvent{Kind: "text", Text: "Second task"}))
			check(t, win.InjectRemoteInput(ctx, p.RemoteInputEvent{Kind: "key", Key: "Enter"}))
			rows, err := mac.QuerySQLiteReadOnly(ctx, "@demo", "verifylab.db", "SELECT id, title FROM tasks ORDER BY id")
			check(t, err)
			if len(rows) != 2 || rows[0]["title"] != "First task" || rows[1]["title"] != "Second task" {
				t.Fatal(rows)
			}
			if _, err = mac.QuerySQLiteReadOnly(ctx, "@demo", "verifylab.db", "DELETE FROM tasks"); err == nil {
				t.Fatal("write accepted")
			}
			if err = c.Call(ctx, "input", object{"action": action{Kind: "tap", Target: selector{ID: "item_12"}}}, nil); err == nil {
				t.Fatal("offscreen tap")
			}
			from, to := rect{X: list.X + 25, Y: list.Y + list.H - 1}, rect{X: list.X + 25, Y: list.Y + 1}
			check(t, c.Call(ctx, "input", object{"action": action{Kind: "scroll", From: &from, To: &to}}, nil))
			act(p.ActionTap, "item_12", "")
			act(p.ActionTap, "switch_dark", "")
			act(p.ActionTap, "switch_sync", "")
			act(p.ActionTap, "btn_inspector", "")
			ax, err = mac.InspectUI(ctx, 17, p.UIQuery{})
			check(t, err)
			if len(ax.Nodes) != 7 || ax.Nodes[2].Value != "6" || ax.Nodes[5].Value != "Item #12" {
				t.Fatal(ax)
			}
			check(t, g.InjectRemoteInput(ctx, p.RemoteInputEvent{Kind: "key", Key: "Back"}))
			reboot, err := newApp(path, profile)
			check(t, err)
			if reboot.lab.Selected != 12 || reboot.lab.Counter != 6 || len(reboot.lab.Tasks) != 2 || !reboot.lab.Dark || !reboot.lab.Sync {
				t.Fatal(reboot.lab.State)
			}
		})
	}
}

func TestRecording(t *testing.T) {
	a, c, g, _ := labApp(t, "mobile")
	ctx := t.Context()
	var result struct{ Frames, FPS int }
	check(t, g.Call(ctx, "POST", "/record/start", nil, &result))
	if result.FPS != 15 || result.Frames != 0 {
		t.Fatal(result)
	}
	check(t, g.InjectRemoteInput(ctx, p.RemoteInputEvent{Kind: "text", Text: "test typing animation"}))
	// Frames come at 15 fps at most. Under the race detector on a busy CI
	// runner, rendering and encoding one can take longer than a tick.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		a.rec.mu.Lock()
		frames := len(a.rec.frames)
		a.rec.mu.Unlock()
		if frames >= 2 {
			break
		}
	}
	check(t, g.Call(ctx, "POST", "/record/stop", nil, &result))
	if result.Frames < 2 {
		t.Fatal(result)
	}
	response, err := http.Get("http://" + c.Address + "/record/tar")
	check(t, err)
	defer response.Body.Close()
	tr := tar.NewReader(response.Body)
	var last []byte
	for i := 0; i < result.Frames; i++ {
		header, err := tr.Next()
		check(t, err)
		data, err := io.ReadAll(tr)
		check(t, err)
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		check(t, err)
		if header.Name != fmt.Sprintf("frame_%05d.png", i) || cfg.Width != 432 || cfg.Height != 864 || bytes.Equal(data, last) {
			t.Fatal(header.Name)
		}
		last = data
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("archive end %v", err)
	}
}

func TestFramebufferStride(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1, 2))
	img.SetRGBA(0, 0, color.RGBA{255, 128, 16, 255})
	img.SetRGBA(0, 1, color.RGBA{10, 12, 255, 255})
	for bits, want := range map[int][]byte{16: {2, 252}, 24: {16, 128, 255}, 32: {16, 128, 255, 255}} {
		file, err := os.CreateTemp(t.TempDir(), "fb")
		check(t, err)
		fb := framebuffer{file, image.Pt(1, 2), 8, bits, make([]byte, 16)}
		check(t, fb.blit(img))
		check(t, file.Close())
		data, err := os.ReadFile(file.Name())
		check(t, err)
		if !bytes.HasPrefix(data, want) || data[7] != 0 || data[8] == 0 {
			t.Fatal(bits, data)
		}
	}
}

func TestFailedPersist(t *testing.T) {
	c, g, path := labServer(t, "desktop")
	check(t, os.Rename(filepath.Dir(path), filepath.Dir(path)+".offline"))
	t.Cleanup(func() { os.Rename(filepath.Dir(path)+".offline", filepath.Dir(path)) })
	if err := c.Call(t.Context(), "tap", object{"target": object{"test_id": "btn_inc1"}}, nil); err == nil {
		t.Fatal("write failure hidden")
	}
	var snap p.UISnapshot
	check(t, g.Call(t.Context(), "GET", "/snapshot", nil, &snap))
	if snap.Nodes[0].Value != "0" {
		data, _ := json.Marshal(snap)
		t.Fatal(string(data))
	}
}
