//go:build unix

package android

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	device "clivm/internal/adapters/android"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

// realAVD returns the AVD and console port for tests that boot a real
// headless emulator. They run only when CLIVM_TEST_ANDROID_AVD names an
// AVD, for example one in a scratch ANDROID_AVD_HOME:
//
//	CLIVM_TEST_ANDROID_AVD=clivm_test ANDROID_AVD_HOME=/tmp/avd \
//	    go test -count=1 -run TestReal ./internal/providers/android
//
// CLIVM_TEST_ANDROID_PORT picks the even console port, 5580 by default.
func realAVD(t *testing.T) (string, int) {
	t.Helper()
	name := os.Getenv("CLIVM_TEST_ANDROID_AVD")
	if name == "" {
		t.Skip("set CLIVM_TEST_ANDROID_AVD to boot a real headless emulator")
	}
	port := 5580
	if s := os.Getenv("CLIVM_TEST_ANDROID_PORT"); s != "" {
		var err error
		if port, err = strconv.Atoi(s); err != nil {
			t.Fatal(err)
		}
	}
	return name, port
}

// createReal creates an instance and destroys it when the test ends.
func createReal(t *testing.T, r *Provider, spec providers.InstanceSpec) *providers.InstanceHandle {
	t.Helper()
	spec.InstanceID, spec.WorkDir = "real", t.TempDir()
	h, err := r.Create(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		r.mu.Lock()
		emu := r.emu
		r.mu.Unlock()
		if r.id != "" {
			stop := time.Now()
			if err := r.Destroy(context.Background(), "real"); err != nil {
				t.Error("destroy:", err)
			}
			if emu != nil {
				t.Logf("destroyed in %s: %v", time.Since(stop).Round(100*time.Millisecond), emu.cmd.ProcessState)
			}
		}
		if emu != nil {
			select {
			case <-emu.done:
			default:
				t.Error("emulator still running after Destroy")
				emu.cmd.Process.Kill()
			}
		}
		if _, err := os.Stat(h.WorkDir); !os.IsNotExist(err) {
			t.Error("instance dir left behind:", err)
		}
	})
	return h
}

// bootReal starts the instance and waits for the restore barrier.
func bootReal(t *testing.T, r *Provider) *device.Adapter {
	t.Helper()
	start := time.Now()
	if err := r.Start(t.Context(), "real"); err != nil {
		t.Fatal(err)
	}
	t.Logf("emulator %v", r.emu.cmd.Args[1:])
	b, err := r.VerifyRestoreBarrier(t.Context(), "real")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ready after %s: %+v", time.Since(start).Round(100*time.Millisecond), b)
	if b.Continued != (r.saved != nil) {
		t.Fatalf("continued %t, snapshot %+v", b.Continued, r.saved)
	}
	a, err := r.Adapter("real")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func captureReal(t *testing.T, a *device.Adapter) *p.FramePacket {
	t.Helper()
	f, err := a.CaptureFrame(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("screenshot %s %dx%d, %d bytes", f.Format, f.Width, f.Height, len(f.Data))
	if f.Format != "png" || f.Width < 320 || f.Height < 320 {
		t.Fatalf("implausible frame %s %dx%d", f.Format, f.Width, f.Height)
	}
	return f
}

// TestRealEmulatorLifecycle boots the AVD with the CLIVM_ANDROID_* settings
// of the environment, captures a frame, reads the UI, taps and destroys.
func TestRealEmulatorLifecycle(t *testing.T) {
	name, port := realAVD(t)
	r := NewProvider(name, port)
	createReal(t, r, providers.InstanceSpec{})
	a := bootReal(t, r)
	for _, line := range portProcesses(port) {
		t.Logf("ps: %s", line)
	}
	f := captureReal(t, a)
	ctx := t.Context()
	start := time.Now()
	// uiautomator finds no window while "Phone is starting..." is shown,
	// which can outlast sys.boot_completed by a few seconds.
	var ui *p.UISnapshot
	var err error
	for tries := 1; ; tries++ {
		if ui, err = a.InspectUI(ctx, 1, p.UIQuery{}); err == nil {
			t.Logf("UI tree: %d nodes after %d ms and %d tries", len(ui.Nodes), time.Since(start).Milliseconds(), tries)
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatal(err)
		}
		t.Logf("UI tree: %v", err)
		time.Sleep(time.Second)
	}
	// The first taps after boot are the slowest to be taken.
	for i := range 3 {
		rep, err := a.PerformAction(ctx, 1, p.ActionRequest{Kind: p.ActionTap, From: &p.Rect{X: f.Width / 2, Y: f.Height/4 + i*100}})
		if err != nil || rep.Status != p.ExecApplied {
			t.Fatal(rep, err)
		}
		t.Logf("tap %s in %d ms", rep.Status, rep.DurationMS)
	}
	if err = r.Destroy(ctx, "real"); err != nil {
		t.Fatal(err)
	}
	if left := portProcesses(port); len(left) > 0 {
		t.Fatalf("processes left on port %d: %q", port, left)
	}
}

// TestRealEmulatorSnapshot saves a snapshot from a cold boot and boots a
// second instance from it.
func TestRealEmulatorSnapshot(t *testing.T) {
	name, port := realAVD(t)
	dir := t.TempDir()
	tag, err := (&Provider{name: name}).tagDir(sanitizeAVDSnapshotTag("real-test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tag) })
	t.Run("save", func(t *testing.T) {
		r := NewProvider(name, port)
		createReal(t, r, providers.InstanceSpec{})
		bootReal(t, r)
		start := time.Now()
		art, err := r.SaveSnapshot(t.Context(), "real", dir, providers.SnapshotSaveOptions{Name: "real-test"})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("saved in %s: %+v", time.Since(start).Round(100*time.Millisecond), art)
	})
	t.Run("restore", func(t *testing.T) {
		if _, err := os.Stat(filepath.Join(dir, "android_snapshot.json")); err != nil {
			t.Skip("no snapshot")
		}
		r := NewProvider(name, port)
		createReal(t, r, providers.InstanceSpec{CheckpointPath: dir})
		if r.saved.BootID == "" {
			t.Fatal("the snapshot does not tell which kernel it holds")
		}
		captureReal(t, bootReal(t, r)) // the barrier compares the boot ID
	})
	t.Run("refused", func(t *testing.T) {
		if _, err := os.Stat(filepath.Join(dir, "android_snapshot.json")); err != nil {
			t.Skip("no snapshot")
		}
		r := NewProvider(name, port)
		createReal(t, r, providers.InstanceSpec{CheckpointPath: dir})
		// Another renderer than the one the snapshot was saved with.
		ini := filepath.Join(tag, "hardware.ini")
		b, err := os.ReadFile(ini)
		if err != nil {
			t.Fatal(err)
		}
		other := map[bool]string{true: "swiftshader_indirect", false: "host"}[savedGPU(tag) == "host"]
		if err := os.WriteFile(ini, []byte(strings.Replace(string(b), savedGPU(tag), "auto", 1)), 0600); err != nil {
			t.Fatal(err)
		}
		r.GPU = other
		if err := r.Start(t.Context(), "real"); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = r.VerifyRestoreBarrier(t.Context(), "real")
		if err == nil || !strings.Contains(err.Error(), "did not load snapshot") {
			t.Fatal(err)
		}
		t.Logf("refused after %s: %v", time.Since(start).Round(100*time.Millisecond), err)
	})
}

// portProcesses lists the processes whose command line has -port <port>.
func portProcesses(port int) []string {
	ps, err := exec.Command("ps", "-ax", "-o", "pid=,ppid=,command=").Output()
	if err != nil {
		return []string{err.Error()}
	}
	flag := "-port " + strconv.Itoa(port)
	var out []string
	for line := range strings.Lines(string(ps)) {
		line = strings.TrimSpace(line)
		if strings.Contains(line, flag+" ") || strings.HasSuffix(line, flag) {
			out = append(out, line)
		}
	}
	return out
}

func TestRealEmulatorEarlyExit(t *testing.T) {
	name, port := realAVD(t)
	r := NewProvider(name, port)
	r.ExtraArgs = []string{"-memory", "not-a-number"}
	createReal(t, r, providers.InstanceSpec{})
	if err := r.Start(t.Context(), "real"); err != nil {
		t.Fatal(err)
	}
	_, err := r.VerifyRestoreBarrier(t.Context(), "real")
	t.Logf("error:\n%v", err)
	var exit *exec.ExitError
	// Emulator 37.4 says "-memory must be followed by a positive integer".
	if !errors.As(err, &exit) || !strings.Contains(err.Error(), "emulator log: ") || !strings.Contains(err.Error(), "-memory") {
		t.Fatal("expected the exit status and the emulator's complaint")
	}
}

func TestRealEmulatorBootTimeout(t *testing.T) {
	name, port := realAVD(t)
	r := NewProvider(name, port)
	r.readyWait = 8 * time.Second
	createReal(t, r, providers.InstanceSpec{})
	if err := r.Start(t.Context(), "real"); err != nil {
		t.Fatal(err)
	}
	_, err := r.VerifyRestoreBarrier(t.Context(), "real")
	t.Logf("error:\n%v", err)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "stalled at:") {
		t.Fatal("expected a timeout that names the stalled step")
	}
	// "device offline" from the first seconds must not explain a later step.
	if !strings.Contains(err.Error(), "stalled at: adb") && strings.Contains(err.Error(), "last error:") {
		t.Fatal("stale adb error")
	}
}

func TestRealADBErrorWithoutEmulator(t *testing.T) {
	_, port := realAVD(t)
	serial := "emulator-" + strconv.Itoa(port+10)
	a, err := device.NewAdapter(serial, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.BootStatus(t.Context())
	t.Logf("error: %v", err)
	if err == nil || !strings.Contains(err.Error(), "device '"+serial+"' not found") {
		t.Fatal("expected adb stderr in the error")
	}
}
