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
