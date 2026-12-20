package apple

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "clivm/internal/protocol"
)

func thin(platform uint32) []byte {
	var buf bytes.Buffer
	binary.Write(&buf, binary.LittleEndian, []uint32{MH_MAGIC_64, 0x100000c, 0, 2, 2, 32, 0, 0, 0x7777, 8, LC_BUILD_VERSION, 24, platform, 0, 0, 0})
	return buf.Bytes()
}

func TestMachO(t *testing.T) {
	var fat bytes.Buffer
	binary.Write(&fat, binary.BigEndian, []uint32{FAT_MAGIC, 2, 0x100000c, 0, 48, 64, 0, 0x1000007, 0, 112, 64, 0})
	fat.Write(thin(PLATFORM_MACOS))
	fat.Write(thin(PLATFORM_IOSSIMULATOR))
	data := fat.Bytes()
	platforms, err := MachOPlatforms(bytes.NewReader(data), int64(len(data)))
	if err != nil || !reflect.DeepEqual(platforms, []uint32{1, 7}) {
		t.Fatal(platforms, err)
	}
	for i := 0; i < len(data); i++ {
		if _, err := MachOPlatforms(bytes.NewReader(data[:i]), int64(i)); err == nil {
			t.Fatalf("accepted truncated header %d", i)
		}
	}
	broken := thin(2)
	broken[36] = 0
	if _, err := MachOPlatforms(bytes.NewReader(broken), 64); err == nil {
		t.Fatal("zero command length")
	}
}

func TestSimulatorDeploy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Demo.app")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	var calls []string
	s := Simulator{UDID: "device", AppID: "dev.demo"}
	s.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "/usr/bin/plutil" {
			if args[1] == "CFBundleExecutable" {
				return []byte("Demo"), nil
			}
			return []byte("dev.demo"), nil
		}
		calls = append(calls, name+" "+strings.Join(args, " "))
		return []byte("dev.demo: 12"), nil
	}
	for _, platform := range []uint32{PLATFORM_IOS, PLATFORM_MACOS, PLATFORM_IOSSIMULATOR} {
		if err := os.WriteFile(filepath.Join(path, "Demo"), thin(platform), 0600); err != nil {
			t.Fatal(err)
		}
		report, err := s.DeployApp(t.Context(), path, p.DeployUpgrade)
		if platform == PLATFORM_IOS && !errors.Is(err, ErrDeviceBuild) {
			t.Fatal(err)
		}
		if platform != PLATFORM_IOSSIMULATOR {
			if err == nil || len(calls) != 0 {
				t.Fatal(calls, err)
			}
		} else if err != nil || report.PID != 12 || report.BuildID == "" {
			t.Fatal(report, err)
		}
	}
	if err := s.StopApp(t.Context(), s.AppID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StateRoots(t.Context(), s.AppID); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, []string{"xcrun simctl install device " + path, "xcrun simctl launch device dev.demo", "xcrun simctl terminate device dev.demo", "xcrun simctl get_app_container device dev.demo data"}) {
		t.Fatal(calls)
	}
}

func TestSimulatorCaptureFrame(t *testing.T) {
	t.Chdir(t.TempDir())
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 8, 13))); err != nil {
		t.Fatal(err)
	}
	const count = 8
	paths := make(chan string, count)
	s := Simulator{UDID: "sim", SessionID: "session"}
	s.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "xcrun" || len(args) != 6 || strings.Join(args[:5], " ") != "simctl io sim screenshot --type=png" {
			return nil, fmt.Errorf("unexpected command %s %v", bin, args)
		}
		path := args[len(args)-1]
		dir := filepath.Dir(path)
		if filepath.Base(path) != "frame.png" || !strings.HasPrefix(filepath.Base(dir), "clivm-simshot-") {
			return nil, fmt.Errorf("unexpected screenshot path %q", path)
		}
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm()&0077 != 0 {
			return nil, fmt.Errorf("expected private directory: %v %v", info, err)
		}
		paths <- dir
		return nil, os.WriteFile(path, pngData.Bytes(), 0600)
	}
	var wg sync.WaitGroup
	for range count {
		wg.Go(func() {
			frame, err := s.CaptureFrame(t.Context(), 42)
			if err != nil || frame == nil || frame.Width != 8 || frame.Height != 13 || frame.Format != "png" ||
				frame.Epoch != 42 || frame.SessionID != "session" || !bytes.Equal(frame.Data, pngData.Bytes()) {
				t.Errorf("capture: %+v, %v", frame, err)
			}
		})
	}
	wg.Wait()
	close(paths)
	seen := map[string]bool{}
	for dir := range paths {
		seen[dir] = true
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("capture directory %q not removed: %v", dir, err)
		}
	}
	if len(seen) != count {
		t.Errorf("got %d distinct directories for %d captures", len(seen), count)
	}
	if _, err := os.Lstat("-"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unexpected screenshot in working directory: %v", err)
	}
}

func TestSimulatorCaptureFrameFailure(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		err        error
	}{
		{"empty", "", nil},
		{"corrupt", "bad png", nil},
		{"simctl failed", "partial", errors.New("simctl failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dir string
			s := Simulator{Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				path := args[len(args)-1]
				if filepath.Base(path) != "frame.png" {
					t.Fatal(path)
				}
				dir = filepath.Dir(path)
				if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
					t.Fatal(err)
				}
				return nil, tc.err
			}}
			if frame, err := s.CaptureFrame(t.Context(), 1); err == nil || frame != nil {
				t.Fatal(frame, err)
			}
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal(dir, err)
			}
		})
	}
}

// A fake xcrun on PATH stands in for simctl. No simulator is started.
func TestSimctlErrorsNameSubcommand(t *testing.T) {
	bin := t.TempDir()
	script := `#!/bin/sh
case "$2" in
bootstatus) exec /bin/sleep 5 ;;
boot) echo "Unable to boot device in current state: Booted" >&2; exit 149 ;;
esac
exit 2
`
	if err := os.WriteFile(filepath.Join(bin, "xcrun"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	var run Runner
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := run.Simctl(ctx, "bootstatus", "sim", "-b")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "simctl bootstatus: xcrun: killed after ") ||
		!strings.HasSuffix(err.Error(), ": context deadline exceeded") || time.Since(start) > 3*time.Second {
		t.Fatal(err)
	}
	_, err = run.Simctl(t.Context(), "boot", "sim")
	if err == nil || err.Error() != "simctl boot: xcrun: exit status 149: Unable to boot device in current state: Booted" {
		t.Fatal(err)
	}
}

func TestSimulatorCrashReports(t *testing.T) {
	dir := t.TempDir()
	s := Simulator{AppID: "dev.demo", UDID: "sim", DiagnosticReportsDir: dir}
	s.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if strings.Join(args, " ") != "simctl launch sim dev.demo" {
			t.Fatalf("unexpected command %v", args)
		}
		return []byte("dev.demo: 42"), nil
	}
	if _, err := s.LaunchApp(t.Context(), s.AppID); err != nil {
		t.Fatal(err)
	}
	write := func(name, text string, age time.Duration) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	write("old.crash", "Identifier: dev.demo\nException Type: stale", 6*time.Minute)
	write("other.ips", `{"bundleID":"dev.demo.extra","pid":142,"exception":{"type":"dev.demo"}}`, time.Second)
	write("partial.ips", `{"bundleID":"dev.demo"}`+"\n{", time.Second)
	write("Demo.ips", `{"app_name":"Demo","bundleID":"dev.demo"}
{
	"pid": 41,
	"exception":{"type":"EXC_CRASH","signal":"SIGABRT"},
	"termination":{"namespace":"SIGNAL","code":6,"indicator":"Abort trap: 6"},
	"faultingThread":0,
	"asi":{"Demo":["Fatal error:\nKeychain\u0000write failed\tpassword=sensitive"]}
}`, time.Minute)
	events, cursor, err := s.DrainOSEvents(t.Context(), 7, 10)
	if err != nil || len(events) != 1 || cursor != 11 {
		t.Fatal(events, cursor, err)
	}
	event := events[0]
	if event.Seq != cursor || event.Epoch != 7 || event.Category != "crash" || event.Severity != "error" ||
		event.Attribution != p.AttrDirect || event.Timestamp.IsZero() {
		t.Fatal(event)
	}
	for _, want := range []string{"EXC_CRASH", "SIGABRT", "Abort trap: 6", "faulting thread 0", "Fatal error: Keychain write failed"} {
		if !strings.Contains(event.Summary, want) {
			t.Errorf("missing %q in %q", want, event.Summary)
		}
	}
	if strings.ContainsAny(event.Summary, "\n\t\x00") || strings.Contains(event.Summary, "sensitive") {
		t.Errorf("unsanitized summary %q", event.Summary)
	}
	if events, next, err := s.DrainOSEvents(t.Context(), 7, cursor); err != nil || len(events) != 0 || next != cursor {
		t.Fatal(events, next, err)
	}

	write("Demo.crash", `Process: Demo [42]
Crashed Thread: 0
Exception Type: EXC_CRASH (SIGABRT)
Application Specific Information:
Fatal error in Demo

Thread 0 Crashed:
0   SomeFrame`, 20*time.Second)
	write("new.ips", `{"bundleInfo":{"CFBundleIdentifier":"dev.demo"},"termination":{"namespace":"DYLD","reasons":["Library not loaded: Example"]}}`, time.Second)
	events, next, err := s.DrainOSEvents(t.Context(), 8, cursor)
	if err != nil || len(events) != 2 || next != cursor+2 || events[0].Seq != cursor+1 || events[1].Seq != next ||
		events[0].Epoch != 8 || !strings.Contains(events[0].Summary, "Fatal error in Demo") || strings.Contains(events[0].Summary, "SomeFrame") ||
		!strings.Contains(events[1].Summary, "DYLD Library not loaded: Example") {
		t.Fatal(events, next, err)
	}
}

func TestSimulatorConcurrentCrashDrain(t *testing.T) {
	s := Simulator{DiagnosticReportsDir: t.TempDir()}
	s.pid.Store(42)
	path := filepath.Join(s.DiagnosticReportsDir, "Demo.ips")
	if err := os.WriteFile(path, []byte(`{"pid":42,"asi":"Fatal error"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var count atomic.Int32
	for range 8 {
		wg.Go(func() {
			events, cursor, err := s.DrainOSEvents(t.Context(), 1, 0)
			if err != nil || cursor != 1 {
				t.Errorf("cursor %d, err %v", cursor, err)
			}
			count.Add(int32(len(events)))
		})
	}
	wg.Wait()
	if count.Load() != 1 {
		t.Fatalf("got %d events for one crash", count.Load())
	}
}

func TestSimulatorCrashReportLimit(t *testing.T) {
	dir := t.TempDir()
	s := Simulator{AppID: "dev.demo", DiagnosticReportsDir: dir}
	for i := range 21 {
		path := filepath.Join(dir, fmt.Sprintf("%02d.crash", i))
		data := fmt.Sprintf("Identifier: dev.demo\nException Type: failure %d", i)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(time.Duration(i-21) * time.Second)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	events, cursor, err := s.DrainOSEvents(t.Context(), 1, 0)
	if err != nil || cursor != 20 || len(events) != 20 || !strings.HasSuffix(events[0].Summary, "failure 1") ||
		!strings.HasSuffix(events[19].Summary, "failure 20") {
		t.Fatal(events, cursor, err)
	}
}

func TestSimulatorCrashLogFallback(t *testing.T) {
	s := Simulator{AppID: "dev.demo", UDID: "sim", DiagnosticReportsDir: t.TempDir()}
	log := "normal startup\nKeychain\twrite failed (errSecMissingEntitlement)\x00 " + strings.Repeat("x", 600)
	s.Run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		want := []string{"simctl", "spawn", "sim", "log", "show", "--last", "30s", "--style", "compact", "--predicate",
			`eventMessage CONTAINS[c] "dev.demo" OR processImagePath CONTAINS[c] "dev.demo"`}
		if bin != "xcrun" || !reflect.DeepEqual(args, want) {
			t.Fatal(bin, args)
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 3*time.Second {
			t.Fatal("unbounded log show")
		}
		return []byte(log), nil
	}
	events, cursor, err := s.DrainOSEvents(t.Context(), 2, 0)
	if err != nil || len(events) != 1 || cursor != 1 || events[0].Seq != cursor || events[0].Category != "crash" ||
		!strings.HasPrefix(events[0].Summary, "Keychain write failed (errSecMissingEntitlement)") ||
		strings.ContainsAny(events[0].Summary, "\t\x00") || len(events[0].Summary) > 500 {
		t.Fatal(events, cursor, err)
	}
	if events, next, err := s.DrainOSEvents(t.Context(), 2, cursor); err != nil || len(events) != 0 || next != cursor {
		t.Fatal(events, next, err)
	}
	log += "\nprocess TERMINATED"
	events, cursor, err = s.DrainOSEvents(t.Context(), 2, cursor)
	if err != nil || len(events) != 1 || events[0].Summary != "process TERMINATED" || cursor != 2 {
		t.Fatal(events, cursor, err)
	}
	// iOS 27.2 lines for a simctl terminate, then for a SIGABRT crash.
	log += `
2026-12-20 15:12:49.842 Df SpringBoard[19668:b314592] [com.apple.FrontBoard:Process] [app<dev.demo>:31549] Received termination request: <FBSProcessTerminationRequest: 0x12ab2b9c0; label: "Termination requested by simulator host"; exceptionCode: "Force Quit (0xFBFBFBFB)"; reportType: (none); explanation: "Termination requested by simulator host">
2026-12-20 15:12:49.851 Df runningboardd[19678:b305b00] [com.apple.runningboard:process] Removing assertions for terminated process: [app<dev.demo((null))>:31549]
2026-12-20 15:12:49.852 Df SpringBoard[19668:b314594] [com.apple.FrontBoard:Process] [app<dev.demo>:31549] Process exited: <RBSProcessExitContext| specific, status:<RBSProcessExitStatus| domain:frontboard(10) code:force-quit(0xfbfbfbfb)>>.
2026-12-20 15:12:57.635 Df backboardd[19697:b31459b] [com.apple.BackBoard:EventDelivery] reachable observation targets did change (clientTerminated) {`
	if events, next, err := s.DrainOSEvents(t.Context(), 2, cursor); err != nil || len(events) != 0 || next != cursor {
		t.Fatal("reported a host stop as a crash:", events, next, err)
	}
	log += `
2026-12-20 15:14:01.211 Df runningboardd[19678:b31d407] [com.apple.runningboard:process] Removing assertions for terminated process: [app<dev.demo((null))>:77582]
2026-12-20 15:14:01.213 Df SpringBoard[19668:b31d6ab] [com.apple.FrontBoard:Process] [app<dev.demo>:77582] Process exited: <RBSProcessExitContext| specific, status:<RBSProcessExitStatus| domain:signal(2) code:SIGABRT(6)>>.
2026-12-20 15:14:01.213 Df SpringBoard[19668:b2fe8c2] [com.apple.SpringBoard:Workspace] Process exited: <FBApplicationProcess: 0x125fac000; app<dev.demo>:77582(vA0C65DC)> -> <RBSProcessExitContext| specific, status:<RBSProcessExitStatus| domain:signal(2) code:SIGABRT(6)>>`
	events, cursor, err = s.DrainOSEvents(t.Context(), 2, cursor)
	if err != nil || len(events) != 1 || !strings.Contains(events[0].Summary, "domain:signal(2) code:SIGABRT(6)") || cursor != 3 {
		t.Fatal(events, cursor, err)
	}
	s.Run = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("log unavailable")
	}
	if events, next, err := s.DrainOSEvents(t.Context(), 2, cursor); err != nil || len(events) != 0 || next != cursor {
		t.Fatal(events, next, err)
	}
}

func TestWDA(t *testing.T) {
	taps := make(chan [2]int, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/session/test/source":
			json.NewEncoder(w).Encode(map[string]string{"value": `<App><XCUIElementTypeButton name="submit" label="Submit" x="2" y="4" width="10" height="20" enabled="true"/></App>`})
		case "/session/test/wda/tap/0":
			var pos struct{ X, Y int }
			if err := json.NewDecoder(r.Body).Decode(&pos); err != nil {
				t.Error(err)
			}
			taps <- [2]int{pos.X, pos.Y}
			fmt.Fprint(w, `{"value":null}`)
		default:
			t.Error(r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := Simulator{WDA: &WDAClient{Client: server.Client(), BaseURL: server.URL, SessionID: "test", Scale: 2}}
	report, err := s.PerformAction(t.Context(), 1, p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Ref: "@e1"}})
	if err != nil || report.Status != p.ExecApplied {
		t.Fatal(report, err)
	}
	if err = s.InjectRemoteInput(t.Context(), p.RemoteInputEvent{Kind: "tap", X: 50, Y: 100}); err != nil {
		t.Fatal(err)
	}
	if len(taps) != 2 || <-taps != [2]int{7, 14} || <-taps != [2]int{25, 50} {
		t.Fatal("incorrect taps")
	}
}

func TestMacOSInspectRunningApp(t *testing.T) {
	root := AXNode{Role: "AXWindow", Title: "Demo", Children: []AXNode{
		{Role: "AXGroup", Title: "Editor", Children: []AXNode{
			{Role: "AXButton", Title: "Save", Enabled: true},
			{Role: "AXGroup", Children: []AXNode{
				{Role: "AXTextField", Value: "Draft", Enabled: true},
			}},
		}},
		{Role: "AXButton", Title: "Save As", Enabled: true},
	}}
	var lookups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.RequestURI {
		case "GET /proc?app_id=dev.demo":
			group := p.ProcessGroupStatus{AppID: "dev.demo", Members: []p.ProcessMember{
				{Role: "main", PID: 10}, {Role: "renderer", PID: 11, Running: true},
			}}
			if lookups.Add(1) > 1 {
				group.Members = append(group.Members, p.ProcessMember{Role: "main", PID: 42, Running: true})
			}
			json.NewEncoder(w).Encode(group)
		case "GET /tree?pid=42":
			json.NewEncoder(w).Encode(root)
		default:
			t.Errorf("unexpected guest request %s %s", r.Method, r.RequestURI)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	bridge := GuestBridge{Dial: func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}
	m := NewMacOSGuestAdapter(bridge, "dev.demo")
	if _, err := m.InspectUI(t.Context(), 7, p.UIQuery{}); err == nil {
		t.Fatal("expected an error without a running main process")
	}
	for _, tc := range []struct {
		name      string
		query     p.UIQuery
		refs      string
		truncated bool
	}{
		{"all", p.UIQuery{}, "@e1 @e2 @e3 @e4 @e5 @e6", false},
		{"interactive", p.UIQuery{Interactive: true}, "@e3 @e5 @e6", false},
		{"name", p.UIQuery{FindText: "aV"}, "@e3 @e6", false},
		{"value", p.UIQuery{FindText: "RAF"}, "@e5", false},
		{"role", p.UIQuery{FindText: "butT"}, "@e3 @e6", false},
		{"subtree", p.UIQuery{WithinRef: "@e2"}, "@e2 @e3 @e4 @e5", false},
		{"unknown ref", p.UIQuery{WithinRef: "@e9"}, "", false},
		{"budget", p.UIQuery{Interactive: true, TokenBudget: 32}, "@e3", true},
		{"exact fit", p.UIQuery{WithinRef: "@e2", Interactive: true, FindText: "save", TokenBudget: 32}, "@e3", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := m.InspectUI(t.Context(), 7, tc.query)
			if err != nil {
				t.Fatal(err)
			}
			var refs []string
			for _, node := range s.Nodes {
				refs = append(refs, node.Ref)
			}
			if s.Epoch != 7 || s.FocusedWindow != "Demo" || s.TotalNodes != 6 || s.ReturnedNodes != len(refs) ||
				s.Truncated != tc.truncated || strings.Join(refs, " ") != tc.refs {
				t.Fatalf("unexpected snapshot %+v", s)
			}
		})
	}
	if lookups.Load() != 2 {
		t.Fatalf("expected one failed lookup and one cached discovery, got %d lookups", lookups.Load())
	}
}

func TestMacOSGuestHotDeploy(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			App  string       `json:"app_id"`
			Path string       `json:"artifact_path"`
			Mode p.DeployMode `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.App != "dev.demo" {
			t.Error(req, err)
		}
		calls = append(calls, r.URL.Path)
		switch r.URL.Path {
		case "/deploy":
			if req.Mode != "hot" || req.Path != "Demo.app" {
				t.Error(req)
			}
			fmt.Fprint(w, `{"app_id":"dev.demo","build_id":"new","replaced":true}`)
		case "/stop":
			fmt.Fprint(w, `{}`)
		case "/launch":
			fmt.Fprint(w, `{"pid":44}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	bridge := GuestBridge{Dial: func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}
	m := NewMacOSGuestAdapter(bridge, "dev.demo")
	rep, err := m.DeployApp(t.Context(), "Demo.app", "hot")
	server.Close()
	if err != nil || rep.PID != 44 || rep.BuildID != "new" || strings.Join(calls, " ") != "/deploy /stop /launch" {
		t.Fatal(rep, err, calls)
	}
}

// simctl terminate of an app that is not running, as Xcode 27 reports it.
const notRunningText = `xcrun: exit status 3: An error was encountered processing the command (domain=NSPOSIXErrorDomain, code=3):
Simulator device failed to terminate dev.demo.
found nothing to terminate
Underlying error (domain=NSPOSIXErrorDomain, code=3):
	The request to terminate "dev.demo" failed. found nothing to terminate
	found nothing to terminate`

func TestSimulatorStopApp(t *testing.T) {
	for _, tc := range []struct{ reply, want string }{
		{"", ""},
		{notRunningText, ""},
		{"xcrun: exit status 1: No such process", ""},
		{"xcrun: exit status 148: Invalid device: sim", "simctl terminate: xcrun: exit status 148: Invalid device: sim"},
	} {
		s := Simulator{UDID: "sim", AppID: "dev.demo"}
		s.pid.Store(42)
		s.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
			if bin != "xcrun" || strings.Join(args, " ") != "simctl terminate sim dev.demo" {
				t.Fatal(bin, args)
			}
			if tc.reply != "" {
				return nil, errors.New(tc.reply)
			}
			return nil, nil
		}
		err := s.StopApp(t.Context(), "dev.demo")
		if tc.want == "" && (err != nil || s.pid.Load() != 0) || tc.want != "" && (err == nil || err.Error() != tc.want || s.pid.Load() != 42) {
			t.Fatalf("%q: %v, pid %d", tc.reply, err, s.pid.Load())
		}
	}
}
