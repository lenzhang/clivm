package apple

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	p "clivm/internal/protocol"
)

// guest answers like the daemon of a virtual iPhone, and records the calls.
type guest struct {
	Phone
	mu     sync.Mutex
	calls  []string
	answer map[string]any // by method: a result, or an error
}

// inputDevices are those of a guest, one of which is for the usage page. A
// touchscreen has 13.
func inputDevices(page int) map[string]any {
	return map[string]any{"available": true, "services": []map[string]any{{"PrimaryUsagePage": page, "PrimaryUsage": 4}, {"PrimaryUsagePage": 1, "PrimaryUsage": 2}}}
}

func newGuest(t *testing.T, answer map[string]any) *guest {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "clivm-guest-") // paths of sockets are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	g := &guest{answer: map[string]any{"device.screen": map[string]any{"width": 393, "height": 852, "scale": 3},
		"device.input_devices": inputDevices(13)}}
	for k, v := range answer {
		g.answer[k] = v
	}
	g.Socket, g.app = PhoneSocket(filepath.Join(dir, "s")), "com.example.app"
	ln, err := net.Listen("unix", string(g.Socket))
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadBytes('\n')
			var msg struct {
				T, Method string
				Params    json.RawMessage
			}
			json.Unmarshal(line, &msg)
			g.mu.Lock()
			call, answer := msg.Method+" "+string(msg.Params), g.answer[msg.Method]
			if msg.T != "rpc" {
				call, answer = msg.T+" "+string(bytes.TrimSpace(line)), g.answer[msg.T]
			}
			g.calls = append(g.calls, call)
			g.mu.Unlock()
			reply := map[string]any{"ok": true, "result": answer}
			if answer == nil {
				reply["result"] = map[string]any{}
			}
			if err, ok := answer.(error); ok {
				reply = map[string]any{"ok": false, "error": err.Error(), "guest_error": map[string]any{"code": "failed", "message": err.Error()}}
			}
			json.NewEncoder(conn).Encode(reply)
			conn.Close()
		}
	}()
	return g
}

func (g *guest) called(prefix string) (calls []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.calls {
		if strings.HasPrefix(c, prefix) {
			calls = append(calls, c)
		}
	}
	return calls
}

// writeApp makes an .app folder whose program is for the platform.
func writeApp(t *testing.T, app string, platform uint32) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("plutil is a part of macOS")
	}
	if err := os.MkdirAll(app, 0700); err != nil {
		t.Fatal(err)
	}
	info := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>com.example.app</string><key>CFBundleExecutable</key><string>App</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(app, "Info.plist"), []byte(info), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "App"), thin(platform), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestPhoneUI(t *testing.T) {
	t.Parallel()
	g := newGuest(t, map[string]any{"ui.tree": map[string]any{"elements": []any{
		map[string]any{"label": "Submit", "identifier": "btn_submit", "role": "button", "traits": 1, "frame": map[string]any{"x": 20, "y": 700, "width": 100, "height": 44}},
		map[string]any{"label": "Off", "role": "button", "traits": 0x101, "frame": map[string]any{"x": 20, "y": 750, "width": 100, "height": 44}},
		map[string]any{"identifier": "input_task", "value": "milk", "role": "text_field", "traits": 0x240000, "frame": map[string]any{"x": 20, "y": 600, "width": 300, "height": 44}},
		map[string]any{"label": "Below the screen", "role": "button", "frame": map[string]any{"x": 20, "y": 900, "width": 100, "height": 44}},
	}}})
	ui, err := g.InspectUI(t.Context(), 7, p.UIQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ui.Nodes) != 3 || ui.Epoch != 7 {
		t.Fatalf("%+v", ui)
	}
	submit, off, field := ui.Nodes[0], ui.Nodes[1], ui.Nodes[2]
	if submit.Role != "button" || !submit.Enabled || !submit.Interactive || submit.Bounds != (p.Rect{X: 20, Y: 700, W: 100, H: 44}) {
		t.Errorf("%+v", submit)
	}
	if off.Enabled || field.Role != "textbox" || !field.Focused || field.Value != "milk" || field.TestID != "input_task" {
		t.Errorf("%+v %+v", off, field)
	}
	rep, err := g.PerformAction(t.Context(), 7, p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "btn_submit"}})
	if err != nil || rep.Status != p.ExecApplied {
		t.Fatal(rep, err)
	}
	if got := g.called("input."); !slices.Equal(got, []string{`input.touch_sequence {"events":[{"delay_ms":0,"phase":"down","x":0.178117048346056,"y":0.8474178403755869},{"delay_ms":50,"phase":"up","x":0.178117048346056,"y":0.8474178403755869}]}`}) {
		t.Error(got)
	}
	// Pixels of a screenshot are no points.
	if _, err = g.PerformAction(t.Context(), 7, p.ActionRequest{Kind: p.ActionTap, From: &p.Rect{X: 600, Y: 2000}}); err == nil || !strings.Contains(err.Error(), "points") || len(g.called("input.")) != 1 {
		t.Error(err, g.called("input."))
	}
	if rep, err = g.PerformAction(t.Context(), 7, p.ActionRequest{Kind: p.ActionType, Target: p.Selector{TestID: "input_task"}, Text: "茶"}); err != nil || rep.Status != p.ExecApplied {
		t.Fatal(rep, err)
	}
	if got := g.called("input.paste"); !slices.Equal(got, []string{`input.paste {"text":"茶"}`}) {
		t.Error(got)
	}
}

func TestPhonePicture(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 60, 120)), nil); err != nil {
		t.Fatal(err)
	}
	g := newGuest(t, map[string]any{"screen.screenshot": map[string]any{"data": base64.StdEncoding.EncodeToString(b.Bytes()), "width": 60, "height": 120, "coordinate_scale": 3}})
	f, err := g.CaptureFrame(t.Context(), 1)
	if err != nil || f.Width != 60 || f.Height != 120 || f.Scale != 3 || f.Format != "jpeg" || !bytes.Equal(f.Data, b.Bytes()) {
		t.Fatal(f, err)
	}
}

func picture(t *testing.T, c color.Color) map[string]any {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 60, 120))
	draw.Draw(img, img.Rect, image.NewUniform(c), image.Point{}, draw.Src)
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return map[string]any{"data": base64.StdEncoding.EncodeToString(b.Bytes()), "width": 60, "height": 120, "coordinate_scale": 3}
}

func TestPhoneLive(t *testing.T) {
	t.Parallel()
	g := newGuest(t, map[string]any{"screen.screenshot": picture(t, color.White)})
	live, err := g.OpenLive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	f, err := live.NextFrame(t.Context())
	if err != nil || f.Image.Rect != image.Rect(0, 0, 30, 60) || f.Dirty != f.Image.Rect || f.Width != 60 || f.Height != 120 || f.Scale != 3 {
		t.Fatalf("%+v %v", f, err)
	}
	if c := f.Image.RGBAAt(3, 3); c.R < 250 || c.G < 250 || c.B < 250 || c.A != 255 {
		t.Error(c)
	}
	// A screen that stands still is no news, and soon hardly looked at.
	ctx, cancel := context.WithTimeout(t.Context(), phoneRest+300*time.Millisecond)
	defer cancel()
	if f, err = live.NextFrame(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(f, err)
	}
	before := len(g.called("screen.screenshot"))
	time.Sleep(3 * phoneIdle)
	if n := len(g.called("screen.screenshot")) - before; n < 1 || n > 4 {
		t.Error(n, "pictures of a still screen in", 3*phoneIdle)
	}
	g.mu.Lock()
	g.answer["screen.screenshot"] = picture(t, color.RGBA{255, 0, 0, 255})
	g.mu.Unlock()
	if f, err = live.NextFrame(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c := f.Image.RGBAAt(3, 3); c.R < 250 || c.G > 5 || c.B > 5 {
		t.Error(c)
	}
	for _, ev := range []p.RemoteInputEvent{{Kind: "pointer_down", X: 393, Y: 852}, {Kind: "pointer_move", X: 393, Y: 426}} {
		if err := live.Input(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
	}
	live.Close() // lifts the finger
	want := []string{"input.touch {\"phase\":\"down\",\"x\":0.3333333333333333,\"y\":0.3333333333333333}",
		"input.touch {\"phase\":\"move\",\"x\":0.3333333333333333,\"y\":0.16666666666666666}", "input.touch {\"phase\":\"up\",\"x\":0.3333333333333333,\"y\":0.16666666666666666}"}
	if got := g.called("input."); !slices.Equal(got, want) {
		t.Error(got)
	}
}

func TestPhoneDeploy(t *testing.T) {
	t.Parallel()
	app := filepath.Join(t.TempDir(), "App.app")
	writeApp(t, app, PLATFORM_IOS)
	g := newGuest(t, map[string]any{"apps.launch": map[string]any{"pid": 42}, "apps.info": map[string]any{"executable": "/var/App.app/App"},
		"processes.list": map[string]any{"processes": []any{map[string]any{"pid": 41, "bundle_id": "com.example.app2"}, map[string]any{"pid": 42, "bundle_id": "com.example.app"}}}})
	rep, err := g.DeployApp(t.Context(), app, p.DeployClean)
	if err != nil || rep.PID != 42 || rep.AppID != "com.example.app" || rep.BuildID == "" {
		t.Fatal(rep, err)
	}
	var order []string
	g.mu.Lock()
	for _, c := range g.calls {
		name, _, _ := strings.Cut(c, " ")
		order = append(order, name)
	}
	g.mu.Unlock()
	if !slices.Equal(order, []string{"apps.info", "apps.uninstall", "push", "apps.install", "apps.launch"}) {
		t.Error(order)
	}
	var push struct{ Local, Path string }
	json.Unmarshal([]byte(strings.TrimPrefix(g.called("push ")[0], "push ")), &push)
	if _, err := os.Stat(push.Local); !os.IsNotExist(err) {
		t.Error("the packed app is still there:", push.Local, err)
	}
	if got := g.called("apps.install")[0]; !strings.Contains(got, push.Path) || !strings.HasPrefix(push.Path, "/private/var/tmp/clivm-") {
		t.Error(push, got)
	}
	if group, err := g.ProcessGroup(t.Context(), "com.example.app"); err != nil || !group.Members[0].Running {
		t.Error(group, err)
	}
	g.mu.Lock()
	g.answer["processes.list"] = map[string]any{"processes": []any{map[string]any{"pid": 43, "bundle_id": "com.example.app"}}}
	g.mu.Unlock()
	if group, err := g.ProcessGroup(t.Context(), "com.example.app"); err != nil || group.Members[0].Running || !g.AppRunning(t.Context()) {
		t.Error("took another process for the app that was launched", group, err)
	}
	// There may be nothing to uninstall.
	g.mu.Lock()
	g.answer["apps.info"] = fmt.Errorf("app not found: com.example.app")
	g.mu.Unlock()
	if _, err = g.DeployApp(t.Context(), app, p.DeployClean); err != nil || len(g.called("apps.uninstall")) != 1 {
		t.Error(err, g.called("apps.uninstall"))
	}
	// A Simulator build does not get as far as the guest.
	writeApp(t, app, PLATFORM_IOSSIMULATOR)
	if _, err = g.DeployApp(t.Context(), app, p.DeployUpgrade); err == nil || !strings.Contains(err.Error(), "Simulator") || len(g.called("push")) != 2 {
		t.Error(err, g.called("push"))
	}
	g.mu.Lock()
	g.app = "com.example.other"
	g.mu.Unlock()
	writeApp(t, app, PLATFORM_IOS)
	if _, err = g.DeployApp(t.Context(), app, p.DeployUpgrade); err == nil || !strings.Contains(err.Error(), "expected bundle") {
		t.Error(err)
	}
}

func TestPhoneCrashes(t *testing.T) {
	t.Parallel()
	report := `{"app_name":"App","bundleID":"com.example.app"}
{"pid":42,"bundleInfo":{"CFBundleIdentifier":"com.example.app"},"exception":{"type":"EXC_BREAKPOINT","signal":"SIGTRAP"}}`
	now := float64(time.Now().UnixMilli()) / 1000
	g := newGuest(t, map[string]any{
		"logs.crashes": map[string]any{"crashes": []any{
			map[string]any{"path": "/var/mobile/Library/Logs/CrashReporter/App-new.ips", "mtime": now + 5},
			map[string]any{"path": "/var/mobile/Library/Logs/CrashReporter/App-old.ips", "mtime": now - 100},
		}},
		"logs.crash": map[string]any{"content": report},
	})
	if err := g.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	events, cursor, err := g.DrainOSEvents(t.Context(), 1, 4)
	if err != nil || len(events) != 1 || cursor != 5 || !strings.Contains(events[0].Summary, "EXC_BREAKPOINT SIGTRAP") {
		t.Fatal(events, cursor, err)
	}
	// An app that crashes as it starts is not one that never started.
	if pid, err := g.LaunchApp(t.Context(), "com.example.app"); err != nil || pid != 42 {
		t.Error(pid, err)
	}
	// It is no news the second time, nor worth another read.
	if events, _, err = g.DrainOSEvents(t.Context(), 1, cursor); err != nil || len(events) != 0 || len(g.called("logs.crash ")) != 1 {
		t.Error(events, err, g.called("logs.crash "))
	}
}

func TestPhoneClearData(t *testing.T) {
	t.Parallel()
	const dir = "/private/var/mobile/Containers/Data/Application/A-B"
	g := newGuest(t, map[string]any{"apps.data_dir": map[string]any{"data_path": dir}, "files.list": map[string]any{"entries": []any{map[string]any{"name": "a b"}}}})
	if err := g.ClearData(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := g.called("files.remove")
	if len(got) != 4 || got[0] != `files.remove {"path":"`+dir+`/Documents/a b","recursive":true}` {
		t.Error(got)
	}
	// Whatever the guest says, nothing outside the app's data goes.
	for _, bad := range []string{"", "/", "/private/var/mobile", dir + "/../..", dir + "/Documents"} {
		g.mu.Lock()
		g.answer["apps.data_dir"] = map[string]any{"data_path": bad}
		g.mu.Unlock()
		if g.ClearData(t.Context()) == nil {
			t.Errorf("cleared %q", bad)
		}
	}
	g.mu.Lock()
	g.answer["apps.data_dir"], g.answer["files.list"] = map[string]any{"data_path": dir}, map[string]any{"entries": []any{map[string]any{"name": "../x"}}}
	g.mu.Unlock()
	if g.ClearData(t.Context()) == nil || len(g.called("files.remove")) != 4 {
		t.Error("left the app's data")
	}
}

func TestOpenBuildIPA(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	app := filepath.Join(dir, "App.app")
	writeApp(t, app, PLATFORM_IOS)
	packed, err := openBuild(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	defer packed.Close()
	b, err := openBuild(t.Context(), packed.IPA)
	if err != nil || b.AppID != "com.example.app" || b.BuildID != packed.BuildID || b.IPA != packed.IPA {
		t.Fatal(b, err)
	}
	b.Close()
	if _, err := os.Stat(packed.IPA); err != nil {
		t.Error("closing an IPA of the user's removed it:", err)
	}
	empty := filepath.Join(dir, "empty.ipa")
	f, err := os.Create(empty)
	if err != nil {
		t.Fatal(err)
	}
	zip.NewWriter(f).Close()
	f.Close()
	if _, err := openBuild(t.Context(), empty); err == nil {
		t.Error("accepted an IPA without an app")
	}
}

// A guest takes touches before it has a touchscreen, but nothing arrives.
func TestPhoneTouchscreen(t *testing.T) {
	defer func(d time.Duration) { touchscreenWait = d }(touchscreenWait)
	g := newGuest(t, map[string]any{"device.input_devices": inputDevices(65280)})
	tap := func() error {
		_, err := g.PerformAction(t.Context(), 1, p.ActionRequest{Kind: p.ActionTap, From: &p.Rect{X: 10, Y: 20}})
		return err
	}
	touchscreenWait = 0
	if err := tap(); err == nil || !strings.Contains(err.Error(), "no touchscreen yet") || len(g.called("input.")) != 0 {
		t.Error(err, g.called("input."))
	}
	touchscreenWait = time.Minute
	time.AfterFunc(250*time.Millisecond, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if n := len(g.calls); slices.ContainsFunc(g.calls, func(c string) bool { return strings.HasPrefix(c, "input.") }) {
			t.Error("touched without a touchscreen", n)
		}
		g.answer["device.input_devices"] = inputDevices(13)
	})
	if err := errors.Join(tap(), tap()); err != nil || len(g.called("input.")) != 2 {
		t.Error(err, g.called("input."))
	}
	asked := len(g.called("device.input_devices"))
	if err := tap(); err != nil || len(g.called("device.input_devices")) != asked {
		t.Error("asked again for the touchscreen", err)
	}
}

// The touchscreen does not turn with the app.
func TestPhoneTurned(t *testing.T) {
	g := newGuest(t, map[string]any{"device.screen": map[string]any{"width": 400, "height": 800, "scale": 3}})
	if _, err := g.size(t.Context()); err != nil {
		t.Fatal(err)
	}
	for degrees, want := range map[int]string{0: `"x":0.5,"y":0.25`, 90: `"x":0.25,"y":0.5`, 180: `"x":0.5,"y":0.75`, 270: `"x":0.75,"y":0.5`} {
		g.mu.Lock()
		g.answer["display.orientation"], g.calls = map[string]any{"degrees": degrees}, nil
		g.mu.Unlock()
		w, h := 400, 800
		if degrees%180 != 0 {
			w, h = h, w
		}
		if _, err := g.PerformAction(t.Context(), 1, p.ActionRequest{Kind: p.ActionTap, From: &p.Rect{X: w / 2, Y: h / 4}}); err != nil {
			t.Error(degrees, err)
		}
		if err := errors.Join(g.touch(t.Context(), "down", float64(w/2), float64(h/4)), g.touch(t.Context(), "up", float64(w/2), float64(h/4))); err != nil {
			t.Error(degrees, err)
		}
		for _, call := range g.called("input.") {
			if strings.Count(call, want) != strings.Count(call, `"x"`) {
				t.Errorf("%d degrees: %s", degrees, call)
			}
		}
		if _, err := g.PerformAction(t.Context(), 1, p.ActionRequest{Kind: p.ActionTap, From: &p.Rect{X: w + 1, Y: 1}}); err == nil {
			t.Error(degrees, "tapped beside the screen")
		}
	}
}

// A busy guest refuses its UI tree for a while.
func TestPhoneTreeLate(t *testing.T) {
	defer func(d time.Duration) { treeWait = d }(treeWait)
	g := newGuest(t, map[string]any{"ui.tree": errors.New("AX element query failed (-25215)")})
	treeWait = 0
	if _, err := g.InspectUI(t.Context(), 1, p.UIQuery{}); err == nil || !strings.Contains(err.Error(), "-25215") {
		t.Error(err)
	}
	treeWait = time.Minute
	time.AfterFunc(150*time.Millisecond, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.answer["ui.tree"] = map[string]any{"elements": []any{map[string]any{"label": "Save", "role": "button", "frame": map[string]any{"x": 1, "y": 2, "width": 3, "height": 4}}}}
	})
	ui, err := g.InspectUI(t.Context(), 1, p.UIQuery{})
	if err != nil || len(ui.Nodes) != 1 || ui.Nodes[0].Name != "Save" {
		t.Error(ui, err)
	}
}
