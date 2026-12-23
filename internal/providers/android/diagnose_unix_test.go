//go:build unix

package android

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
	want := "-avd\nPixel\n-no-window\n-no-audio\n-no-snapshot\n-gpu\nlavapipe\n-no-boot-anim\n-port\n5562\n-grpc\n" + strconv.Itoa(r.grpcPort) + "\n-grpc-use-token\n-memory\n4096\n-prop\npersist.sys.timezone=Asia/Shanghai\n"
	if err != nil || string(b) != want {
		t.Fatalf("%q %v", b, err)
	}
}

func TestBootTimeoutExplained(t *testing.T) {
	t.Setenv("CLIVM_ANDROID_SNAPSHOT", "")
	t.Setenv("CLIVM_ANDROID_GPU", "")
	t.Setenv("CLIVM_ANDROID_EMULATOR_ARGS", "")
	offline := errors.New("adb shell: exit status 1: adb: device offline")
	for _, c := range []struct {
		name string
		run  func(probe int, args string) ([]byte, error)
		want []string
	}{
		{"device", func(int, string) ([]byte, error) { return nil, offline },
			[]string{"stalled at: adb could not query emulator-5564", "last error: " + offline.Error(), "hint: the emulator never came online"}},
		// A real emulator reports "device offline" until adbd starts.
		{"boot", func(probe int, args string) ([]byte, error) {
			if probe == 1 {
				return nil, offline
			}
			return []byte("0"), nil
		}, []string{"stalled at: sys.boot_completed is not 1", "CLIVM_ANDROID_GPU=host"}},
		{"packages", func(_ int, args string) ([]byte, error) {
			if args == "shell getprop sys.boot_completed" {
				return []byte("1"), nil
			}
			return []byte("Error: Can't find service: package"), nil
		}, []string{"stalled at: boot completed but the package manager does not answer", "logcat -b crash"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeSDK(t, `echo "WARNING | Your GPU drivers may have a bug. Switching to software rendering."
i=0
while [ $i -lt 200 ]; do
	/bin/sleep 0.05
	i=$((i+1))
done
`)
			r := NewProvider("Pixel", 5564)
			r.readyWait = 700 * time.Millisecond
			var mu sync.Mutex
			probes := 0
			h := startFake(t, r, func(args string) ([]byte, error) {
				mu.Lock()
				defer mu.Unlock()
				if args == "shell getprop sys.boot_completed" {
					probes++
				}
				if strings.HasPrefix(args, "emu ") {
					return nil, errors.New("console closed")
				}
				return c.run(probes, args)
			})
			_, err := r.VerifyRestoreBarrier(t.Context(), "diag")
			if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "emulator-5564 not ready after 700ms (") {
				t.Fatal(err)
			}
			want := append(c.want, "context deadline exceeded", "emulator log: "+filepath.Join(h.WorkDir, "emulator.log"), "Switching to software rendering")
			for _, s := range want {
				if !strings.Contains(err.Error(), s) {
					t.Fatalf("%q missing from:\n%v", s, err)
				}
			}
			// An error from an earlier step does not explain this one.
			if c.name != "device" && strings.Contains(err.Error(), "last error") {
				t.Fatal(err)
			}
		})
	}
}

func TestEmulatorToldSDKRoot(t *testing.T) {
	t.Setenv("CLIVM_ANDROID_SNAPSHOT", "")
	t.Setenv("CLIVM_ANDROID_GPU", "")
	t.Setenv("CLIVM_ANDROID_EMULATOR_ARGS", "")
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("ANDROID_SDK_ROOT", "")
	t.Setenv("ANDROID_HOME", "")
	t.Setenv("HOME", home)
	// The emulator directory links to another volume, so the emulator
	// cannot guess the SDK from its resolved path.
	sdk := filepath.Join(home, "Library", "Android", "sdk")
	volume := filepath.Join(t.TempDir(), "emulator")
	env := filepath.Join(home, "env")
	stub := "#!/bin/sh\necho \"root=$ANDROID_SDK_ROOT\" > '" + env + "'\nexit 3\n"
	if err := os.MkdirAll(sdk, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(volume, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(volume, filepath.Join(sdk, "emulator")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volume, "emulator"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	r := NewProvider("Pixel", 5566)
	startFake(t, r, func(string) ([]byte, error) { return nil, errors.New("adb: device offline") })
	for i, want := range []string{"root=" + sdk + "\n", "root=\n"} {
		if i == 1 {
			// An SDK named in the environment is left to the emulator.
			t.Setenv("ANDROID_HOME", sdk)
			if err := r.Start(t.Context(), "diag"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.VerifyRestoreBarrier(t.Context(), "diag"); err == nil || !strings.Contains(err.Error(), "exit status 3") {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(env); err != nil || string(b) != want {
			t.Fatalf("%q %v, want %q", b, err, want)
		}
	}
}

// The emulator boots without a word to its caller when it cannot load the
// snapshot. That is no start from the snapshot.
func TestSnapshotRefused(t *testing.T) {
	t.Setenv("CLIVM_ANDROID_SNAPSHOT", "")
	t.Setenv("CLIVM_ANDROID_GPU", "")
	t.Setenv("CLIVM_ANDROID_EMULATOR_ARGS", "")
	const other = "0b1d6f0e-6d0f-4f0c-8a39-6a5e6f0a7b11"
	for _, c := range []struct {
		name, says, bootID, want string
	}{
		{"renderer", "WARNING      | The emulator is starting from scratch. Reason: different renderer configured", other, "different renderer configured"},
		{"cold boot", "INFO    | ignoring -snapshot option due to the use of -no-snapshot", other, "runs without snapshots"},
		{"silent", "INFO    | Boot completed", other, "another kernel"},
		{"late", "INFO    | Boot completed", other, "different renderer configured"},
		{"loaded", "INFO    | Successfully loaded snapshot 'clivm_v1' using 361 ms", testBootID, ""},
	} {
		for _, bootInstead := range []bool{false, true} {
			t.Run(fmt.Sprint(c.name, bootInstead), func(t *testing.T) {
				fakeSDK(t, `echo "`+c.says+`"
i=0
while [ $i -lt 200 ]; do
	/bin/sleep 0.05
	i=$((i+1))
done
`)
				r := NewProvider("Pixel", 5566)
				r.Snapshot = "clivm_v1"
				startFake(t, r, func(args string) ([]byte, error) {
					switch args {
					case "shell getprop sys.boot_completed":
						// The emulator tells before the guest is up.
						if log := r.emu.out.snapshotRefused(); (log == "") != (c.name == "silent" || c.name == "late" || c.name == "loaded") {
							return []byte("0"), nil
						}
						return []byte("1"), nil
					case "shell pm path android":
						return []byte("package:/system/framework/framework-res.apk"), nil
					case "shell cat /proc/sys/kernel/random/boot_id":
						if c.name == "late" {
							if err := os.WriteFile(r.emu.out.path, []byte("starting from scratch. Reason: "+c.want+"\n"), 0600); err != nil {
								t.Error(err)
							}
						}
						return []byte(c.bootID), nil
					}
					return nil, errors.New("end of test")
				})
				r.mu.Lock()
				r.saved, r.bootInstead = &androidSnapshot{BootID: testBootID}, bootInstead
				r.mu.Unlock()
				b, err := r.VerifyRestoreBarrier(t.Context(), "diag")
				switch {
				case c.want == "":
					if !b.Continued || b.StartNote != "" {
						t.Fatal(b, err)
					}
				case bootInstead:
					if b.Continued || b.KeepApp || !strings.Contains(b.StartNote, c.want) || strings.Contains(err.Error(), "snapshot") {
						t.Fatal(b, err)
					}
				case err == nil || !strings.Contains(err.Error(), "did not load snapshot clivm_v1") || !strings.Contains(err.Error(), c.want):
					t.Fatal(b, err)
				}
			})
		}
	}
}
