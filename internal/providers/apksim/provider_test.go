package apksim

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	adapter "clivm/internal/adapters/apksim"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv("CLIVM_FAKE_APKSIM"); mode != "" {
		os.Exit(fake(mode))
	}
	os.Exit(m.Run())
}

// fake speaks as apksim 0.103.0 does. The APK's text is its package name.
func fake(mode string) int {
	arg := func(name string) string {
		if i := slices.Index(os.Args, name); i >= 0 {
			return os.Args[i+1]
		}
		return ""
	}
	say := func(format string, args ...any) { fmt.Fprintf(os.Stderr, "[apksim] "+format+"\n", args...) }
	if os.Getenv("APKSIM_CONFIG_OF_THE_USER") != "" || os.Getenv("APKSIM_STANDBY") != "0" || !slices.Contains(os.Args, "--headless") {
		say("exit 2: bad environment")
		return 2
	}
	apk, err := os.ReadFile(os.Args[len(os.Args)-1])
	if err != nil {
		say("exit 2: %v", err)
		return 2
	}
	pkg := strings.TrimSpace(string(apk))
	token, _ := os.ReadFile(arg("--control-token-file"))
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 2
	}
	say("control port %d", ln.Addr().(*net.TCPAddr).Port)
	data := filepath.Join(os.Getenv("APKSIM_HOME"), "cache", "data", pkg, arg("--data-slots")+"-0")
	os.MkdirAll(filepath.Join(data, "databases"), 0700)
	os.MkdirAll(data+".device", 0700)
	if mode == "crash" {
		fmt.Fprintln(os.Stderr, "java.lang.IllegalStateException: no such table")
		fmt.Fprintln(os.Stderr, "\tat com.example.Main.onCreate(Main.java:7)")
		say("exit 10: the app crashed (FATAL EXCEPTION above)")
		return 10
	}
	say("data slot %s pid %d", data, os.Getpid())
	if mode == "hang" {
		time.Sleep(time.Minute)
	}
	say("first-frame            1030 ms")
	for {
		c, err := ln.Accept()
		if err != nil {
			return 1
		}
		r := bufio.NewReader(c)
		if line, _ := r.ReadString('\n'); line != "auth "+string(token) {
			fmt.Fprintln(c, "error: this control channel wants `auth TOKEN` first (--control-token-file)")
			c.Close()
			continue
		}
		line, _ := r.ReadString('\n')
		fmt.Fprintln(c, "ok")
		switch cmd, rest, _ := strings.Cut(strings.TrimSpace(line), " "); cmd {
		case "quit":
			if mode != "stubborn" {
				say("exit 0: quit command")
				return 0
			}
		case "tap":
			if rest == "6 6" {
				say("exit 10: the app crashed (FATAL EXCEPTION above)")
				return 10
			}
			fmt.Fprintln(c, "ok")
		case "shot":
			f, _ := os.Create(rest)
			png.Encode(f, image.NewGray(image.Rect(0, 0, 4, 8)))
			f.Close()
			fmt.Fprintln(c, "ok")
		default:
			fmt.Fprintln(c, "unknown command: "+cmd)
		}
		c.Close()
	}
}

func fixture(t *testing.T, mode string) *Provider {
	t.Setenv("CLIVM_FAKE_APKSIM", mode)
	t.Setenv("APKSIM_CONFIG_OF_THE_USER", "1")
	return New(os.Args[0], filepath.Join(t.TempDir(), "state [1]"))
}

func create(t *testing.T, r *Provider, id, pkg string) (*adapter.Adapter, *providers.InstanceHandle, string) {
	t.Helper()
	h, err := r.Create(t.Context(), providers.InstanceSpec{InstanceID: id, WorkDir: filepath.Join(t.TempDir(), "work dir"), Recipe: p.EnvironmentRecipe{AppID: pkg}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Destroy(context.Background(), id); err != nil {
			t.Error(err)
		}
	})
	a, err := r.Adapter(id)
	if err != nil {
		t.Fatal(err)
	}
	apk := filepath.Join(t.TempDir(), "build.apk")
	if err := os.WriteFile(apk, []byte(pkg), 0600); err != nil {
		t.Fatal(err)
	}
	return a, h, apk
}

func TestSessions(t *testing.T) {
	r := fixture(t, "ok")
	ctx := t.Context()
	a, h, apk := create(t, r, "a", "com.example.a")
	b, _, other := create(t, r, "b", "com.example.a")
	if f, err := a.CaptureFrame(ctx, 1); err != nil || f.Width != 822 {
		t.Fatal("no picture before the app starts", f, err)
	}
	if _, err := a.LaunchApp(ctx, "com.example.a"); err == nil || !strings.Contains(err.Error(), "--artifact") {
		t.Fatal(err)
	}
	for _, d := range []struct {
		*adapter.Adapter
		apk string
	}{{a, apk}, {b, other}} {
		rep, err := d.DeployApp(ctx, d.apk, p.DeployUpgrade)
		if err != nil || rep.PID == 0 || !rep.Replaced {
			t.Fatal(rep, err)
		}
	}
	sa, sb := a.App.State(), b.App.State()
	if !sa.Running || !sb.Running || sa.PID == sb.PID || sa.DataDir == sb.DataDir || sa.Package != "com.example.a" {
		t.Fatal(sa, sb)
	}
	if f, err := a.CaptureFrame(ctx, 1); err != nil || f.Width != 4 || f.Height != 8 {
		t.Fatal(f, err)
	}
	if pid, err := a.LaunchApp(ctx, "com.example.a"); err != nil || pid != sa.PID {
		t.Fatal("launching an app that runs must leave it alone", pid, err)
	}
	if _, err := a.App.Command(ctx, "tap 1 1\nquit"); err == nil {
		t.Fatal("sent two commands")
	}
	if _, err := a.App.Command(ctx, "nonsense"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
	i, _ := r.instance("a")
	proc, _ := i.current()
	if _, err := adapter.Send(ctx, proc.port, "wrong", "tap 1 1"); err == nil || !strings.Contains(err.Error(), "auth") {
		t.Fatal(err)
	}
	if key, err := base64.RawURLEncoding.DecodeString(i.token); err != nil || len(key) != 32 {
		t.Fatal(i.token)
	}

	// Clearing one session's data leaves the other's.
	for file, dir := range map[string]string{"mine": sa.DataDir, "theirs": sb.DataDir} {
		if err := os.WriteFile(filepath.Join(dir, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Reset(ctx, "a", p.ResetAppData); err != nil {
		t.Fatal(err)
	}
	if s := a.App.State(); s.Running || s.Crashed {
		t.Fatal(s)
	}
	if _, err := os.Stat(sa.DataDir); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sb.DataDir, "theirs")); err != nil || !b.App.State().Running {
		t.Fatal(err)
	}
	if pid, err := a.LaunchApp(ctx, "com.example.a"); err != nil || pid == sa.PID {
		t.Fatal(pid, err)
	}
	if err := errors.Join(r.Destroy(ctx, "a"), r.Destroy(ctx, "a")); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{h.WorkDir, sa.DataDir, sa.DataDir + ".device"} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Error("left behind", gone, err)
		}
	}
	if _, err := os.Stat(sb.DataDir); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Command(ctx, "tap 1 1"); err == nil {
		t.Fatal("the app of an ended session answers")
	}
}

func TestCrash(t *testing.T) {
	r := fixture(t, "ok")
	ctx := t.Context()
	a, _, apk := create(t, r, "a", "com.example.a")
	if _, err := a.DeployApp(ctx, apk, ""); err != nil {
		t.Fatal(err)
	}
	if events, _, err := a.DrainOSEvents(ctx, 1, 5); err != nil || len(events) != 0 {
		t.Fatal(events, err)
	}
	_, err := a.PerformAction(ctx, 1, p.ActionRequest{Kind: p.ActionTap, From: &p.Rect{X: 6, Y: 6}})
	if err == nil || !strings.Contains(err.Error(), "status 10") || !strings.Contains(err.Error(), "the app crashed") {
		t.Fatal(err)
	}
	g, err := a.ProcessGroup(ctx, "com.example.a")
	if err != nil || g.Members[0].Running || g.Members[0].ExitClass != p.ExitCrash || g.Members[0].ExitCode != 10 {
		t.Fatal(g, err)
	}
	events, cursor, err := a.DrainOSEvents(ctx, 1, 5)
	if err != nil || len(events) != 1 || cursor != 6 || events[0].Seq != 6 || events[0].Category != "crash" {
		t.Fatal(events, cursor, err)
	}
	if events, _, _ = a.DrainOSEvents(ctx, 1, cursor); len(events) != 0 {
		t.Fatal("reported twice", events)
	}
	if _, err := a.LaunchApp(ctx, "com.example.a"); err != nil {
		t.Fatal(err)
	}
}

func TestCrashAtStart(t *testing.T) {
	r := fixture(t, "crash")
	a, _, apk := create(t, r, "a", "com.example.a")
	_, err := a.DeployApp(t.Context(), apk, "")
	if err == nil {
		t.Fatal("started")
	}
	for _, want := range []string{"status 10", "before its first picture", "no such table"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q missing from %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "Main.java") {
		t.Error("stack frames hide the message", err)
	}
}

func TestWrongPackage(t *testing.T) {
	r := fixture(t, "ok")
	a, _, apk := create(t, r, "a", "com.example.a")
	a.Package = "com.example.other"
	if _, err := a.DeployApp(t.Context(), apk, ""); err == nil || !strings.Contains(err.Error(), "com.example.a, not com.example.other") {
		t.Fatal(err)
	}
	if a.App.State().Running {
		t.Fatal("another app runs on")
	}
}

func TestDestroyWhileLaunching(t *testing.T) {
	r := fixture(t, "hang")
	a, _, apk := create(t, r, "a", "com.example.a")
	failed := make(chan error, 1)
	go func() {
		_, err := a.DeployApp(context.Background(), apk, "")
		failed <- err
	}()
	for a.App.State().Package == "" {
		time.Sleep(5 * time.Millisecond)
	}
	start := time.Now()
	if err := r.Destroy(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatal(took)
	}
	if err := <-failed; err == nil {
		t.Fatal("launched in an ended session")
	}
}

func TestStubborn(t *testing.T) {
	r := fixture(t, "stubborn")
	a, _, apk := create(t, r, "a", "com.example.a")
	if _, err := a.DeployApp(t.Context(), apk, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.StopApp(t.Context(), ""); err != nil || a.App.State().Running {
		t.Fatal(err)
	}
}

func TestRefusals(t *testing.T) {
	r := New("", t.TempDir())
	if _, err := r.Create(t.Context(), providers.InstanceSpec{InstanceID: "a", CheckpointPath: "/x"}); err == nil || !strings.Contains(err.Error(), "android-avd") {
		t.Fatal(err)
	}
	if err := r.Available(); err == nil {
		t.Fatal("available without a binary")
	}
	if !r.OptIn() {
		t.Fatal("takes sessions that ask for Android")
	}
}
