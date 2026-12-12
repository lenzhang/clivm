package android

import (
	"context"
	"errors"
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
	h, err := r.Create(t.Context(), providers.InstanceSpec{InstanceID: "test"})
	if err != nil || h.ControlEndpoint != "emulator-5554" {
		t.Fatal(h, err)
	}
	if err = r.Destroy(t.Context(), "test"); err != nil {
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
	if _, err := r.Create(ctx, providers.InstanceSpec{InstanceID: "one"}); err != nil {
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
