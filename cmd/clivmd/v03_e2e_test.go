package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/client"
	"clivm/internal/onboard"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/providers/torture"
	"clivm/internal/template"
)

// The WebView button occupies the torture guest's Submit hit rectangle.
// A successful tap must actually submit an order on the virtual device.
func debugTrees(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"type":"page","webSocketDebuggerUrl":"ws://%s/page"}]`, r.Host)
	})
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		digest := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(digest[:]))
		rw.Flush()
		// Read the client's masked, extended-length Runtime.evaluate request.
		var header [8]byte
		if _, err := io.ReadFull(rw, header[:]); err != nil {
			return
		}
		if header[0] != 129 || header[1] != 254 {
			t.Errorf("unexpected CDP frame %x", header)
			return
		}
		packet := make([]byte, binary.BigEndian.Uint16(header[2:4]))
		if _, err := io.ReadFull(rw, packet); err != nil {
			return
		}
		for i := range packet {
			packet[i] ^= header[4+i%4]
		}
		if !bytes.Contains(packet, []byte("Runtime.evaluate")) {
			t.Error("missing DOM query")
			return
		}
		data := `{"id":1,"result":{"result":{"value":{"dpr":2,"elements":[{"tagName":"BUTTON","testID":"checkout","name":"H5 Pay","x":20,"y":64,"width":90,"height":14}]}}}}`
		rw.Write([]byte{129, 126})
		binary.Write(rw, binary.BigEndian, uint16(len(data)))
		rw.WriteString(data)
		rw.Flush()
	})
	mux.HandleFunc("/clivm/flutter/semantics", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"label":"Flutter balance","rect":{"x":10,"y":435,"width":60,"height":20}}`)
	})
	return httptest.NewServer(mux)
}

type cliRunner func(...string) string

// Simulate the provider's save boundary without starting a physical device
// or an emulator. The CLI, tiered provider and manifest verification are real.
type warmFixture struct {
	*torture.Provider
	dir string
}

func (*warmFixture) Name() string { return "android-avd" }

func (w *warmFixture) SaveWarmSnapshot(ctx context.Context, id, name string) error {
	if _, err := w.Instance(id); err != nil {
		return err
	}
	dir := filepath.Join(w.dir, "snapshots", name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "ram.img"), []byte(id), 0600)
}

func TestWaveTwo(t *testing.T) {
	work := t.TempDir()
	cli := filepath.Join(work, "clivm")
	if b, err := exec.Command("go", "build", "-o", cli, "clivm/cmd/clivm").CombinedOutput(); err != nil {
		t.Fatalf("build %v %s", err, b)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	t.Setenv("CLIVM_SESSION", "")
	t.Setenv("CLIVM_SOCKET", filepath.Join(work, "unavailable"))
	t.Setenv("CLIVM_NO_AUTOSTART", "1")
	t.Setenv("CLIVM_EPHEMERAL_DIR", filepath.Join(work, "sessions"))
	t.Setenv("CLIVM_TEMPLATE_DIR", filepath.Join(work, "templates"))
	run := cliRunner(func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, cli, args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "HOME="+work)
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("clivm %v: %v %s", args, err, data)
		}
		return string(data)
	})
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(work, path))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	write := func(path, data string) {
		t.Helper()
		path = filepath.Join(work, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Local workflows must succeed before the daemon even exists.
	write("project/package.json", `{"dependencies":{"react-native":"*"}}`)
	run("init", "--dir", "project")
	run("init", "--dir", "project", "--overwrite")
	recipe := read("project/clivm.yaml")
	if _, err := client.ParseRecipe(recipe); err != nil || !bytes.Contains(recipe, []byte("target: ios")) || !bytes.Contains(recipe, []byte("target: android")) {
		t.Fatalf("%v %s", err, recipe)
	}
	if !strings.Contains(run("skill", "list"), "codex") {
		t.Fatal("missing agent")
	}
	var installed []onboard.InstallTargetResult
	decodeCLI(t, run("--json", "skill", "install", "--all", "--global"), &installed)
	if len(installed) != 5 {
		t.Fatalf("installed %v", installed)
	}
	for _, r := range installed {
		if !strings.HasPrefix(r.Path, work+string(os.PathSeparator)) || !r.Changed {
			t.Errorf("install %+v", r)
		}
		refs, err := filepath.Glob(filepath.Join(r.Path, "references", "*.md"))
		if err != nil || len(refs) != 4 {
			t.Fatal(refs, err)
		}
	}
	run("skill", "install", "--agent", "codex", "--project")
	read(".agents/skills/clivm/SKILL.md")
	write("system.img", "fixture")
	run("template", "build", "--name", "demo", "--target", "android", "--arch", "arm64", "--source", "system.img", "--out", "registry")
	var m template.TemplateManifest
	decodeCLI(t, run("--json", "template", "inspect", "registry/demo"), &m)
	if m.Name != "demo" || len(m.Files) == 0 || !strings.Contains(run("template", "list", "--dir", "registry"), "demo") {
		t.Fatalf("manifest %+v", m)
	}
	run("template", "pull", "registry", "demo", "--dst", "templates")
	if !strings.Contains(run("template", "inspect", "demo"), "android-avd") || string(read("templates/demo/system.img")) != "fixture" {
		t.Fatal("pull mismatch")
	}

	trees := debugTrees(t)
	defer trees.Close()
	t.Setenv("CLIVM_FLUTTER_URL", trees.URL)
	write("test.yaml", "target: android\napp_id: dev.clivm.torture\ncdp_url: "+trees.URL+"\nauto_inject: false\n")
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	shareLN, manager, err := startShareListener("127.0.0.1:0", "")
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	t.Setenv("CLIVM_SOCKET", "")
	t.Setenv("CLIVM_HOST", "http://"+ln.Addr().String())
	t.Setenv("CLIVM_NET_UPSTREAM", "")
	done := make(chan error, 1)
	t.Setenv("CLIVM_ANDROID_AVD", "")
	reg := buildDefaultRegistry(manager)
	warm := &warmFixture{torture.NewProvider(), filepath.Join(work, "templates", "demo")}
	reg.Register(func() providers.RuntimeProvider {
		return tieredProvider{RuntimeProvider: warm, work: filepath.Join(work, "sessions")}
	},
		func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
			return warm.Instance(h.InstanceID)
		}, nil)
	go func() { done <- serveWithShare(ctx, reg, []net.Listener{ln}, shareLN, manager) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	var info p.SessionInfo
	decodeCLI(t, run("--json", "up", "test.yaml", "--provider", "torture"), &info)
	sid := info.Identity.SessionID
	var deploy p.DeployResponse
	decodeCLI(t, run("deploy", sid, "demo.apk", "--mode", "hot", "--json"), &deploy)
	if deploy.BuildID != "demo.apk" || deploy.PID == 0 {
		t.Fatalf("deploy %+v", deploy)
	}
	var ui p.UISnapshot
	decodeCLI(t, run("--json", "ui"), &ui)
	var ref string
	var flutter bool
	for _, n := range ui.Nodes {
		if n.TestID == "checkout" && n.HybridSource == "webview" {
			ref = n.Ref
		}
		if n.HybridSource == "flutter" && n.Name == "Flutter balance" {
			flutter = true
		}
	}
	if ref == "" || !flutter {
		t.Fatalf("missing grafts %+v", ui)
	}
	if filtered := run("ui", "--find", "H5 Pay"); !strings.Contains(filtered, ref) || strings.Contains(filtered, "Countdown") {
		t.Fatal(filtered)
	}
	run("record", "start", sid, "--fps", "15")
	time.Sleep(100 * time.Millisecond)
	run("act", "tap", ref, "--until", "visible:Submitted (1)")
	run("act", "type", "--test-id", "name", "--text", "Recorded")
	var shot p.ScreenshotResponse
	decodeCLI(t, run("--json", "screenshot", sid, "out.png", "--som"), &shot)
	if !shot.Annotated || shot.Format != "png" || shot.SavedPath != "out.png" || len(shot.Marks) == 0 || !bytes.Equal(read("out.png"), shot.Data) {
		t.Fatal("invalid annotated screenshot")
	}
	if img, err := png.Decode(bytes.NewReader(shot.Data)); err != nil || img.Bounds().Dx() != shot.Width || img.Bounds().Dy() != shot.Height {
		t.Fatal("screenshot decode", err)
	}
	if summary := run("screenshot", "legend.png", "--som"); !strings.Contains(summary, "#1") || len(summary) > 500 {
		t.Fatal(summary)
	}
	var report p.RecordStopResponse
	decodeCLI(t, run("--json", "record", "stop", sid, "movie.mp4", "--strip", "strip.png"), &report)
	if report.UniqueFrames < 2 || report.Bytes == 0 {
		t.Fatalf("recording %+v", report)
	}
	if _, err := png.Decode(bytes.NewReader(read("strip.png"))); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		data := read("movie.mp4")
		if len(data) < 16 || string(data[4:8]) != "ftyp" || !bytes.Contains(data, []byte("moov")) || !bytes.Contains(data, []byte("mdat")) {
			t.Fatal("invalid MP4")
		}
		if out, err := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-i", report.MP4Path, "-frames:v", "1", "-f", "null", "-").CombinedOutput(); err != nil {
			t.Fatalf("decode MP4 %v %s", err, out)
		}
	} else if report.MP4Path != "" {
		t.Fatal("claimed MP4 without ffmpeg")
	}
	gate := exerciseGate(t, run)
	var other p.SessionInfo
	decodeCLI(t, run("--json", "up", "--target", "android", "--provider", warm.Name()), &other)
	var snap p.WarmSnapshotResponse
	decodeCLI(t, run("--json", "template", "warm", other.Identity.SessionID, "--name", "ready", "--template-dir", "templates/demo"), &snap)
	plan, err := template.ResolveBootPlan(warm.dir, true)
	if err != nil || !plan.Warm || plan.Snapshot.RelativePath != "snapshots/ready" || snap.Name != "ready" || string(read("templates/demo/snapshots/ready/ram.img")) != other.Identity.InstanceID {
		t.Fatalf("warm save %+v %v", snap, err)
	}
	var second p.NetStatusResponse
	decodeCLI(t, run("--json", "net", "status"), &second)
	if second.NetProxyURL == gate.String() {
		t.Fatal("shared network listener")
	}
	run("down")
	t.Setenv("CLIVM_SESSION", sid)
	run("reset")
	var lease p.ShareLease
	decodeCLI(t, run("--json", "share", "--mode", "interactive"), &lease)
	browserInput(t, lease.LANURL)
	var live p.UISnapshot
	decodeCLI(t, run("--json", "ui", "--find", "guest input"), &live)
	if len(live.Nodes) != 1 || !live.Nodes[0].Focused || live.Nodes[0].Value != "guest input" {
		t.Fatal("live browser input mismatch")
	}
	var repro p.ShareReproResponse
	decodeCLI(t, run("--json", "share", "--export-repro", "repro.yaml"), &repro)
	steps, err := client.ParseBatch(read("repro.yaml"))
	if err != nil || repro.Steps != 2 || len(steps.Steps) != 2 || steps.Steps[1].Action.Text != "guest input" {
		t.Fatalf("repro %v %+v", err, repro)
	}
	// A UI read that takes longer than the viewer may wait, as on a busy
	// host, leaves coordinates. The share tests check the naming itself.
	if tap := steps.Steps[0].Action; tap.Target.TestID != "name" && (tap.From == nil || *tap.From != p.Rect{X: 60, Y: 80}) {
		t.Fatalf("tap %+v", tap)
	}
	run("share", "--clear-repro")
	if len(manager.RecordedSteps(sid)) != 0 {
		t.Fatal("share steps retained")
	}
	run("reset")
	if strings.Contains(run("--json", "ui"), "guest input") {
		t.Fatal("reset retained input")
	}
	var batch p.BatchResult
	decodeCLI(t, run("--json", "do", "repro.yaml"), &batch)
	var replayed p.UISnapshot
	decodeCLI(t, run("--json", "ui", "--find", "guest input"), &replayed)
	if batch.Completed != 2 || batch.AbortedAt != 0 || len(replayed.Nodes) != 1 || replayed.Nodes[0].Value != live.Nodes[0].Value || !replayed.Nodes[0].Focused || replayed.Epoch != live.Epoch+1 {
		t.Fatalf("replay %+v", batch)
	}
	run("record", "start")
	run("down")
	if conn, err := net.DialTimeout("tcp", gate.Host, time.Second); err == nil {
		conn.Close()
		t.Fatal("gate listener leaked")
	}
}

func decodeCLI(t *testing.T, output string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(output), v); err != nil {
		t.Fatalf("decode CLI response: %v %.300s", err, output)
	}
}

func exerciseGate(t *testing.T, run cliRunner) *url.URL {
	t.Helper()
	var calls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, "live")
	}))
	defer origin.Close()
	var status p.NetStatusResponse
	decodeCLI(t, run("--json", "net", "status"), &status)
	proxy, err := url.Parse(status.NetProxyURL)
	if err != nil || proxy.Host == "" || status.NetGatewayURL == "" {
		t.Fatal(status, err)
	}
	cl := http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 4 * time.Second}
	defer cl.CloseIdleConnections()
	check := func(want int, body string) {
		t.Helper()
		res, err := cl.Get(origin.URL + "/orders/1")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want || string(b) != body {
			t.Fatalf("HTTP %d %q %v", res.StatusCode, b, err)
		}
	}
	run("net", "mock", "--method", "GET", "--path", "/orders", "--status", "500", "--hits", "1", "--body", "{}", "--delay-ms", "1")
	check(500, "{}")
	check(200, "live")
	run("net", "throttle", "offline")
	check(502, "Bad Gateway\n")
	run("net", "throttle", "normal")
	run("net", "record", "start")
	check(200, "live")
	run("net", "record", "stop", "cassette.json")
	run("net", "replay", "cassette.json")
	check(200, "live")
	if calls.Load() != 2 {
		t.Fatalf("unexpected upstream calls %d", calls.Load())
	}
	var traces p.NetTracesResponse
	decodeCLI(t, run("--json", "net", "traces", "--since", "1"), &traces)
	if len(traces.Traces) != 4 || traces.Cursor != 5 || traces.Traces[1].Status != 502 {
		t.Fatalf("traces %+v", traces)
	}
	decodeCLI(t, run("--json", "net", "clear"), &status)
	if status.Mocks != 0 || status.Replaying {
		t.Fatal(status)
	}
	check(200, "live")
	if calls.Load() != 3 {
		t.Fatal("clear did not end replay")
	}
	return proxy
}

func browserInput(t *testing.T, link string) {
	t.Helper()
	base, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := func(action string) string {
		u := *base
		u.Path += "/" + action
		return u.String()
	}
	cl := http.Client{Timeout: 10 * time.Second}
	res, err := cl.Get(endpoint("stream"))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	scan := bufio.NewScanner(res.Body)
	scan.Buffer(nil, 2<<20)
	var hello struct{ Viewer string }
	for scan.Scan() {
		if data, ok := strings.CutPrefix(scan.Text(), "data: "); ok {
			if json.Unmarshal([]byte(data), &hello) == nil && hello.Viewer != "" {
				break
			}
		}
	}
	if hello.Viewer == "" {
		t.Fatal("no viewer", scan.Err())
	}
	post := func(action, body string) {
		t.Helper()
		req, err := http.NewRequest("POST", endpoint(action), strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Clivm-Viewer", hello.Viewer)
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s: %s", action, resp.Status)
		}
	}
	post("control", `{"target_owner":"HUMAN_CONTROL"}`)
	post("input", `{"kind":"pointer_down","x":60,"y":80}`)
	post("input", `{"kind":"pointer_up","x":60,"y":80}`)
	post("input", `{"kind":"text","text":"guest input"}`)
	post("control", `{"target_owner":"AGENT_CONTROL"}`)
}
