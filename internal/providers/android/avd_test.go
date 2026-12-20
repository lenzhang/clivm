package android

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"clivm/internal/providers"
)

func TestHeadless(t *testing.T) {
	args, err := EmulatorArgs("Pixel_9", 5554)
	if err != nil || strings.Join(args, " ") != "-avd Pixel_9 -no-window -no-audio -no-snapshot -gpu swiftshader_indirect -no-boot-anim -port 5554" {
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

func TestAVDSnapshotRestore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ANDROID_AVD_HOME", home)
	t.Setenv("CLIVM_ANDROID_SNAPSHOT", "")
	ctx := t.Context()
	r := NewProvider("Pixel", 5554)
	if _, err := r.Create(ctx, providers.InstanceSpec{InstanceID: "source", WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	defer r.Destroy(ctx, "source")
	tag := "clivm_v1"
	path, err := r.tagDir(tag)
	if err != nil {
		t.Fatal(err)
	}
	r.adapter.Run = func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "adb" || strings.Join(args, " ") != "-s emulator-5554 emu avd snapshot save "+tag {
			t.Fatal(bin, args)
		}
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		return nil, os.WriteFile(filepath.Join(path, "state"), []byte("saved"), 0600)
	}
	dir := t.TempDir()
	if _, err = r.SaveSnapshot(ctx, "source", dir, providers.SnapshotSaveOptions{Name: "v1"}); err != nil {
		t.Fatal(err)
	}
	if err = os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	fork := NewProvider("Pixel", 5556)
	if _, err = fork.Create(ctx, providers.InstanceSpec{InstanceID: "fork", CheckpointPath: dir, WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	defer fork.Destroy(ctx, "fork")
	args, err := EmulatorArgsForInstance(fork.name, fork.port, fork.Snapshot, fork.readOnly)
	if err != nil || !strings.Contains(strings.Join(args, " "), "-read-only -snapshot "+tag) {
		t.Fatal(args, err)
	}
	if err = os.WriteFile(filepath.Join(path, "state"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "avd_snapshot", "state"))
	if err != nil || string(b) != "saved" {
		t.Fatal(string(b), err)
	}
}
