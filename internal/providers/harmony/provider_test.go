package harmony

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/providers"
)

func TestTargets(t *testing.T) {
	for _, s := range []string{"127.0.0.1:1", "127.0.0.1:65535", "emulator-5554"} {
		if err := ValidateTarget(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{"", "ABC1234", "192.168.0.8:1234", "localhost:123", "127.0.0.1:65536", "127.0.0.1:0", "emulator-0002", "emulator-", "emulator-4\n", "127.0.0.1:2;ls", "emulator-+42", "-t"} {
		if err := ValidateTarget(s); err == nil {
			t.Errorf("accepted %q", s)
		}
		if _, err := (HDC{Path: "/usr/bin/true", Target: s}).Run(t.Context(), "shell", "date"); err == nil {
			t.Fatal("unsafe target reached command")
		}
	}
}

func TestInstanceClone(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin cp -c")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "base")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "data"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	p := NewHarmonyProvider(Config{Tools: Tools{Emulator: "/usr/bin/true", HDC: "/usr/bin/true"}, Name: "Phone", Target: "127.0.0.1:7070"})
	h, err := p.Create(t.Context(), providers.InstanceSpec{InstanceID: "one", TemplateDir: src, WorkDir: dir, Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetHarmonyOS}})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(p.args(p.instances["one"]), " ")
	if !strings.Contains(args, "-noWindow") || !strings.Contains(args, "-instancePath "+h.Metadata["instancePath"]) || !strings.Contains(args, "-hdcport 7070") {
		t.Fatal(args)
	}
	if err = os.WriteFile(filepath.Join(h.Metadata["instancePath"], "data"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	saved := t.TempDir()
	if _, err = p.SaveSnapshot(t.Context(), "one", saved, providers.SnapshotSaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = p.Destroy(t.Context(), "one"); err != nil {
		t.Fatal(err)
	}
	fork, err := p.Create(t.Context(), providers.InstanceSpec{InstanceID: "copy", CheckpointPath: saved, WorkDir: dir, Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetHarmonyOS}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy(t.Context(), "copy")
	state := filepath.Join(fork.Metadata["instancePath"], "data")
	if b, err := os.ReadFile(state); err != nil || string(b) != "private" {
		t.Fatal(string(b), err)
	}
	if err = os.WriteFile(state, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(saved, "instance", "data")); err != nil || string(b) != "private" {
		t.Fatal(string(b), err)
	}
	b, err := os.ReadFile(filepath.Join(src, "data"))
	if err != nil || string(b) != "original" {
		t.Fatal(string(b), err)
	}
}

func TestHDCAlwaysSelectsTarget(t *testing.T) {
	h := HDC{Path: "/bin/echo", Target: "127.0.0.1:9020"}
	b, err := h.Run(t.Context(), "shell", "uitest", "dumpLayout")
	if err != nil || string(b) != "-t 127.0.0.1:9020 shell uitest dumpLayout\n" {
		t.Fatalf("command %q, error %v", b, err)
	}
}

func TestHDCFailureOutput(t *testing.T) {
	h := HDC{Path: filepath.Join(t.TempDir(), "fake-hdc"), Target: "127.0.0.1:9020"}
	script := `#!/bin/sh
[ "$*" = "-t 127.0.0.1:9020 install -r old.hap" ] || exit 2
printf '[Fail] %0600d\n' 1
echo 'error: rejected code:9568289' >&2
exit "$FAKE_EXIT"
`
	if err := os.WriteFile(h.Path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"0", "1"} {
		t.Setenv("FAKE_EXIT", status)
		out, err := h.Run(t.Context(), "install", "-r", "old.hap")
		var failure *HDCError
		if !errors.As(err, &failure) || (failure.ExitError == nil) != (status == "0") {
			t.Fatal(err)
		}
		for _, part := range []string{"[Fail]", "error: rejected code:9568289"} {
			if !strings.Contains(string(out), part) || !strings.Contains(err.Error(), part) {
				t.Fatalf("missing %q in %q or %v", part, out, err)
			}
		}
	}
}

func TestClockSkew(t *testing.T) {
	const sec = 1700000000000
	for _, tc := range []struct {
		start, end, guest int64
		precise           bool
		want              int64
	}{
		{100, 140, 190, true, 50},
		{100, 140, 30, true, -70},
		{100, 140, 125, true, 0},
		{100, 141, 141, true, 1},
		{950, 950, 0, false, 0},
		{990, 1030, 0, false, 0},
		{1050, 1090, 0, false, -51},
		{950, 980, 1000, false, 20},
	} {
		skew, rtt := clockSkew(sec+tc.start, sec+tc.end, sec+tc.guest, tc.precise)
		if skew != tc.want || rtt != tc.end-tc.start {
			t.Errorf("%+v: skew %d ms, RTT %d ms", tc, skew, rtt)
		}
	}
	for _, skew := range []int64{-1001, -1000, 1000, 1001} {
		if (checkClockSkew(skew) == nil) != (skew >= -1000 && skew <= 1000) {
			t.Errorf("unexpected threshold for %d ms", skew)
		}
	}
}

func clockHDC(t *testing.T, body string) (HDC, func() string) {
	t.Helper()
	h := HDC{Path: filepath.Join(t.TempDir(), "fake-hdc"), Target: "127.0.0.1:9020"}
	script := `#!/bin/sh
[ "$1 $2 $3 $4" = "-t 127.0.0.1:9020 shell date" ] || exit 2
shift 4
echo "$*" >> "$0.log"
` + body
	if err := os.WriteFile(h.Path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return h, func() string {
		t.Helper()
		b, err := os.ReadFile(h.Path + ".log")
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

func TestMeasureGuestClockSkew(t *testing.T) {
	for _, tc := range []struct {
		name, first, seconds string
		precise, invalid     bool
	}{
		{"milliseconds", "echo 1700000000123", "", true, false},
		{"literal", "echo 1700000000%3N", "1700000000", false, false},
		{"short", "echo 1700000000", "1700000000", false, false},
		{"unsupported", "exit 1", "1700000000", false, false},
		{"invalid", "echo invalid", "123", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, calls := clockHDC(t, `case "$*" in
"+%s%3N") `+tc.first+` ;;
"+%s") echo `+tc.seconds+` ;;
*) exit 2 ;;
esac`)
			start := time.Now().UnixMilli()
			skew, rtt, precise, err := measureGuestClockSkew(t.Context(), h)
			end := time.Now().UnixMilli()
			wantCalls := "+%s%3N\n"
			if !tc.precise {
				wantCalls += "+%s\n"
			}
			if (err != nil) != tc.invalid || precise != tc.precise || calls() != wantCalls {
				t.Fatal(skew, rtt, precise, err, calls())
			}
			if !tc.invalid {
				edge := int64(1700000000999)
				if precise {
					edge = 1700000000123
				}
				if rtt < 0 || rtt > end-start || skew < edge-end || skew > edge-start {
					t.Fatalf("skew %d, RTT %d, host interval [%d, %d]", skew, rtt, start, end)
				}
			}
		})
	}
}

// fakeDevEco returns a started-ready instance whose emulator and hdc are
// shell scripts. Nothing here reaches a real emulator or USB device.
func fakeDevEco(t *testing.T, emulator, hdc string) (*HarmonyProvider, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "harmony-test")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) string {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	p := NewHarmonyProvider(Config{Name: "Phone"})
	p.instances["dev"] = &instance{dir: dir, emulator: write("Emulator", emulator),
		hdc: HDC{Path: write("hdc", hdc), Target: "127.0.0.1:9020"}}
	return p, dir
}

func TestDevEcoEarlyExitKeepsLog(t *testing.T) {
	p, dir := fakeDevEco(t, `echo "loading $2"
echo "error: system image not found" >&2
exit 3`, `exit 1`)
	err := p.Start(t.Context(), "dev")
	if err == nil {
		t.Fatal("started")
	}
	for _, part := range []string{`"Phone" exited before boot completed: exit status 3`, "loading Phone", "error: system image not found", "hint: CLIVM_HARMONY_EMULATOR"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("missing %q in %v", part, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, emulatorLog)); err != nil {
		t.Fatal(err)
	}
	if err := p.Destroy(t.Context(), "dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("emulator log outlived Destroy", err)
	}
}

func TestBoundedLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.log")
	l, err := openBoundedLog(path, 64)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 30 {
		if n, err := l.Write([]byte("line " + strconv.Itoa(i) + "\n")); err != nil || n != len("line ")+len(strconv.Itoa(i))+1 {
			t.Fatal(n, err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := l.Write([]byte("after close\n")); err != nil || n != 12 {
		t.Fatal(n, err)
	}
	for _, name := range []string{path, path + ".1"} {
		info, err := os.Stat(name)
		if err != nil || info.Size() > 64 {
			t.Fatal(name, info, err)
		}
	}
	tail := logTail(path)
	if !strings.HasSuffix(tail, "line 29") || strings.Contains(tail, "line 0\n") || strings.Contains(tail, "after close") {
		t.Fatal(tail)
	}
}

func TestDevEcoClockRetryIsReadOnly(t *testing.T) {
	for _, recovers := range []bool{true, false} {
		h, calls := clockHDC(t, `
[ "$*" = "+%s%3N" ] || exit 2
if [ -f "$0.retry" ]; then
  echo "$RETRY_MS"
else
  touch "$0.retry"
  echo "$FIRST_MS"
fi`)
		p := NewHarmonyProvider(Config{VerifyGuest: func(context.Context, HDC) (bool, bool, error) {
			return true, true, nil
		}})
		p.instances["dev"] = &instance{hdc: h, cmd: &exec.Cmd{}}
		now := time.Now().UnixMilli()
		t.Setenv("FIRST_MS", strconv.FormatInt(now+1500, 10))
		retry := now + 1500
		if recovers {
			retry = now
		}
		t.Setenv("RETRY_MS", strconv.FormatInt(retry, 10))
		r, err := p.VerifyRestoreBarrier(t.Context(), "dev")
		if (err == nil) != recovers || calls() != "+%s%3N\n+%s%3N\n" || (!recovers && r.ClockSkewMS <= 1000) {
			t.Fatal(r, err, calls())
		}
	}
}

func TestDevEcoBootTimeoutNamesStep(t *testing.T) {
	for _, tc := range []struct{ name, hdc, last, hint string }{
		{"unreachable", `echo '[Fail]Connect server failed'`, "last result: hdc: [Fail]Connect server failed", "hint: hdc never got an answer from 127.0.0.1:9020"},
		{"booting", `echo 0`, `last result: bootevent.boot.completed is "0"`, "hint: the guest answers hdc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := fakeDevEco(t, "echo 'kernel: starting'\nexec sleep 30", `[ "$*" = "-t 127.0.0.1:9020 shell param get bootevent.boot.completed" ] || exit 2
`+tc.hdc)
			defer p.Destroy(context.Background(), "dev")
			ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
			defer cancel()
			err := p.Start(ctx, "dev")
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			for _, part := range []string{`"Phone" did not finish booting after`, "step: hdc -t 127.0.0.1:9020 shell param get bootevent.boot.completed", tc.last, "kernel: starting", tc.hint} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("missing %q in %v", part, err)
				}
			}
			select {
			case <-p.instances["dev"].done:
			default:
				t.Fatal("emulator still running")
			}
		})
	}
}

func TestReconnectReportsLastAttempt(t *testing.T) {
	for _, tc := range []struct{ name, tconn, param, want string }{
		{"refused", `echo '[Fail]Connect failed'; exit 1`, `exit 2`, "last attempt: hdc tconn: exit status 1: [Fail]Connect failed"},
		{"booting", `exit 0`, `echo 0`, `last attempt: bootevent.boot.completed is "0"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := HDC{Path: filepath.Join(t.TempDir(), "fake-hdc"), Target: "127.0.0.1:9020"}
			script := `#!/bin/sh
case "$*" in
"tconn 127.0.0.1:9020 -remove") exit 0 ;;
"tconn 127.0.0.1:9020") ` + tc.tconn + ` ;;
"-t 127.0.0.1:9020 shell param get bootevent.boot.completed") ` + tc.param + ` ;;
*) exit 2 ;;
esac
`
			if err := os.WriteFile(h.Path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			err := h.Reconnect(ctx)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "reconnect hdc 127.0.0.1:9020") || !strings.Contains(err.Error(), tc.want) {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckCanaryFrame(t *testing.T) {
	encode := func(paint func(*image.NRGBA)) []byte {
		img := image.NewNRGBA(image.Rect(0, 0, 8, 8))
		draw.Draw(img, img.Rect, image.NewUniform(color.NRGBA{20, 20, 20, 255}), image.Point{}, draw.Src)
		paint(img)
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	for _, tc := range []struct {
		name  string
		data  []byte
		blank bool
	}{
		{"one bright pixel", encode(func(img *image.NRGBA) { img.Set(7, 7, color.NRGBA{200, 200, 200, 255}) }), false},
		{"flat", encode(func(*image.NRGBA) {}), true},
		{"noise within tolerance", encode(func(img *image.NRGBA) { img.Set(3, 3, color.NRGBA{28, 12, 20, 255}) }), true},
		{"transparent", encode(func(img *image.NRGBA) { draw.Draw(img, img.Rect, image.Transparent, image.Point{}, draw.Src) }), true},
		{"not a PNG", []byte("garbage"), true},
	} {
		if err := CheckCanaryFrame(tc.data); (err != nil) != tc.blank {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
