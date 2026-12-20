//go:build unix

package android

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeADB installs a stub adb as the only SDK tool and returns the file
// that records its arguments.
func fakeADB(t *testing.T, body string) string {
	dir := t.TempDir()
	// Isolate both PATH and SDK fallbacks from real installations.
	t.Setenv("PATH", dir)
	t.Setenv("ANDROID_SDK_ROOT", dir)
	t.Setenv("ANDROID_HOME", dir)
	t.Setenv("HOME", dir)
	argv := filepath.Join(dir, "argv")
	script := "#!/bin/sh\necho \"$@\" > '" + argv + "'\n" + body
	if err := os.WriteFile(filepath.Join(dir, "adb"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return argv
}

func TestADBStderr(t *testing.T) {
	argv := fakeADB(t, "echo \"adb: device 'emulator-5554' not found\" >&2\nexit 1\n")
	a, err := NewAdapter("emulator-5554", "com.test.app")
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.BootStatus(t.Context())
	var exit *exec.ExitError
	if err == nil || !errors.As(err, &exit) || exit.ExitCode() != 1 ||
		err.Error() != "adb shell: exit status 1: adb: device 'emulator-5554' not found" {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(argv); err != nil || string(b) != "-s emulator-5554 shell getprop sys.boot_completed\n" {
		t.Fatal(string(b), err)
	}
}

func TestADBStderrBounded(t *testing.T) {
	fakeADB(t, `i=0
while [ $i -lt 200 ]; do
	printf 'noise %03d ................................\n' $i >&2
	i=$((i+1))
done
echo 'adb: device offline' >&2
exit 1
`)
	a, err := NewAdapter("emulator-5556", "")
	if err != nil {
		t.Fatal(err)
	}
	err = a.Power(t.Context(), false)
	if err == nil || !strings.HasPrefix(err.Error(), "adb emu: exit status 1: ...") ||
		!strings.HasSuffix(err.Error(), "adb: device offline") || len(err.Error()) > maxADBStderr+64 {
		t.Fatal(err)
	}
}

func TestADBExitWithoutStderr(t *testing.T) {
	fakeADB(t, "exit 3\n")
	a, err := NewAdapter("emulator-5554", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Shutdown(t.Context()); err == nil || err.Error() != "adb emu: exit status 3" {
		t.Fatal(err)
	}
}
