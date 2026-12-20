package android

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	p "clivm/internal/protocol"
)

func TestSerial(t *testing.T) {
	for _, s := range []string{"1a5565ef", "ba22012f", "", "example.invalid:5555", "emulator-", "emulator-5554\n", "emulator-０", "emulator-3 -d"} {
		if !errors.Is(ValidateEmulatorSerial(s), ErrNonEmulatorSerialRefused) {
			t.Fatal(s)
		}
		a := Adapter{Serial: s, Run: func(context.Context, string, ...string) ([]byte, error) { t.Fatal("spawned"); return nil, nil }}
		if _, err := a.CaptureFrame(t.Context(), 1); !errors.Is(err, ErrNonEmulatorSerialRefused) {
			t.Fatal(err)
		}
	}
}

func TestTransport(t *testing.T) {
	ctx := t.Context()
	a, err := NewAdapter("emulator-5554", "com.test.app")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 7, 9)))
	dump := []byte(`<hierarchy><node class="FrameLayout" bounds="[0,0][60,60]"><node class="android.widget.Button" text="Go" clickable="true" enabled="true" bounds="[10,20][30,40]"/></node></hierarchy>UI dumped`)
	var calls []string
	a.Run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "adb" || !slices.Equal(args[:2], []string{"-s", "emulator-5554"}) {
			t.Fatal(bin, args)
		}
		line := strings.Join(args[2:], " ")
		calls = append(calls, line)
		switch {
		case line == "exec-out screencap -p":
			return buf.Bytes(), nil
		case strings.HasPrefix(line, "exec-out uiautomator"):
			return dump, nil
		case strings.Contains(line, "run-as com.test.app") && strings.Contains(line, ".backup"):
			if len(args) != 8 || !slices.Equal(args[2:7], []string{"exec-out", "run-as", "com.test.app", "sh", "-c"}) ||
				!strings.HasPrefix(args[7], "set -e;") || strings.Contains(args[7], "SELECT") {
				t.Fatalf("expected a single unquoted backup script without caller SQL, got %q", args)
			}
			path := filepath.Join(t.TempDir(), "backup.db")
			if err := exec.Command("sqlite3", "-init", os.DevNull, path, "CREATE TABLE orders(id); INSERT INTO orders VALUES(42)").Run(); err != nil {
				t.Fatal(err)
			}
			return os.ReadFile(path)
		}
		return nil, nil
	}
	a.BindSession("lab")
	f, err := a.CaptureFrame(ctx, 1)
	if err != nil || f.SessionID != "lab" || f.Height != 9 {
		t.Fatal(f, err)
	}
	s, err := a.InspectUI(ctx, 1, p.UIQuery{})
	if err != nil || len(s.Nodes) != 1 || s.Nodes[0].Ref != "@e1" {
		t.Fatal(s, err)
	}
	_, err = a.PerformAction(ctx, 1, p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Ref: "@e1"}})
	if err != nil || !slices.Contains(calls, "shell input tap 20 30") {
		t.Fatal(calls, err)
	}
	for _, e := range []p.RemoteInputEvent{{Kind: "text", Text: "hello world"}, {Kind: "wheel", X: 1, Y: 5, DeltaY: 2},
		{Kind: "pointer_down", X: 300, Y: 900}, {Kind: "pointer_up", X: 300, Y: 200}, {Kind: "pointer_down", X: 40, Y: 50}, {Kind: "pointer_up", X: 41, Y: 52}} {
		if err := a.InjectRemoteInput(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Contains(calls, "shell input text 'hello%sworld'") || !slices.Contains(calls, "shell input swipe 1 5 1 3 350") ||
		!slices.Contains(calls, "shell input swipe 300 900 300 200 350") || !slices.Contains(calls, "shell input tap 41 52") {
		t.Fatal(calls)
	}
	rows, err := a.QuerySQLiteReadOnly(ctx, "@sandbox", "databases/app.db", "SELECT id FROM orders")
	if err != nil || rows[0]["id"] != float64(42) {
		t.Fatal(rows, err)
	}
	if _, err = a.QuerySQLiteReadOnly(ctx, "@sandbox", "../x", "SELECT 1"); err == nil {
		t.Fatal("escaped sandbox")
	}
	if _, err = a.QuerySQLiteReadOnly(ctx, "@sandbox", "app.db;echo", "SELECT 1"); err == nil {
		t.Fatal("accepted shell syntax in database name")
	}
	if _, err = a.QuerySQLiteReadOnly(ctx, "@sandbox", "app.db", "SELECT 1; DELETE FROM orders"); err == nil {
		t.Fatal("accepted multiple statements")
	}
}

func TestSDKToolOrder(t *testing.T) {
	dir := t.TempDir()
	root, home := filepath.Join(dir, "root"), filepath.Join(dir, "sdk")
	t.Setenv("PATH", dir)
	t.Setenv("ANDROID_SDK_ROOT", root)
	t.Setenv("ANDROID_HOME", home)
	t.Setenv("HOME", dir)
	for _, bin := range []string{
		filepath.Join(dir, "Library", "Android", "sdk", "platform-tools", "adb"),
		filepath.Join(home, "platform-tools", "adb"),
		filepath.Join(root, "platform-tools", "adb"),
		filepath.Join(dir, "adb"),
	} {
		if err := os.MkdirAll(filepath.Dir(bin), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, nil, 0700); err != nil {
			t.Fatal(err)
		}
		if got, err := LookupSDKTool("platform-tools", "adb"); err != nil || got != bin {
			t.Fatal(got, err)
		}
	}
}

func TestControlValues(t *testing.T) {
	dump := []byte(`<hierarchy>
<node class="android.widget.Switch" checked="true" bounds="[1,2][3,4]"/>
<node class="android.widget.CheckBox" checked="false" bounds="[1,2][3,4]"/>
<node class="android.widget.ToggleButton" bounds="[1,2][3,4]"/>
<node class="Custom" checkable="true" checked="true" bounds="[1,2][3,4]"/>
<node class="android.widget.EditText" text="walk home" resource-id="com.clivm.verifylab:id/input_task" bounds="[1,2][3,4]"/>
</hierarchy>`)
	s, err := ParseUI(dump, 1, p.UIQuery{Interactive: true})
	if err != nil || len(s.Nodes) != 5 {
		t.Fatal(s, err)
	}
	for i, want := range []string{"switch:on", "checkbox:off", "switch:off", "switch:on", "textbox:walk home"} {
		n := s.Nodes[i]
		if n.Role+":"+n.Value != want {
			t.Fatal(n)
		}
	}
	if n := s.Nodes[4]; n.Name != n.Value || n.TestID != "com.clivm.verifylab:id/input_task" {
		t.Fatal(n)
	}
}

func TestLabActions(t *testing.T) {
	const id = "com.clivm.verifylab:id/input_task"
	dump := []byte(`<hierarchy><node class="android.widget.EditText" enabled="true" resource-id="` + id + `" bounds="[10,20][50,60]"/></hierarchy>`)
	var inputs []string
	a := Adapter{Serial: "emulator-5554", Run: func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "adb" || args[0] != "-s" || args[1] != "emulator-5554" {
			t.Fatal(bin, args)
		}
		if args[2] == "exec-out" {
			return dump, nil
		}
		inputs = append(inputs, strings.Join(args[2:], " "))
		return nil, nil
	}}
	check := func(r p.ActionRequest, want ...string) {
		t.Helper()
		inputs = nil
		report, err := a.PerformAction(t.Context(), 1, r)
		if err != nil || report.Status != p.ExecApplied || !slices.Equal(inputs, want) {
			t.Fatal(r, report, inputs, err)
		}
	}
	for key, code := range map[string]string{"Back": "4", "BACK": "4", "Escape": "4", "ENTER": "66", "Enter": "66", "Tab": "61", "TAB": "61", "Backspace": "67", "Delete": "67", "KEYCODE_HOME": "'KEYCODE_HOME'"} {
		check(p.ActionRequest{Kind: p.ActionKey, Key: key}, "shell input keyevent "+code)
	}
	target := p.Selector{TestID: "input_task"}
	check(p.ActionRequest{Kind: p.ActionType, Target: target, Text: "Sam's $5 & tea"}, "shell input tap 30 40", `shell input text 'Sam'\''s%s$5%s&%stea'`)
	check(p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: id}}, "shell input tap 30 40")
	to := &p.Rect{X: 42, Y: 9}
	check(p.ActionRequest{Kind: p.ActionScroll, Target: target, To: to}, "shell input swipe 30 40 42 9 350")
	check(p.ActionRequest{Kind: p.ActionSwipe, Target: target, From: &p.Rect{X: 12, Y: 90}, To: to}, "shell input swipe 12 90 42 9 350")
	for _, bad := range []string{"task", "another.app:id/input_task"} {
		inputs = nil
		report, err := a.PerformAction(t.Context(), 1, p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: bad}})
		if err != nil || report.Status != p.ExecStaleRef || len(inputs) > 0 {
			t.Fatal(report, inputs, err)
		}
	}
}

func TestHotDeploy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.apk")
	var calls []string
	a := Adapter{Serial: "emulator-5556", Package: "dev.demo"}
	failFast := true
	a.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "adb" || args[0] != "-s" || args[1] != a.Serial {
			t.Fatal(bin, args)
		}
		cmd := strings.Join(args[2:], " ")
		calls = append(calls, cmd)
		if cmd == "install -r --fastdeploy "+path && failFast {
			return nil, errors.New("unsupported")
		}
		if cmd == "shell pidof -s dev.demo" {
			return []byte("1234"), nil
		}
		return nil, nil
	}
	check := func(mode p.DeployMode, contents string, replaced bool, want ...string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		calls = nil
		rep, err := a.DeployApp(t.Context(), path, mode)
		want = append(want,
			"shell cmd package resolve-activity --brief -c android.intent.category.LAUNCHER dev.demo",
			"shell am start -W -a android.intent.action.MAIN -c android.intent.category.LAUNCHER -p dev.demo",
			"shell pidof -s dev.demo")
		if err != nil || rep.PID != 1234 || rep.Replaced != replaced || !slices.Equal(calls, want) ||
			rep.BuildID != fmt.Sprintf("%x", sha256.Sum256([]byte(contents))) {
			t.Fatal(rep, calls, err)
		}
	}
	check(p.DeployUpgrade, "first", true, "install -r "+path)
	check("hot", "first", false, "shell am force-stop dev.demo")
	check("hot", "second", true, "install -r --fastdeploy "+path, "install -r "+path)
	check("hot", "second", false, "shell am force-stop dev.demo")
	failFast = false
	check("hot", "third", true, "install -r --fastdeploy "+path)
}

func TestLaunchAppResolution(t *testing.T) {
	const implicit = "-a android.intent.action.MAIN -c android.intent.category.LAUNCHER -p dev.demo"
	for _, tc := range []struct {
		name, output string
		err          error
		want         string
	}{
		{"relative", "dev.demo/.Old\r\n  dev.demo/.MainActivity\r\n\n", nil, "-n dev.demo/.MainActivity"},
		{"qualified", "priority=0\ndev.demo/dev.demo.MainActivity\n", nil, "-n dev.demo/dev.demo.MainActivity"},
		{"unavailable", "dev.demo/.Main", errors.New("unsupported"), implicit},
		{"no activity", "No activity found", nil, implicit},
		{"other package", "other.app/.Main", nil, implicit},
		{"unsafe class", "dev.demo/.Main;echo", nil, implicit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := Adapter{Serial: "emulator-5554", Package: "dev.demo", AutoInject: true}
			var calls []string
			a.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				calls = append(calls, strings.Join(args[2:], " "))
				switch args[3] {
				case "cmd":
					return []byte(tc.output), tc.err
				case "pidof":
					return []byte("42"), nil
				}
				return nil, nil
			}
			pid, err := a.LaunchApp(t.Context(), a.Package)
			want := []string{
				"shell cmd package resolve-activity --brief -c android.intent.category.LAUNCHER dev.demo",
				"shell am start -W " + tc.want + " --es clivm_bridge_port 7734",
				"shell pidof -s dev.demo",
			}
			if err != nil || pid != 42 || !slices.Equal(calls, want) {
				t.Fatal(pid, err, calls)
			}
		})
	}
}

func TestLaunchAppStartError(t *testing.T) {
	a := Adapter{Serial: "emulator-5554"}
	a.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch args[3] {
		case "am":
			return []byte("Starting: Intent\nError: Activity not started, unable to resolve Intent\n"), nil
		case "pidof":
			t.Fatal("checked PID after failed launch")
		}
		return nil, nil
	}
	if _, err := a.LaunchApp(t.Context(), "dev.demo"); err == nil || !strings.Contains(err.Error(), "unable to resolve Intent") {
		t.Fatal(err)
	}
}

func TestLaunchAppPID(t *testing.T) {
	missing := errors.New("exit status 1")
	for _, tc := range []struct {
		name               string
		wantCalls, wantPID int
		wantErr            error
	}{
		{"delayed", 2, 42, nil},
		{"absent", 10, 0, missing},
		{"canceled", 1, 0, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				a := Adapter{Serial: "emulator-5554"}
				calls := 0
				a.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
					if args[3] != "pidof" {
						return nil, nil
					}
					calls++
					if tc.wantErr == context.Canceled {
						cancel()
					}
					if tc.wantPID != 0 && calls == 2 {
						return []byte("42"), nil
					}
					return nil, missing
				}
				start := time.Now()
				pid, err := a.LaunchApp(ctx, "dev.demo")
				if pid != tc.wantPID || !errors.Is(err, tc.wantErr) || calls != tc.wantCalls ||
					time.Since(start) != time.Duration(tc.wantCalls-1)*100*time.Millisecond {
					t.Fatal(pid, err, calls, time.Since(start))
				}
			})
		})
	}
}

func TestClockSkew(t *testing.T) {
	for _, tc := range []struct {
		output  string
		wantMS  int64
		precise bool
	}{
		{"1797074400123\r\n", 1797074400123, true},
		{"1797074400\n", 1797074400000, false},
		{"1797074400%3N", 1797074400000, false},
		{"", 1797074400000, false},
	} {
		a := Adapter{Serial: "emulator-5554"}
		var calls []string
		a.Run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			calls = append(calls, strings.Join(args[2:], " "))
			switch {
			case args[4] == "+%s":
				return []byte("1797074400"), nil
			case tc.output == "":
				return nil, errors.New("unsupported format")
			}
			return []byte(tc.output), nil
		}
		want := []string{"shell date +%s%3N"}
		if !tc.precise {
			want = append(want, "shell date +%s")
		}
		before := time.Now().UnixMilli()
		skew, err := a.ClockSkew(t.Context())
		after := time.Now().UnixMilli()
		// The guest clock is days behind. A whole-second reading may be up
		// to 999 ms later than it says.
		slack := int64(0)
		if !tc.precise {
			slack = 999
		}
		if err != nil || skew < tc.wantMS-after+slack || skew > tc.wantMS-before+slack || !slices.Equal(calls, want) {
			t.Fatal(tc.output, skew, calls, err)
		}
	}
}

func TestOptInBridgeLaunch(t *testing.T) {
	a, err := NewAdapter("emulator-5554", "dev.demo.app")
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		a.AutoInject = enabled
		var launched bool
		a.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
			if bin != "adb" || !slices.Equal(args[:2], []string{"-s", a.Serial}) {
				t.Fatal(bin, args)
			}
			if len(args) > 3 && args[3] == "am" {
				launched = true
				if strings.HasSuffix(strings.Join(args, " "), "--es clivm_bridge_port 7734") != enabled {
					t.Fatal(args)
				}
			}
			return []byte("42"), nil
		}
		if pid, err := a.LaunchApp(t.Context(), a.Package); err != nil || pid != 42 || !launched {
			t.Fatal(pid, err)
		}
	}
}

func TestBridgeForwardLifecycle(t *testing.T) {
	a, err := NewAdapter("emulator-5554", "dev.demo.app")
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	a.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "adb" || !slices.Equal(args[:2], []string{"-s", a.Serial}) {
			t.Fatal(bin, args)
		}
		calls = append(calls, strings.Join(args[2:], " "))
		return []byte("12345\n"), nil
	}
	if _, err := a.ForwardAppBridge(t.Context()); err == nil {
		t.Fatal("missing opt-in")
	}
	a.AutoInject = true
	if addr, err := a.ForwardAppBridge(t.Context()); err != nil || addr != "http://127.0.0.1:12345" {
		t.Fatal(addr, err)
	}
	if err := a.CloseAppBridge(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"wait-for-device", "forward tcp:0 tcp:7734", "forward --remove tcp:12345"}) {
		t.Fatal(calls)
	}
}
