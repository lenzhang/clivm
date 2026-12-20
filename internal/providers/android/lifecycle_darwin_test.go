package android

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"clivm/internal/providers"
)

func TestLifecycle(t *testing.T) {
	dir := t.TempDir()
	// Isolate both PATH and SDK fallbacks from real installations.
	t.Setenv("PATH", dir)
	t.Setenv("ANDROID_SDK_ROOT", dir)
	t.Setenv("ANDROID_HOME", dir)
	t.Setenv("HOME", dir)
	stub := `#!/bin/bash
for i in {1..200}; do
    [ -f "$HOME/quit" ] && exit 0
    /bin/sleep 0.05
done
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "emulator"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	r := NewProvider("test", 5556)
	ctx := t.Context()
	if _, err := r.Create(ctx, providers.InstanceSpec{InstanceID: "local", WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if r.id != "" {
			r.Destroy(context.Background(), "local")
		}
	})
	a, err := r.Adapter("local")
	if err != nil {
		t.Fatal(err)
	}
	var bootChecks, packageChecks, shutdowns int
	a.Run = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "adb" || args[0] != "-s" || args[1] != "emulator-5556" {
			t.Fatal(bin, args)
		}
		switch strings.Join(args[2:], " ") {
		case "shell getprop sys.boot_completed":
			bootChecks++
			if bootChecks == 1 {
				return []byte("0"), nil
			}
			return []byte("1"), nil
		case "shell pm path android":
			if bootChecks < 2 {
				t.Fatal("probed packages before boot completed")
			}
			packageChecks++
			if packageChecks == 1 {
				return []byte("Can't find service: package"), nil
			}
			return []byte("package:/system/framework/framework-res.apk\n"), nil
		case "emu kill":
			shutdowns++
			return nil, os.WriteFile(filepath.Join(dir, "quit"), nil, 0600)
		case "shell date +%s":
			return []byte(strconv.FormatInt(time.Now().Unix(), 10)), nil
		case "emu avd stop", "emu avd start":
			return []byte("OK"), nil
		case "exec-out screencap -p":
			var b bytes.Buffer
			err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 4)))
			return b.Bytes(), err
		default:
			return nil, errors.New("unexpected probe")
		}
	}
	if err = r.Start(ctx, "local"); err != nil {
		t.Fatal(err)
	}
	if err = r.Start(ctx, "local"); err == nil {
		t.Fatal("duplicate start")
	}
	if b, err := r.VerifyRestoreBarrier(ctx, "local"); err != nil || !b.GraphicsCanaryOK || packageChecks != 2 {
		t.Fatal(b, err)
	}
	if err = r.Pause(ctx, "local"); err != nil {
		t.Fatal(err)
	}
	if err = r.Resume(ctx, "local"); err != nil {
		t.Fatal(err)
	}
	cmd := r.emu.cmd
	if err = r.Destroy(ctx, "local"); err != nil {
		t.Fatal(err)
	}
	if shutdowns != 1 || !cmd.ProcessState.Success() {
		t.Fatal("expected one graceful shutdown", shutdowns, cmd.ProcessState)
	}
}
