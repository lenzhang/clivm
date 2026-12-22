package harmony

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"clivm/internal/protocol"
	provider "clivm/internal/providers/harmony"
)

const layoutData = `{"attributes":{"type":"Root","windowId":"7"},"children":[
 {"attributes":{"type":"Column","id":"row"},"children":[
 {"attributes":{"type":"Button","text":"Send","id":"submit","bounds":"[10,20][90,60]","clickable":"true","focused":true,"enabled":"true"}},
 {"attributes":{"type":"Text","text":"hi","enabled":false}}]},
 {"attributes":{"type":"Blank"}}]}`

func TestLayout(t *testing.T) {
	s, err := ParseLayout([]byte(layoutData), 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	if s.TotalNodes != 5 || s.ReturnedNodes != 3 || s.FocusedWindow != "7" {
		t.Fatal(s)
	}
	b := s.Nodes[0].Children[0]
	if b.Ref != "@e2" || !b.Enabled || !b.Focused || !b.Interactive || b.WindowID != "7" || b.Bounds != (protocol.Rect{X: 10, Y: 20, W: 80, H: 40}) || b.SubtreeRevision != 4 {
		t.Fatal(b)
	}
	if Fingerprint(b) != (protocol.NodeFingerprint{Role: "Button", Label: "Send", TestID: "submit", ParentItem: "row"}) {
		t.Fatal(b)
	}
	filter(s, protocol.UIQuery{Interactive: true, WithinRef: "@e1", FindText: "SEND"})
	if s.ReturnedNodes != 1 || s.Nodes[0].Ref != "@e2" {
		t.Fatal(s)
	}
	if _, err = ParseLayout([]byte("{}"), 0, 0); err == nil {
		t.Fatal("empty layout accepted")
	}
}
func TestHarmonyActions(t *testing.T) {
	ctx := t.Context()
	recipe := protocol.EnvironmentRecipe{AppID: "com.example.demo"}
	if _, err := NewHarmonyAdapter(provider.HDC{Target: "usb-device"}, recipe); err == nil {
		t.Fatal("allowed USB")
	}
	a, err := NewHarmonyAdapter(provider.HDC{Target: "emulator-7000"}, recipe)
	if err != nil {
		t.Fatal(err)
	}
	layout := layoutData
	var input string
	var picture bytes.Buffer
	png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 10, 12)))
	a.run = func(ctx context.Context, args ...string) ([]byte, error) {
		line := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(line, "file recv -b com.example.demo /data/file "):
			return nil, os.WriteFile(args[len(args)-1], []byte("ok"), 0600)
		case strings.HasPrefix(line, "file recv "):
			b := []byte(layout)
			if strings.HasSuffix(args[2], ".png") {
				b = picture.Bytes()
			}
			return nil, os.WriteFile(args[3], b, 0600)
		case strings.HasPrefix(line, "shell uitest uiInput "):
			input = line
		case strings.HasPrefix(line, "shell hidumper"):
			return []byte("FaultType:CppCrash\nReason:SIGSEGV\nPid:42"), nil
		}
		return nil, nil
	}
	if _, err = a.InspectUI(ctx, 2, protocol.UIQuery{}); err != nil {
		t.Fatal(err)
	}
	r := protocol.ActionRequest{Kind: protocol.ActionTap, Target: protocol.Selector{Ref: "@e2"}}
	rep, err := a.PerformAction(ctx, 2, r)
	if err != nil || rep.Status != protocol.ExecApplied || input != "shell uitest uiInput click 50 40" {
		t.Fatal(rep, err, input)
	}
	layout = strings.ReplaceAll(layout, "Send", "Delete")
	input = ""
	if _, err = a.InspectUI(ctx, 2, protocol.UIQuery{}); err != nil {
		t.Fatal(err)
	}
	rep, err = a.PerformAction(ctx, 2, r)
	if err != nil || rep.Status != protocol.ExecStaleRef || input != "" {
		t.Fatal(rep, err, input)
	}
	frame, err := a.CaptureFrame(ctx, 2)
	if err != nil || frame.Width != 10 || frame.Height != 12 || frame.Epoch != 2 {
		t.Fatal(frame, err)
	}
	if _, err = a.ReadSandbox(ctx, "../evil"); err == nil {
		t.Fatal("accepted traversal")
	}
	if b, err := a.ReadSandbox(ctx, "data/file"); err != nil || string(b) != "ok" {
		t.Fatal(string(b), err)
	}
	events, n, err := a.DrainOSEvents(ctx, 2, 0)
	if err != nil || n != 1 || len(events) != 1 || events[0].Fields["kind"] != "native" {
		t.Fatal(events, n, err)
	}
	if events, n, err = a.DrainOSEvents(ctx, 2, n); err != nil || len(events) != 0 || n != 1 {
		t.Fatal(events, n, err)
	}
}
func TestInputAndFaultLog(t *testing.T) {
	for _, tc := range []struct {
		r    protocol.ActionRequest
		want string
	}{
		{protocol.ActionRequest{Kind: protocol.ActionKey, Key: "Back"}, "keyEvent Back"},
		{protocol.ActionRequest{Kind: protocol.ActionSwipe, From: &protocol.Rect{X: 2}, To: &protocol.Rect{Y: 9}}, "swipe 2 0 0 9"},
		{protocol.ActionRequest{Kind: protocol.ActionType, From: &protocol.Rect{X: 4}, Text: "a'b"}, "inputText 4 0 'a'\"'\"'b'"},
	} {
		args, err := inputArgs(tc.r)
		if err != nil || strings.Join(args, " ") != "shell uitest uiInput "+tc.want {
			t.Fatal(args, err)
		}
	}
	if _, err := inputArgs(protocol.ActionRequest{Kind: protocol.ActionKey, Key: "Back;ls"}); err == nil {
		t.Fatal("unsafe key")
	}
	e, ok := ParseFaultLog("Module name:demo\nError name:TypeError\nError message:broken\nPid:42")
	if !ok || e.Fields["kind"] != "ArkTS" || e.Fields["pid"] != "42" {
		t.Fatal(e)
	}
	if _, ok = ParseFaultLog("Reason: Normal exit"); ok {
		t.Fatal("unexpected crash")
	}
}

func TestFallbackAndDeploy(t *testing.T) {
	ctx := t.Context()
	a, err := NewHarmonyAdapter(provider.HDC{Target: "127.0.0.1:1234"}, protocol.EnvironmentRecipe{AppID: "org.example"})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 3, 7))); err != nil {
		t.Fatal(err)
	}
	var calls []string
	a.run = func(ctx context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "shell" && args[1] == "uitest" {
			return nil, os.ErrPermission
		}
		return []byte("success"), nil
	}
	a.FallbackFrame = func(context.Context) ([]byte, error) { return buf.Bytes(), nil }
	for id := uint64(1); id <= 2; id++ {
		frame, err := a.CaptureFrame(ctx, 12)
		if err != nil || frame.Width != 3 || frame.Height != 7 || frame.Epoch != 12 || frame.FrameID != id {
			t.Fatal(frame, err)
		}
	}
	for _, mode := range []protocol.DeployMode{protocol.DeployClean, protocol.DeployReinstall, protocol.DeployUpgrade, protocol.DeployHot} {
		calls = nil
		rep, err := a.DeployApp(ctx, "debug.hap", mode)
		if err != nil || !rep.Replaced || calls[len(calls)-1] != "install -r debug.hap" {
			t.Fatal(calls, err)
		}
		if mode == protocol.DeployClean && (len(calls) != 2 || calls[0] != "shell bm clean -n org.example -d") {
			t.Fatal(calls)
		}
	}
}

func TestReadOnlySQLite(t *testing.T) {
	ctx := t.Context()
	a, err := NewHarmonyAdapter(provider.HDC{Target: "127.0.0.1:1234"}, protocol.EnvironmentRecipe{AppID: "org.example"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Capabilities(ctx)["sqlite"].Status != protocol.CapConditional {
		t.Fatal("missing sqlite")
	}
	a.run = func(context.Context, ...string) ([]byte, error) { t.Fatal("unexpected HDC"); return nil, nil }
	for _, tc := range [][3]string{
		{"@other", "app.db", "select 1"}, {"", "../app.db", "select 1"}, {"", "/etc/passwd", "select 1"}, {"", "db;rm", "select 1"},
		{"", "app.db", "delete from items"}, {"", "app.db", "SELECT 1; DROP TABLE items"}, {"", "app.db", ".shell uname"},
	} {
		if _, err = a.QuerySQLiteReadOnly(ctx, tc[0], tc[1], tc[2]); err == nil {
			t.Fatal(tc)
		}
	}
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 required")
	}
	src := filepath.Join(t.TempDir(), "app.db")
	if b, err := exec.CommandContext(ctx, "sqlite3", "-init", os.DevNull, src, "PRAGMA journal_mode=WAL; CREATE TABLE items(id)").CombinedOutput(); err != nil {
		t.Fatal(err, string(b))
	}
	// Hold the writer open so the row exists only in the WAL during the pull.
	writerCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	writer := exec.CommandContext(writerCtx, "sqlite3", "-init", os.DevNull, "-batch", src)
	in, err := writer.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := writer.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); writer.Wait() }()
	if _, err = in.Write([]byte("INSERT INTO items VALUES (42);\nSELECT id FROM items;\n")); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || strings.TrimSpace(line) != "42" {
		t.Fatal(line, err)
	}
	var pulls []string
	var tmp string
	a.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] != "file" || args[1] != "recv" {
			t.Fatal(args)
		}
		pulls = append(pulls, args[2])
		suffix, ok := strings.CutPrefix(args[2], "/data/app/el2/100/database/org.example/entry/rdb/app.db")
		if !ok {
			return nil, os.ErrNotExist
		}
		if suffix == "" {
			tmp = args[3]
		}
		b, err := os.ReadFile(src + suffix)
		if err != nil {
			return nil, err
		}
		return nil, os.WriteFile(args[3], b, 0600)
	}
	rows, err := a.QuerySQLiteReadOnly(ctx, "@sandbox", "app.db", "WITH s AS (SELECT * FROM items) SELECT * FROM s;")
	if err != nil || len(rows) != 1 || rows[0]["id"] != float64(42) {
		t.Fatal(rows, err)
	}
	if len(pulls) != 3 || pulls[1] != pulls[0]+"-wal" || pulls[2] != pulls[0]+"-shm" {
		t.Fatal(pulls)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatal("leaked snapshot")
	}
	if _, err := a.QuerySQLiteReadOnly(ctx, "", "app.db", "WITH q AS (SELECT 1) DELETE FROM items"); err == nil {
		t.Fatal("write succeeded")
	}
}

func TestDeployInstallDiagnostics(t *testing.T) {
	const perm = "ohos.permission.READ_IMAGEVIDEO"
	const rejection = "[Info]App install path:...\nerror: failed to install bundle.\ncode:9568289\nerror: install parse profile prop check error: " + perm + "\n"
	exit := errors.New("exit status 1")
	for _, tc := range []struct {
		name, output string
		exit         error
		code         string
		perms        []string
		reason       string
	}{
		{"rejected", rejection, nil, "9568289", []string{perm}, "install parse profile prop check error"},
		{"nonzero", "\x1b[31merror:\x1b[0m bad\t\tprofile\x00code = 1234\n" + perm + " ohos.permission.CAMERA " + perm, exit, "1234", []string{perm, "ohos.permission.CAMERA"}, "error: bad profile"},
		{"nonzero overrides success", "install bundle successfully.", exit, "", nil, "install bundle successfully."},
		{"long output", strings.Repeat("progress ", 120) + rejection + strings.Repeat("后", 610), nil, "9568289", []string{perm}, "install parse profile prop check error"},
		{"mixed", "msg:install bundle successfully.\n[Fail] rejected", nil, "", nil, "[Fail] rejected"},
		{"error", "transfer success\nERROR: invalid package", nil, "", nil, "invalid package"},
		{"failure", "success\nFailed to install bundle", nil, "", nil, "Failed to install bundle"},
		{"no confirmation", "unsuccessful", nil, "", nil, "unsuccessful"},
		{"empty", "", nil, "", nil, "did not confirm"},
		{"installed", "msg:install bundle successfully.", nil, "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := HarmonyAdapter{run: func(_ context.Context, args ...string) ([]byte, error) {
				if strings.Join(args, " ") != "install -r old.hap" {
					t.Fatal(args)
				}
				return []byte(tc.output), tc.exit
			}}
			report, err := a.DeployApp(t.Context(), "old.hap", protocol.DeployUpgrade)
			if tc.reason == "" {
				if err != nil || !report.Replaced {
					t.Fatal(report, err)
				}
				return
			}
			var failure *InstallError
			if report.Replaced || !errors.As(err, &failure) || failure.Code != tc.code ||
				!slices.Equal(failure.Permissions, tc.perms) || failure.ExitError != tc.exit || tc.exit != nil && !errors.Is(err, tc.exit) {
				t.Fatal(report, err)
			}
			if !strings.Contains(failure.Summary, tc.reason) || utf8.RuneCountInString(failure.Summary) > 600 ||
				!utf8.ValidString(failure.Summary) || strings.ContainsAny(err.Error(), "\x1b\x00\r\n\t") {
				t.Fatal(err)
			}
			for _, part := range append(tc.perms, tc.reason, tc.code) {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("missing %q in %v", part, err)
				}
			}
		})
	}
}

// A share viewer sends a press and a release. A release in place taps and a
// release elsewhere swipes.
func TestRemotePointer(t *testing.T) {
	a, err := NewHarmonyAdapter(provider.HDC{Target: "127.0.0.1:1234"}, protocol.EnvironmentRecipe{AppID: "org.example"})
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	a.run = func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		return nil, nil
	}
	for _, e := range []protocol.RemoteInputEvent{
		{Kind: "pointer_down", X: 100, Y: 200}, {Kind: "pointer_move", X: 100, Y: 150}, {Kind: "pointer_up", X: 103, Y: 198},
		{Kind: "pointer_down", X: 100, Y: 600}, {Kind: "pointer_up", X: 100, Y: 100},
		{Kind: "wheel", X: 50, Y: 300, DeltaY: 120},
	} {
		if err := a.InjectRemoteInput(t.Context(), e); err != nil {
			t.Fatal(e, err)
		}
	}
	want := []string{"shell uitest uiInput click 103 198", "shell uitest uiInput swipe 100 600 100 100", "shell uitest uiInput swipe 50 300 50 180"}
	if !slices.Equal(calls, want) {
		t.Fatal(calls)
	}
}

// LaunchApp tries the main ability from bm dump, its short name and then
// EntryAbility, and reads aa start's output, as hdc reports success anyway.
func TestLaunchAbilities(t *testing.T) {
	const missing = "error: failed to start ability.\nError Code:10104001  Error Message:The specified ability does not exist"
	for _, tc := range []struct {
		dump    string
		started string // the ability that starts
		tried   []string
		err     string
	}{
		{`{"mainElementName": "com.ohos.calculator.CalculatorAbility"}`, "CalculatorAbility",
			[]string{"com.ohos.calculator.CalculatorAbility", "CalculatorAbility"}, ""},
		{`{"mainElementName": "EntryAbility"}`, "EntryAbility", []string{"EntryAbility"}, ""},
		{`{"mainElementName": "x;reboot"}`, "EntryAbility", []string{"EntryAbility"}, ""},
		{`error: bundle not found`, "none", []string{"EntryAbility"}, "10104001"},
	} {
		a, err := NewHarmonyAdapter(provider.HDC{Target: "127.0.0.1:1234"}, protocol.EnvironmentRecipe{AppID: "com.ohos.calculator"})
		if err != nil {
			t.Fatal(err)
		}
		var tried []string
		a.run = func(_ context.Context, args ...string) ([]byte, error) {
			switch args[1] {
			case "bm":
				return []byte(tc.dump), nil
			case "aa":
				tried = append(tried, args[4])
				if args[4] == tc.started {
					return []byte("start ability successfully.\n"), nil
				}
				return []byte(missing), nil
			case "pidof":
				return []byte("2629\n"), nil
			}
			return nil, errors.New("unexpected")
		}
		pid, err := a.LaunchApp(t.Context(), "com.ohos.calculator")
		if !slices.Equal(tried, tc.tried) || (tc.err == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.err) || err == nil && pid != 2629 {
			t.Errorf("%s: tried %v, pid %d, %v", tc.dump, tried, pid, err)
		}
	}
}

func TestFaultLogHistoryIsBounded(t *testing.T) {
	a, err := NewHarmonyAdapter(provider.HDC{Target: "emulator-7000"}, protocol.EnvironmentRecipe{AppID: "com.example.demo"})
	if err != nil {
		t.Fatal(err)
	}
	var records []string
	for i := range 600 {
		records = append(records, "----[faultlog]----\nFaultType:CppCrash\nReason:SIGSEGV\nPid:"+strconv.Itoa(i))
	}
	a.run = func(context.Context, ...string) ([]byte, error) {
		return []byte(strings.Join(records, "\n")), nil
	}
	events, cursor, err := a.DrainOSEvents(t.Context(), 1, 0)
	if err != nil || cursor != 600 || len(events) != maxFaultEvents {
		t.Fatalf("cursor=%d events=%d err=%v", cursor, len(events), err)
	}
	if events[0].Seq != 600-maxFaultEvents+1 {
		t.Fatalf("oldest kept seq = %d", events[0].Seq)
	}
	a.eventsMu.Lock()
	kept := len(a.events)
	a.eventsMu.Unlock()
	if kept != maxFaultEvents {
		t.Fatalf("kept %d events in memory", kept)
	}
	if events, next, err := a.DrainOSEvents(t.Context(), 1, cursor); err != nil || len(events) != 0 || next != cursor {
		t.Fatal(events, next, err)
	}
}

// writeHap builds a zip archive with the given entries, like a HAP package.
func writeHap(t *testing.T, dir, name string, entries map[string]string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for n, body := range entries {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err = zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHapBundleName(t *testing.T) {
	dir := t.TempDir()
	const bundle = "com.aliyun.tongyi4ohos"
	corrupt := filepath.Join(dir, "corrupt.hap")
	if err := os.WriteFile(corrupt, []byte("this is not a zip archive"), 0600); err != nil {
		t.Fatal(err)
	}
	// Valid JSON overall, but the entry passes the 1 MiB read bound.
	oversized := `{"app":{"bundleName":"` + bundle + `"},"pad":"` + strings.Repeat("x", (1<<20)+16) + `"}`
	for _, tc := range []struct{ name, artifact, want string }{
		{"stage model module.json", writeHap(t, dir, "stage.hap", map[string]string{"module.json": `{"app":{"bundleName":"` + bundle + `","bundleType":"app"}}`}), bundle},
		{"fa config.json", writeHap(t, dir, "fa.hap", map[string]string{"config.json": `{"app":{"bundleName":"com.ohos.old"}}`}), "com.ohos.old"},
		{"module wins over config", writeHap(t, dir, "both.hap", map[string]string{"module.json": `{"app":{"bundleName":"` + bundle + `"}}`, "config.json": `{"app":{"bundleName":"com.ohos.old"}}`}), bundle},
		{"no manifest", writeHap(t, dir, "bare.hap", map[string]string{"README.md": "hi"}), ""},
		{"no bundle name", writeHap(t, dir, "empty.hap", map[string]string{"module.json": `{"app":{}}`}), ""},
		{"invalid name", writeHap(t, dir, "bad.hap", map[string]string{"module.json": `{"app":{"bundleName":"not a bundle!"}}`}), ""},
		{"oversized manifest", writeHap(t, dir, "big.hap", map[string]string{"module.json": oversized}), ""},
		{"corrupt zip", corrupt, ""},
		{"missing file", filepath.Join(dir, "gone.hap"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := HapBundleName(tc.artifact); got != tc.want {
				t.Fatalf("HapBundleName(%q) = %q, want %q", tc.artifact, got, tc.want)
			}
		})
	}
}

func newDeployAdapter(t *testing.T, recipe string) *HarmonyAdapter {
	t.Helper()
	a, err := NewHarmonyAdapter(provider.HDC{Target: "127.0.0.1:1234"}, protocol.EnvironmentRecipe{AppID: recipe})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// A successful deploy hands the session the bundle the HAP declares, so
// launch, proc and stop agree with what was installed. Reading the manifest
// is local: it must not add a guest call or hold the install back.
func TestDeployFollowsHapBundle(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	const bundle = "com.aliyun.tongyi4ohos"
	hap := writeHap(t, dir, "app.hap", map[string]string{"module.json": `{"app":{"bundleName":"` + bundle + `"}}`})
	bare := writeHap(t, dir, "bare.hap", map[string]string{"README.md": "hi"})
	corrupt := filepath.Join(dir, "corrupt.hap")
	if err := os.WriteFile(corrupt, []byte("not a zip at all"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, recipe, artifact, out, wantReport, wantRecipe string
	}{
		{"matching id", bundle, hap, "install bundle successfully.", bundle, bundle},
		{"session default follows the hap", "com.example.app", hap, "install bundle successfully.", bundle, bundle},
		{"no manifest keeps the recipe", "org.example", bare, "install bundle successfully.", "org.example", "org.example"},
		{"corrupt zip still installs", "org.example", corrupt, "install bundle successfully.", "org.example", "org.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newDeployAdapter(t, tc.recipe)
			var calls []string
			a.run = func(_ context.Context, args ...string) ([]byte, error) {
				calls = append(calls, strings.Join(args, " "))
				if args[0] == "install" {
					return []byte(tc.out), nil
				}
				return []byte("42\n"), nil // pidof
			}
			rep, err := a.DeployApp(ctx, tc.artifact, protocol.DeployUpgrade)
			if err != nil || !rep.Replaced || rep.AppID != tc.wantReport || a.recipe.AppID != tc.wantRecipe {
				t.Fatal(rep, err, a.recipe.AppID)
			}
			if !slices.Equal(calls, []string{"install -r " + tc.artifact}) {
				t.Fatal(calls)
			}
			group, err := a.ProcessGroup(ctx, tc.wantReport)
			if err != nil || len(group.Members) != 1 || group.Members[0].PID != 42 {
				t.Fatal(group, err)
			}
		})
	}
}

// An empty session asks proc about "", and deserves the real reason: nothing
// is installed, and after a rejected install the reason names the code and
// the permission parseInstallResult already pulled out.
func TestProcWithoutApp(t *testing.T) {
	ctx := t.Context()
	const (
		bundle = "com.aliyun.tongyi4ohos"
		perm   = "ohos.permission.READ_IMAGEVIDEO"
		// hdc reports the rejection with exit status zero.
		failOut = "[Fail] failed to install.\ncode:9568289\nerror: install parse profile prop check error: " + perm + "\n"
	)
	dir := t.TempDir()
	hap := writeHap(t, dir, "app.hap", map[string]string{"module.json": `{"app":{"bundleName":"` + bundle + `"}}`})

	t.Run("never deployed", func(t *testing.T) {
		a := newDeployAdapter(t, "com.example.app")
		a.run = func(context.Context, ...string) ([]byte, error) {
			t.Fatal("unexpected hdc call")
			return nil, nil
		}
		_, err := a.ProcessGroup(ctx, "")
		if err == nil || !strings.Contains(err.Error(), "no app is deployed in this session") {
			t.Fatalf("ProcessGroup(\"\") = %v", err)
		}
		if strings.Contains(err.Error(), "last install") {
			t.Fatalf("no install was attempted: %v", err)
		}
	})

	t.Run("after a rejected install", func(t *testing.T) {
		// The registry default, as a session created without --app-id holds it.
		a := newDeployAdapter(t, "com.example.app")
		a.run = func(_ context.Context, args ...string) ([]byte, error) {
			if args[0] != "install" {
				t.Fatalf("unexpected hdc call: %v", args)
			}
			return []byte(failOut), nil
		}
		rep, err := a.DeployApp(ctx, hap, protocol.DeployUpgrade)
		var installErr *InstallError
		if !errors.As(err, &installErr) || installErr.Code != "9568289" || rep.Replaced {
			t.Fatalf("DeployApp = %v, %v", rep, err)
		}
		// The manifest name never reaches the session after a rejection.
		if a.recipe.AppID != "com.example.app" {
			t.Fatalf("recipe rebound to %q after a failed install", a.recipe.AppID)
		}
		_, err = a.ProcessGroup(ctx, "")
		for _, want := range []string{"no app is deployed in this session", "last install", installErr.Code, perm} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("ProcessGroup(\"\") = %v, want it to name %q", err, want)
			}
		}
	})
}

func TestFaultLogLastFatalMessage(t *testing.T) {
	native := "----[faultlog]----\nFaultType:CppCrash\nReason:SIGSEGV\n" +
		"Pid:2629\nUid:20020216\n" +
		"LastFatalMessage:cannot load com.huawei.hms.mapservice.kit/mapLibrary\n" +
		"/data/log/faultlog/faultlogger/cppcrash-2629.txt\n"
	plain := "----[faultlog]----\nFaultType:JsError\nName:Error\nErrorMessage:boom\n"
	for _, tc := range []struct {
		name, log, wantKind, wantModule, wantSummary, wantRef string
	}{
		{"names the missing package", native, "native", "com.huawei.hms.mapservice.kit", "cannot load com.huawei.hms.mapservice.kit/mapLibrary", "/data/log/faultlog/faultlogger/cppcrash-2629.txt"},
		{"without a fatal message", plain, "ArkTS", "", "boom", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok := ParseFaultLog(tc.log)
			if !ok {
				t.Fatal("ParseFaultLog rejected the record")
			}
			if ev.Fields["kind"] != tc.wantKind || ev.Category != "crash" || ev.EvidenceRef != tc.wantRef {
				t.Fatalf("kind=%q category=%q evidence=%q", ev.Fields["kind"], ev.Category, ev.EvidenceRef)
			}
			if ev.Fields["missingmodule"] != tc.wantModule {
				t.Fatalf("missingmodule = %q, want %q", ev.Fields["missingmodule"], tc.wantModule)
			}
			if !strings.Contains(ev.Summary, tc.wantSummary) {
				t.Fatalf("summary %q does not name %q", ev.Summary, tc.wantSummary)
			}
		})
	}
}
