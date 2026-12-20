package android

import (
	"slices"
	"strings"
	"testing"

	"clivm/internal/providers"
)

func TestSplitArgs(t *testing.T) {
	for in, want := range map[string][]string{
		"":                                   nil,
		"  -memory 4096\t-cores 4 ":          {"-memory", "4096", "-cores", "4"},
		`-prop 'persist.sys.locale=en US'`:   {"-prop", "persist.sys.locale=en US"},
		`-dns-server "8.8.8.8,1.1.1.1" a\ b`: {"-dns-server", "8.8.8.8,1.1.1.1", "a b"},
		`-feature ''`:                        {"-feature", ""},
	} {
		if got, err := SplitArgs(in); err != nil || !slices.Equal(got, want) {
			t.Fatalf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{`-prop 'unterminated`, `-prop "x`, `trailing\`} {
		if _, err := SplitArgs(in); err == nil {
			t.Fatal(in)
		}
	}
}

func TestEmulatorOptions(t *testing.T) {
	t.Setenv("CLIVM_ANDROID_SNAPSHOT", "")
	t.Setenv("CLIVM_ANDROID_GPU", " host ")
	t.Setenv("CLIVM_ANDROID_EMULATOR_ARGS", `-memory 4096 -feature -Vulkan -prop 'persist.sys.locale=en US'`)
	r := NewProvider("Pixel_9", 5556)
	if _, err := r.Create(t.Context(), providers.InstanceSpec{InstanceID: "opts", WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	defer r.Destroy(t.Context(), "opts")
	args, err := r.emulatorArgs()
	want := "-avd Pixel_9 -no-window -no-audio -no-snapshot -gpu host -no-boot-anim -port 5556 -memory 4096 -feature -Vulkan -prop persist.sys.locale=en US"
	if err != nil || strings.Join(args, " ") != want || args[len(args)-1] != "persist.sys.locale=en US" {
		t.Fatal(args, err)
	}
	for _, gpu := range GPUModes {
		if args, err := EmulatorCommand("Pixel_9", 5554, EmulatorOptions{GPU: gpu}); err != nil || !slices.Contains(args, gpu) {
			t.Fatal(gpu, args, err)
		}
	}
}

func TestEmulatorOptionsRejected(t *testing.T) {
	t.Setenv("CLIVM_ANDROID_SNAPSHOT", "")
	for _, c := range []struct{ gpu, args, want string }{
		{gpu: "opengl", want: `unsupported emulator GPU mode "opengl" (CLIVM_ANDROID_GPU)`},
		{gpu: "host -no-window", want: "CLIVM_ANDROID_GPU"},
		{args: `-prop 'x`, want: "CLIVM_ANDROID_EMULATOR_ARGS: unterminated quote"},
		{args: "-port 5600", want: "would move the console and adb ports"},
		{args: "--ports=5600,5601", want: "would move the console and adb ports"},
		{args: "-memory 2048 -PORTS 5600,5601", want: "-PORTS"},
		{args: "-qemu -display cocoa", want: "passes options to QEMU"},
		{args: "-ui-only snapshot-control", want: "would show a window"},
		{args: "-no_window", want: "is set by CLIVM"},
		{args: "@Other", want: "selects an AVD"},
		{args: "-avd Other", want: "is set by CLIVM"},
		{args: "-gpu host", want: "use CLIVM_ANDROID_GPU"},
		{args: "-read-only", want: "is set by CLIVM"},
		{args: "-snapshot other", want: "use CLIVM_ANDROID_SNAPSHOT"},
		{args: "-no-snapshot-save", want: "snapshots"},
		{args: "-force-snapshot-load", want: "snapshots"},
		{args: "-wipe-data", want: "would write to the AVD"},
		{args: "-writable-system", want: "would write to the AVD"},
		{args: "-usb-passthrough vendorid=0x18d1,productid=0x4ee7", want: "physical USB"},
	} {
		t.Setenv("CLIVM_ANDROID_GPU", c.gpu)
		t.Setenv("CLIVM_ANDROID_EMULATOR_ARGS", c.args)
		r := NewProvider("Pixel_9", 5554)
		h, err := r.Create(t.Context(), providers.InstanceSpec{InstanceID: "bad", WorkDir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), c.want) || h != nil {
			t.Fatalf("%+v: %v", c, err)
		}
	}
}
