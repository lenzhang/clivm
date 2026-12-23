package harmony

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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
	for name, text := range map[string]string{"data": "original", deviceConfig: "name=Phone", savedMemory: "memory"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p := NewHarmonyProvider(Config{Tools: Tools{Emulator: "/usr/bin/true", HDC: "/usr/bin/true"}, Name: "Phone", Target: "127.0.0.1:12345"})
	h, err := p.Create(t.Context(), providers.InstanceSpec{InstanceID: "one", TemplateDir: src, WorkDir: dir, Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetHarmonyOS}})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(p.args(p.instances["one"]), " ")
	if !strings.Contains(args, "-noWindow") || !strings.Contains(args, "-instancePath "+h.Metadata["instancePath"]) || !strings.Contains(args, "-hdcPort 12345 -noWindow -streamOutput") {
		t.Fatal(args)
	}
	device := filepath.Join(h.Metadata["instancePath"], "Phone")
	if err = os.WriteFile(filepath.Join(device, "data"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(device, savedMemory)); err != nil || string(b) != "memory" {
		t.Fatal("the copy cannot continue from the template's memory", err)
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
	if _, err := os.Stat(filepath.Join(fork.Metadata["instancePath"], "Phone", savedMemory)); !os.IsNotExist(err) {
		t.Fatal("the snapshot kept memory that does not fit its disks", err)
	}
	state := filepath.Join(fork.Metadata["instancePath"], "Phone", "data")
	if b, err := os.ReadFile(state); err != nil || string(b) != "private" {
		t.Fatal(string(b), err)
	}
	if err = os.WriteFile(state, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(saved, "instance", "Phone", "data")); err != nil || string(b) != "private" {
		t.Fatal(string(b), err)
	}
	b, err := os.ReadFile(filepath.Join(src, "data"))
	if err != nil || string(b) != "original" {
		t.Fatal(string(b), err)
	}
}

// fillInstances holds every loopback port in the accepted range except the
// listed ones.
func fillInstances(p *HarmonyProvider, skip ...string) {
	skipped := make(map[string]bool, len(skip))
	for _, s := range skip {
		skipped[s] = true
	}
	for port := hdcPortMin; port <= hdcPortMax; port++ {
		target := "127.0.0.1:" + strconv.Itoa(port)
		if skipped[target] {
			continue
		}
		p.instances[target] = &instance{hdc: HDC{Target: target}}
	}
}

func TestDevEcoTargetPortRange(t *testing.T) {
	for _, tc := range []struct {
		name, target, want string
	}{
		{"lower bound", "127.0.0.1:10000", ""},
		{"middle", "127.0.0.1:12345", ""},
		{"upper bound", "127.0.0.1:16555", ""},
		{"below the range", "127.0.0.1:5554", "10000..16555"},
		{"just below", "127.0.0.1:9999", "10000..16555"},
		{"just above", "127.0.0.1:16556", "10000..16555"},
		{"ephemeral", "127.0.0.1:65535", "10000..16555"},
		{"emulator serial", "emulator-5554", "10000..16555"},
		{"not loopback", "192.168.0.8:12345", "non-emulator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewHarmonyProvider(Config{Target: tc.target})
			got, err := p.target()
			if tc.want == "" {
				if err != nil || got != tc.target {
					t.Fatalf("%s: %v", got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%v", err)
			}
		})
	}
	t.Run("allocates in range", func(t *testing.T) {
		p := NewHarmonyProvider(Config{})
		for range 32 {
			target, err := p.allocateTarget()
			if err != nil {
				t.Fatal(err)
			}
			port, err := targetPort(target)
			n, _ := strconv.ParseUint(port, 10, 16)
			if err != nil || n < hdcPortMin || n > hdcPortMax {
				t.Fatalf("allocated %s", target)
			}
		}
	})
	t.Run("skips held ports", func(t *testing.T) {
		p := NewHarmonyProvider(Config{})
		free, err := p.allocateTarget() // a running emulator may hold any port
		if err != nil {
			t.Fatal(err)
		}
		fillInstances(p, free)
		if target, err := p.allocateTarget(); err != nil || target != free {
			t.Fatalf("%s, %v", target, err)
		}
	})
	t.Run("none free", func(t *testing.T) {
		p := NewHarmonyProvider(Config{})
		fillInstances(p)
		if _, err := p.allocateTarget(); err == nil || !strings.Contains(err.Error(), "10000..16555") {
			t.Fatal(err)
		}
	})
	t.Run("create refused", func(t *testing.T) {
		dir := t.TempDir()
		p := NewHarmonyProvider(Config{Tools: Tools{Emulator: "/usr/bin/true", HDC: "/usr/bin/true"}, Name: "Phone", Target: "127.0.0.1:5554"})
		_, err := p.Create(t.Context(), providers.InstanceSpec{InstanceID: "one", TemplateDir: dir, WorkDir: dir, Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetHarmonyOS}})
		if err == nil || !strings.Contains(err.Error(), "10000..16555") {
			t.Fatal(err)
		}
	})
	t.Run("create allocates", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("Darwin cp -c")
		}
		dir := t.TempDir()
		// DevEco's own directory, with one directory per device.
		src := filepath.Join(dir, "base")
		if err := errors.Join(os.MkdirAll(filepath.Join(src, "Phone"), 0700), os.WriteFile(filepath.Join(src, "Phone", deviceConfig), nil, 0600)); err != nil {
			t.Fatal(err)
		}
		p := NewHarmonyProvider(Config{Tools: Tools{Emulator: "/usr/bin/true", HDC: "/usr/bin/true"}, Name: "Phone"})
		h, err := p.Create(t.Context(), providers.InstanceSpec{InstanceID: "one", TemplateDir: src, WorkDir: dir, Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetHarmonyOS}})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Destroy(t.Context(), "one")
		port, err := targetPort(h.ControlEndpoint)
		n, _ := strconv.ParseUint(port, 10, 16)
		if err != nil || n < hdcPortMin || n > hdcPortMax {
			t.Fatalf("allocated %s", h.ControlEndpoint)
		}
	})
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

func TestClockSkewLimit(t *testing.T) {
	for _, skew := range []int64{-1001, -1000, 1000, 1001} {
		if (checkClockSkew(skew) == nil) != (skew >= -1000 && skew <= 1000) {
			t.Errorf("unexpected threshold for %d ms", skew)
		}
	}
}

func TestDevEcoClockSkewLimit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		limit, skew int64
		ok          bool
	}{
		{"default holds at 1000", 0, 1000, true},
		{"default fails at 1001", 0, 1001, false},
		{"default fails at -1001", 0, -1001, false},
		{"negative keeps the default", -1, 999, true},
		{"measured 8442 fails the default", 0, 8442, false},
		{"raised limit accepts 8442", 8500, 8442, true},
		{"raised limit rejects 8501", 8500, 8501, false},
		{"raised limit rejects -8501", 8500, -8501, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkDevEcoClockSkew(tc.skew, tc.limit)
			if (err == nil) != tc.ok {
				t.Fatalf("skew %d ms, limit %d ms: %v", tc.skew, tc.limit, err)
			}
			if tc.ok {
				return
			}
			parts := []string{strconv.FormatInt(tc.skew, 10), "CLIVM_HARMONY_MAX_CLOCK_SKEW_MS", "not valid above 1000 ms"}
			parts = append(parts, fmt.Sprintf("limit of %d ms", skewLimitMS(tc.limit)))
			for _, part := range parts {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("missing %q in %v", part, err)
				}
			}
		})
	}
}

func TestDevEcoBarrierConfiguredSkew(t *testing.T) {
	for _, tc := range []struct {
		name, offset string
		limit        int64
		ok           bool
		calls        int
	}{
		{"8442 ms within a raised limit", "8442", 9000, true, 1},
		{"9000 ms above a raised limit", "9000", 8500, false, 2},
		{"8442 ms far above the default", "8442", 0, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, calls := clockHDC(t, `
[ "$*" = "+%s%3N" ] || exit 2
perl -MTime::HiRes=time -e 'printf("%d\n", time() * 1000 + $ARGV[0])' "$OFFSET_MS"`)
			p := NewHarmonyProvider(Config{MaxClockSkewMS: tc.limit, VerifyGuest: func(context.Context, HDC) (bool, bool, error) {
				return true, true, nil
			}})
			p.instances["dev"] = &instance{hdc: h, cmd: &exec.Cmd{}}
			t.Setenv("OFFSET_MS", tc.offset)
			r, err := p.VerifyRestoreBarrier(t.Context(), "dev")
			offset, _ := strconv.ParseInt(tc.offset, 10, 64)
			if (err == nil) != tc.ok || calls() != strings.Repeat("+%s%3N\n", tc.calls) {
				t.Fatal(r, err, calls())
			}
			// The barrier always reports what the guest clock actually read:
			// the offset, less at most the measurement round trip.
			if r.ClockSkewMS < offset-500 || r.ClockSkewMS > offset+50 {
				t.Fatalf("reported skew %d ms, want about %d", r.ClockSkewMS, offset)
			}
			if !tc.ok {
				for _, part := range []string{"CLIVM_HARMONY_MAX_CLOCK_SKEW_MS", "not valid above 1000 ms"} {
					if !strings.Contains(err.Error(), part) {
						t.Errorf("missing %q in %v", part, err)
					}
				}
			}
		})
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

func TestDevEcoWithoutSharedScreen(t *testing.T) {
	p, _ := fakeDevEco(t, `case "$*" in *-streamOutput*) echo "Emulator: Unknown option 'streamoutput'."; exit 1;; esac
exec sleep 30`, `echo true`)
	defer p.Destroy(context.Background(), "dev")
	if err := p.Start(t.Context(), "dev"); err != nil {
		t.Fatal(err)
	}
}

func TestDevEcoEmulatorLocale(t *testing.T) {
	for _, tc := range []struct{ name, inherited string }{
		{"replaces another locale", "en_US.UTF-8"},
		{"replaces C", "C"},
		{"replaces an empty locale", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "emu-env")
			t.Setenv("EMU_ENV_LOG", logPath)
			t.Setenv("LANG", tc.inherited)
			t.Setenv("LC_ALL", tc.inherited)
			t.Setenv("CLIVM_LOCALE_KEEP", "kept")
			p, _ := fakeDevEco(t, `env | grep -E '^(LANG|LC_ALL|CLIVM_LOCALE_KEEP)=' >> "$EMU_ENV_LOG"
exec sleep 30`, `echo true`)
			defer p.Destroy(context.Background(), "dev")
			if err := p.Start(t.Context(), "dev"); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			// The shim shell may move LANG within its own environ, so
			// compare the set: the locale is replaced, other variables stay.
			got := strings.Split(strings.TrimSpace(string(b)), "\n")
			slices.Sort(got)
			want := []string{"CLIVM_LOCALE_KEEP=kept", "LANG=zh_CN.UTF-8", "LC_ALL=zh_CN.UTF-8"}
			if !slices.Equal(got, want) {
				t.Fatalf("emulator env %q, want %q", got, want)
			}
			if os.Getenv("LANG") != tc.inherited || os.Getenv("LC_ALL") != tc.inherited {
				t.Fatal("parent environment changed")
			}
		})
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
		// The fake guest reads the clock when it is asked, so a slow
		// host does not shrink the skew it reports.
		h, calls := clockHDC(t, `
[ "$*" = "+%s%3N" ] || exit 2
offset=$FIRST_OFFSET_MS
if [ -f "$0.retry" ]; then
  offset=$RETRY_OFFSET_MS
else
  touch "$0.retry"
fi
perl -MTime::HiRes=time -e 'printf("%d\n", time() * 1000 + $ARGV[0])' "$offset"`)
		p := NewHarmonyProvider(Config{VerifyGuest: func(context.Context, HDC) (bool, bool, error) {
			return true, true, nil
		}})
		p.instances["dev"] = &instance{hdc: h, cmd: &exec.Cmd{}}
		t.Setenv("FIRST_OFFSET_MS", "1500")
		retry := "1500"
		if recovers {
			retry = "0"
		}
		t.Setenv("RETRY_OFFSET_MS", retry)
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
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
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

// DevEco's crash service sometimes kills an emulator that boots.
func TestDevEcoStartsKilledEmulatorAgain(t *testing.T) {
	runs := filepath.Join(t.TempDir(), "runs")
	kills := 1
	p, dir := fakeDevEco(t, `echo "$*" >>'`+runs+`'
[ $(wc -l <'`+runs+`') -le $(cat '`+runs+`.kills') ] && kill -9 $$
exec sleep 30`, `case "$*" in *date*) perl -MTime::HiRes=time -e 'printf q(%d), time*1000';; *) [ $(wc -l <'`+runs+`') -gt $(cat '`+runs+`.kills') ] && echo true;; esac`)
	defer p.Destroy(context.Background(), "dev")
	p.cfg.MaxClockSkewMS = 600000
	p.cfg.VerifyGuest = func(context.Context, HDC) (bool, bool, error) { return true, true, nil }
	device := filepath.Join(dir, "instance", "Phone")
	if err := errors.Join(os.MkdirAll(device, 0700), os.WriteFile(filepath.Join(device, savedMemory), nil, 0600), os.Truncate(filepath.Join(device, savedMemory), 1<<30)); err != nil {
		t.Fatal(err)
	}
	start := func() error {
		if err := errors.Join(os.WriteFile(runs, nil, 0600), os.WriteFile(runs+".kills", []byte(strconv.Itoa(kills)), 0600)); err != nil {
			t.Fatal(err)
		}
		p.instances["dev"].boot = false
		return p.Start(t.Context(), "dev")
	}
	if err := start(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(runs)
	if lines := strings.Split(strings.TrimSpace(string(b)), "\n"); len(lines) != 2 || strings.Contains(lines[0], "coldboot") || !strings.Contains(lines[1], "-bootMode coldboot") {
		t.Fatalf("%s", b)
	}
	if r, err := p.VerifyRestoreBarrier(t.Context(), "dev"); err != nil || r.Continued || !strings.Contains(r.StartNote, "was killed") {
		t.Fatalf("%+v %v", r, err)
	}
	p.instances["dev"].stop()
	kills = 2
	if err := start(); !errors.Is(err, errEmulatorKilled) || !errors.Is(err, errEmulatorExited) {
		t.Fatal("a second kill is an error", err)
	}
}

// A guest that fails after its Quick Boot state gets a second chance.
func TestDevEcoBootsBadQuickBootState(t *testing.T) {
	runs := filepath.Join(t.TempDir(), "runs")
	p, dir := fakeDevEco(t, `echo "$*" >>'`+runs+`'
exec sleep 30`, `case "$*" in *date*) perl -MTime::HiRes=time -e 'printf q(%d), time*1000';; *) echo true;; esac`)
	defer p.Destroy(context.Background(), "dev")
	p.cfg.MaxClockSkewMS = 600000
	p.cfg.VerifyGuest = func(context.Context, HDC) (bool, bool, error) {
		b, err := os.ReadFile(runs)
		if err == nil && !strings.Contains(string(b), "-bootMode coldboot") {
			err = errors.New("file transfer hangs")
		}
		return err == nil, err == nil, err
	}
	var r providers.BarrierReport
	start := func() (err error) {
		if err := p.Start(t.Context(), "dev"); err != nil {
			t.Fatal(err)
		}
		r, err = p.VerifyRestoreBarrier(t.Context(), "dev")
		return err
	}
	if err := start(); err == nil || !strings.Contains(err.Error(), "file transfer hangs") {
		t.Fatal("a device that booted is at fault itself", err)
	}
	p.instances["dev"].stop()
	device := filepath.Join(dir, "instance", "Phone")
	if err := os.MkdirAll(device, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(device, savedMemory))
	if err == nil {
		err = errors.Join(f.Truncate(1<<30), f.Close())
	}
	if err != nil {
		t.Fatal(err)
	}
	if err = start(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(runs); strings.Count(string(b), "\n") != 3 {
		t.Fatalf("%s", b)
	}
	if r.Continued || !strings.Contains(r.StartNote, "file transfer hangs") || !strings.Contains(r.StartNote, "--force") {
		t.Fatalf("%+v", r)
	}

	// A good state continues, until the guest reboots.
	p.cfg.VerifyGuest = func(context.Context, HDC) (bool, bool, error) { return true, true, nil }
	p.instances["dev"].stop()
	p.instances["dev"].boot = false
	if err = start(); err != nil || !r.Continued || r.StartNote != "" {
		t.Fatalf("%+v %v", r, err)
	}
	if err = p.Reset(t.Context(), "dev", protocol.ResetDevice); err != nil {
		t.Fatal(err)
	}
	if r, err = p.VerifyRestoreBarrier(t.Context(), "dev"); err != nil || r.Continued {
		t.Fatalf("%+v %v", r, err)
	}
}
