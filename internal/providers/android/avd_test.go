package android

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"clivm/internal/providers"
)

func TestPortPoolRecyclesAndSkipsBusyPorts(t *testing.T) {
	pool := NewPortPool(5680)
	pool.check = func(int) bool { return true }
	first, err := pool.acquire()
	if err != nil || first != 5680 {
		t.Fatal(first, err)
	}
	second, err := pool.acquire()
	if err != nil || second != 5682 {
		t.Fatal(second, err)
	}
	if port, err := pool.acquire(); err == nil {
		t.Fatalf("exhausted pool gave port %d", port)
	}
	pool.release(first)
	if again, err := pool.acquire(); err != nil || again != first {
		t.Fatal(again, err)
	}
	pool.release(first)
	pool.release(second)

	busy := NewPortPool(5680)
	busy.check = func(port int) bool { return port != 5680 }
	if port, err := busy.acquire(); err != nil || port != 5682 {
		t.Fatal(port, err)
	}
}

func TestProviderWithPortPool(t *testing.T) {
	pool := NewPortPool(5680)
	pool.check = func(int) bool { return true }
	ctx := t.Context()
	r := NewProviderWithPorts("Pixel", pool)
	h, err := r.Create(ctx, providers.InstanceSpec{InstanceID: "one", WorkDir: t.TempDir()})
	if err != nil || h.ControlEndpoint != "emulator-5680" {
		t.Fatal(h, err)
	}
	if err = r.Destroy(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	// The released port is the next one handed out.
	fork := NewProviderWithPorts("Pixel", pool)
	h, err = fork.Create(ctx, providers.InstanceSpec{InstanceID: "two", WorkDir: t.TempDir()})
	if err != nil || h.ControlEndpoint != "emulator-5680" {
		t.Fatal(h, err)
	}
	if err = fork.Destroy(ctx, "two"); err != nil {
		t.Fatal(err)
	}
	// A failed Create also returns its port.
	bad := NewProviderWithPorts("Pixel", pool)
	if _, err = bad.Create(ctx, providers.InstanceSpec{InstanceID: "bad", CheckpointPath: t.TempDir(), WorkDir: t.TempDir()}); err == nil {
		t.Fatal("created without snapshot metadata")
	}
	next, err := pool.acquire()
	if err != nil || next != 5680 {
		t.Fatal(next, err)
	}
}

func TestHeadless(t *testing.T) {
	args, err := EmulatorArgs("Pixel_9", 5554)
	if err != nil || strings.Join(args, " ") != "-avd Pixel_9 -no-window -no-audio -no-snapshot -gpu "+DefaultGPU(runtime.GOOS, "")+" -no-boot-anim -port 5554" {
		t.Fatal(args, err)
	}
	r := NewProvider("Pixel_9", 5554)
	work := t.TempDir()
	h, err := r.Create(t.Context(), providers.InstanceSpec{InstanceID: "test", WorkDir: work})
	if err != nil || h.ControlEndpoint != "emulator-5554" || filepath.Dir(h.WorkDir) != work {
		t.Fatal(h, err)
	}
	if err = r.Destroy(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}
	// The instance directory is removed and the shared work root is kept.
	if _, err = os.Stat(h.WorkDir); !os.IsNotExist(err) {
		t.Fatal("instance directory left behind", err)
	}
	if _, err = os.Stat(work); err != nil {
		t.Fatal(err)
	}
}

func TestWarmSnapshot(t *testing.T) {
	t.Setenv("CLIVM_ANDROID_SNAPSHOT", "warm-35")
	r := NewProvider("Pixel_9", 5554)
	args, err := EmulatorArgsWithSnapshot(r.name, r.port, r.Snapshot)
	if err != nil || strings.Join(args, " ") != "-avd Pixel_9 -no-window -no-audio -snapshot warm-35 -no-snapshot-save -gpu swiftshader_indirect -no-boot-anim -port 5554" {
		t.Fatal(args, err)
	}
	ctx := t.Context()
	if _, err := r.Create(ctx, providers.InstanceSpec{InstanceID: "one", WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	a, err := r.Adapter("one")
	if err != nil {
		t.Fatal(err)
	}
	var saves int
	a.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "adb" || strings.Join(args, " ") != "-s emulator-5554 emu avd snapshot save warm-35" {
			t.Fatal(bin, args)
		}
		saves++
		if saves == 2 {
			return []byte("KO: save failed"), nil
		}
		return []byte("OK"), nil
	}
	if err := r.SaveWarmSnapshot(ctx, "one", r.Snapshot); err != nil {
		t.Fatal(err)
	}
	if err := r.SaveWarmSnapshot(ctx, "one", r.Snapshot); err == nil {
		t.Fatal("ignored console error")
	}
	for _, invalid := range []string{"../escape", "-bad", "two words", "name\nkill"} {
		if _, err := EmulatorArgsWithSnapshot("Pixel_9", 5554, invalid); err == nil {
			t.Fatal(invalid)
		}
		if err := r.SaveWarmSnapshot(ctx, "one", invalid); err == nil {
			t.Fatal(invalid)
		}
	}
	a.Serial = "invalid"
	if err := r.SaveWarmSnapshot(ctx, "one", r.Snapshot); !errors.Is(err, ErrNonEmulatorSerialRefused) || saves != 2 {
		t.Fatal(saves, err)
	}
}

const testBootID = "3f1c0a5e-8d52-4a0e-9a55-0c4d5f1f7a21"

func TestAVDSnapshotRestore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ANDROID_AVD_HOME", home)
	t.Setenv("CLIVM_ANDROID_SNAPSHOT", "")
	// The .ini path points at the AVD data directory, as for a custom AVD location.
	custom := filepath.Join(t.TempDir(), "custom-pixel.avd")
	if err := os.MkdirAll(custom, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "Pixel.ini"), []byte("path="+custom+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	r := NewProvider("Pixel", 5554)
	if _, err := r.Create(ctx, providers.InstanceSpec{InstanceID: "source", WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	defer r.Destroy(ctx, "source")
	tag := "clivm_v1"
	path, err := r.tagDir(tag)
	if err != nil || path != filepath.Join(custom, "snapshots", tag) {
		t.Fatal(path, err)
	}
	r.adapter.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		switch cmd := strings.Join(args, " "); {
		case bin == "adb" && cmd == "-s emulator-5554 shell cat /proc/sys/kernel/random/boot_id":
			return []byte(testBootID + "\n"), nil
		case bin == "adb" && cmd == "-s emulator-5554 shell dumpsys window windows":
			return nil, nil
		case bin != "adb" || cmd != "-s emulator-5554 emu avd snapshot save "+tag:
			t.Fatal(bin, args)
		}
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		return nil, errors.Join(
			os.WriteFile(filepath.Join(path, "state"), []byte("saved"), 0600),
			os.WriteFile(filepath.Join(path, "hardware.ini"), []byte("hw.gpu.mode = host\n"), 0600))
	}
	dir := t.TempDir()
	config := filepath.Join(custom, "config.ini")
	if err := os.WriteFile(config, []byte("fastboot.forceColdBoot = yes\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = r.SaveSnapshot(ctx, "source", dir, providers.SnapshotSaveOptions{Name: "v1"}); err == nil || !strings.Contains(err.Error(), "Cold Boot") {
		t.Fatal("saved a snapshot that the emulator will ignore", err)
	}
	if err := os.WriteFile(config, []byte("fastboot.forceColdBoot = no\n"), 0600); err != nil {
		t.Fatal(err)
	}
	art, err := r.SaveSnapshot(ctx, "source", dir, providers.SnapshotSaveOptions{Name: "v1"})
	if err != nil || art.Metadata["memory"] != "saved" {
		t.Fatal(art, err)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("AVD snapshot tag left behind after saving", err)
	}
	work := t.TempDir()
	if _, err = NewProvider("Pixel", 5558).Create(ctx, providers.InstanceSpec{InstanceID: "boot", CheckpointPath: dir, WorkDir: work, Cold: true}); err == nil || !strings.Contains(err.Error(), "--cold") {
		t.Fatal("a saved guest can only continue", err)
	}
	if left, err := os.ReadDir(work); err != nil || len(left) != 0 {
		t.Fatal(left, err)
	}
	fork := NewProvider("Pixel", 5556)
	if _, err = fork.Create(ctx, providers.InstanceSpec{InstanceID: "fork", CheckpointPath: dir, WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	defer fork.Destroy(ctx, "fork")
	args, err := fork.emulatorArgs()
	if cmd := strings.Join(args, " "); err != nil || !strings.Contains(cmd, "-read-only -snapshot "+tag) || !strings.Contains(cmd, "-gpu host") {
		t.Fatal(args, err)
	}
	if _, err := fork.SaveSnapshot(ctx, "fork", t.TempDir(), providers.SnapshotSaveOptions{Name: "v2"}); err == nil || !strings.Contains(err.Error(), "--cold") {
		t.Fatal(err)
	}
	if err := fork.SnapshotFits(dir); err != nil {
		t.Fatal(err)
	}
	if err := SnapshotFits(dir, "Other"); err == nil {
		t.Fatal("fits another AVD")
	}
	b, err := os.ReadFile(filepath.Join(path, "state"))
	if err != nil || string(b) != "saved" {
		t.Fatal(string(b), err)
	}
	if err = os.WriteFile(filepath.Join(path, "state"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile(filepath.Join(dir, "avd_snapshot", "state"))
	if err != nil || string(b) != "saved" {
		t.Fatal(string(b), err)
	}

	// A leaked tag without this snapshot's marker is replaced from the store.
	if err = os.Remove(filepath.Join(path, ".clivm_snapshot_id")); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(path, "state"), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	again := NewProvider("Pixel", 5558)
	if _, err = again.Create(ctx, providers.InstanceSpec{InstanceID: "again", CheckpointPath: dir, WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	defer again.Destroy(ctx, "again")
	if b, err = os.ReadFile(filepath.Join(path, "state")); err != nil || string(b) != "saved" {
		t.Fatal(string(b), err)
	}

	// Another start drops copies that none has used for an hour.
	old := filepath.Join(custom, "snapshots", "clivm_old")
	mine := filepath.Join(custom, "snapshots", "clivm_mine") // has no marker
	for _, dir := range []string{old, mine} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(old, snapshotIDFile), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(old, snapshotIDFile), past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if _, err := again.restoreSnapshot(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("kept an unused copy", err)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatal("removed a snapshot that is not a copy", err)
	}

	// The settings changed, so a start boots instead only if it may.
	if err := os.WriteFile(config, []byte("fastboot.forceColdBoot = yes\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fork.SnapshotFits(dir); err == nil {
		t.Fatal("fits an AVD that ignores snapshots")
	}
	if err := os.WriteFile(config, []byte("fastboot.forceColdBoot = no\nhw.lcd.width = 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fork.SnapshotFits(dir); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "android_snapshot.json")); err != nil {
		t.Fatal(err)
	}
	boot := NewProvider("Pixel", 5560)
	spec := providers.InstanceSpec{InstanceID: "boot", CheckpointPath: dir, WorkDir: t.TempDir()}
	if _, err := boot.Create(ctx, spec); err == nil {
		t.Fatal("created from a broken snapshot")
	}
	spec.BootInstead = true
	if _, err := boot.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	defer boot.Destroy(ctx, "boot")
	if boot.Snapshot != "" || boot.startNote == "" {
		t.Fatal(boot.Snapshot, boot.startNote)
	}
}

func TestAVDSnapshotTagDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ANDROID_AVD_HOME", home)
	t.Setenv("ANDROID_USER_HOME", "")
	t.Setenv("ANDROID_SDK_HOME", "")
	t.Setenv("ANDROID_EMULATOR_HOME", "")
	r := NewProvider("Pixel", 5554)
	if _, err := r.tagDir("clivm_v1"); err == nil {
		t.Fatal("resolved a tag for a missing AVD")
	}
	if err := os.MkdirAll(filepath.Join(home, "Pixel.avd"), 0700); err != nil {
		t.Fatal(err)
	}
	if path, err := r.tagDir("clivm_v1"); err != nil || path != filepath.Join(home, "Pixel.avd", "snapshots", "clivm_v1") {
		t.Fatal(path, err)
	}

	// SaveSnapshot reports an emulator save that produced no tag directory.
	t.Setenv("CLIVM_ANDROID_SNAPSHOT", "")
	if _, err := r.Create(t.Context(), providers.InstanceSpec{InstanceID: "source", WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	defer r.Destroy(t.Context(), "source")
	r.adapter.Run = func(context.Context, string, ...string) ([]byte, error) { return []byte(testBootID), nil }
	if _, err := r.SaveSnapshot(t.Context(), "source", t.TempDir(), providers.SnapshotSaveOptions{Name: "v1"}); err == nil || !strings.Contains(err.Error(), "was not created") {
		t.Fatal(err)
	}
}
