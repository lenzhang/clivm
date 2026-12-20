//go:build unix

package android

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"clivm/internal/providers"
)

// fakeSDK installs a stub emulator as the only SDK tool.
func fakeSDK(t *testing.T, emulator string) string {
	dir := t.TempDir()
	// Isolate both PATH and SDK fallbacks from real installations.
	t.Setenv("PATH", dir)
	t.Setenv("ANDROID_SDK_ROOT", dir)
	t.Setenv("ANDROID_HOME", dir)
	t.Setenv("HOME", dir)
	if err := os.WriteFile(filepath.Join(dir, "emulator"), []byte("#!/bin/sh\n"+emulator), 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// startFake creates and starts an instance whose adb calls go to run.
func startFake(t *testing.T, r *Provider, run func(args string) ([]byte, error)) *providers.InstanceHandle {
	ctx := t.Context()
	h, err := r.Create(ctx, providers.InstanceSpec{InstanceID: "diag", WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if r.id != "" {
			r.Destroy(context.Background(), "diag")
		}
	})
	a, err := r.Adapter("diag")
	if err != nil {
		t.Fatal(err)
	}
	serial := "emulator-" + h.ControlEndpoint[len("emulator-"):]
	a.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "adb" || len(args) < 3 || args[0] != "-s" || args[1] != serial {
			t.Error("unscoped adb call", bin, args)
			return nil, errors.New("unscoped")
		}
		return run(strings.Join(args[2:], " "))
	}
	if err = r.Start(ctx, "diag"); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestEmulatorExitExplained(t *testing.T) {
	fakeSDK(t, `echo "INFO    | Android emulator version 37.4.3"
echo "ERROR   | Running multiple emulators with the same AVD is an experimental feature." >&2
echo "Please use -read-only flag to enable this feature." >&2
exit 1
`)
	r := NewProvider("Pixel", 5558)
	h := startFake(t, r, func(string) ([]byte, error) { return nil, errors.New("adb: device offline") })
	_, err := r.VerifyRestoreBarrier(t.Context(), "diag")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatal(err)
	}
	log := filepath.Join(h.WorkDir, "emulator.log")
	for _, want := range []string{"emulator exited: exit status 1", "emulator log: " + log, "Running multiple emulators with the same AVD", "Please use -read-only flag"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%q missing from:\n%v", want, err)
		}
	}
	b, err := os.ReadFile(log)
	if err != nil || !strings.HasPrefix(string(b), "INFO    | Android emulator version") || strings.Count(string(b), "Running multiple") != 1 {
		t.Fatal(string(b), err)
	}
	// A restart replaces the log of the previous run.
	if err = r.Start(t.Context(), "diag"); err != nil {
		t.Fatal(err)
	}
	if _, err = r.VerifyRestoreBarrier(t.Context(), "diag"); !errors.As(err, &exit) {
		t.Fatal(err)
	}
	if b, err = os.ReadFile(log); err != nil || strings.Count(string(b), "Running multiple") != 1 {
		t.Fatal(string(b), err)
	}
	if err = r.Destroy(t.Context(), "diag"); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(h.WorkDir); !os.IsNotExist(err) {
		t.Fatal("emulator log left behind", err)
	}
}

func TestEmulatorStartFailure(t *testing.T) {
	dir := fakeSDK(t, "exit 0\n")
	// A binary the kernel cannot run fails in Start, not in the barrier.
	if err := os.WriteFile(filepath.Join(dir, "emulator"), []byte{0x7f, 'E', 'L', 'F', 0, 0}, 0700); err != nil {
		t.Fatal(err)
	}
	r := NewProvider("Pixel", 5560)
	h, err := r.Create(t.Context(), providers.InstanceSpec{InstanceID: "bad", WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Start(t.Context(), "bad"); err == nil || !strings.HasPrefix(err.Error(), "start emulator: ") {
		t.Fatal(err)
	}
	if err = r.Destroy(t.Context(), "bad"); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(h.WorkDir); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestEmulatorOptionsReachProcess(t *testing.T) {
	t.Setenv("CLIVM_ANDROID_SNAPSHOT", "")
	t.Setenv("CLIVM_ANDROID_GPU", "lavapipe")
	t.Setenv("CLIVM_ANDROID_EMULATOR_ARGS", `-memory 4096 -prop "persist.sys.timezone=Asia/Shanghai"`)
	dir := fakeSDK(t, "")
	argv := filepath.Join(dir, "argv")
	stub := "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done > '" + argv + "'\nexit 2\n"
	if err := os.WriteFile(filepath.Join(dir, "emulator"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	r := NewProvider("Pixel", 5562)
	startFake(t, r, func(string) ([]byte, error) { return []byte("0"), nil })
	if _, err := r.VerifyRestoreBarrier(t.Context(), "diag"); err == nil || !strings.Contains(err.Error(), "exit status 2") {
		t.Fatal(err)
	}
	b, err := os.ReadFile(argv)
	want := "-avd\nPixel\n-no-window\n-no-audio\n-no-snapshot\n-gpu\nlavapipe\n-no-boot-anim\n-port\n5562\n-memory\n4096\n-prop\npersist.sys.timezone=Asia/Shanghai\n"
	if err != nil || string(b) != want {
		t.Fatalf("%q %v", b, err)
	}
}
