package android

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// SoftwareGPU works on hosts without a GPU the emulator can use.
const SoftwareGPU = "swiftshader_indirect"

// DefaultGPU returns the renderer for a host system. Every Mac has a GPU that
// the headless emulator can use. It draws about three times as many pictures
// per second as software rendering, which also lets System UI time out during
// the boot on a busy host. A saved snapshot loads only with the renderer that
// saved it, so snapshots keep the software default they had.
func DefaultGPU(goos, snapshot string) string {
	if goos == "darwin" && snapshot == "" {
		return "host"
	}
	return SoftwareGPU
}

// GPUModes lists the -gpu modes the emulator accepts. Emulator 37.4 takes
// auto, host, software, lavapipe, swiftshader, swangle and guest, and still
// maps the older swiftshader_indirect and swangle_indirect names. For any
// other name, including the older auto-no-window and angle_indirect, it
// logs an error and quietly renders with auto, so those are refused here.
var GPUModes = []string{"auto", "host", "software", "lavapipe", "swiftshader", "swiftshader_indirect", "swangle", "swangle_indirect", "guest"}

// EmulatorOptions are the parts of the emulator command line that vary by
// instance or host.
type EmulatorOptions struct {
	// Snapshot boots a saved snapshot without saving it again on exit.
	Snapshot string
	// ReadOnly lets several emulators share one AVD.
	ReadOnly bool
	// GPU is the -gpu mode. Empty means DefaultGPU for this host.
	GPU string
	// GRPCPort serves the live screen on loopback, 0 for none.
	GRPCPort int
	// ExtraArgs follow the options CLIVM sets.
	ExtraArgs []string
}

// reservedOptions maps emulator options that ExtraArgs may not contain to
// the reason. They would replace options CLIVM sets, show a window, move
// the console and adb ports that the emulator-<port> serial is scoped to,
// write to the AVD or reach physical USB devices.
var reservedOptions = map[string]string{
	"avd":                 "is set by CLIVM",
	"no-window":           "is set by CLIVM",
	"port":                "would move the console and adb ports",
	"ports":               "would move the console and adb ports",
	"gpu":                 "is set by CLIVM: use CLIVM_ANDROID_GPU",
	"read-only":           "is set by CLIVM",
	"snapshot":            "is set by CLIVM: use CLIVM_ANDROID_SNAPSHOT",
	"no-snapshot":         "would change how CLIVM boots and keeps snapshots",
	"no-snapshot-save":    "would change how CLIVM boots and keeps snapshots",
	"no-snapshot-load":    "would change how CLIVM boots and keeps snapshots",
	"force-snapshot-load": "would change how CLIVM boots and keeps snapshots",
	"wipe-data":           "would write to the AVD",
	"writable-system":     "would write to the AVD",
	"qemu":                "passes options to QEMU, which can open a window or replace the managed ports",
	"ui-only":             "would show a window",
	"usb-passthrough":     "would reach physical USB devices",
	"grpc":                "is set by CLIVM",
	"grpc-use-token":      "is set by CLIVM",
	"grpc-use-jwt":        "would replace the authentication CLIVM uses",
}

// ValidateEmulatorOptions checks a GPU mode and extra emulator options.
func ValidateEmulatorOptions(gpu string, extra []string) error {
	if gpu != "" && !slices.Contains(GPUModes, gpu) {
		return fmt.Errorf("unsupported emulator GPU mode %q (CLIVM_ANDROID_GPU): use one of %s", gpu, strings.Join(GPUModes, ", "))
	}
	for _, arg := range extra {
		if strings.HasPrefix(arg, "@") {
			return fmt.Errorf("emulator option %s in CLIVM_ANDROID_EMULATOR_ARGS selects an AVD, which is set by CLIVM", arg)
		}
		name, ok := strings.CutPrefix(arg, "-")
		if !ok {
			continue
		}
		// The emulator spells options with - or _. Accept -- and = forms too.
		name, _, _ = strings.Cut(strings.TrimPrefix(name, "-"), "=")
		name = strings.ReplaceAll(strings.ToLower(name), "_", "-")
		if reason, ok := reservedOptions[name]; ok {
			return fmt.Errorf("emulator option %s in CLIVM_ANDROID_EMULATOR_ARGS %s", arg, reason)
		}
	}
	return nil
}

// EmulatorCommand returns the arguments for a headless emulator on an even
// console port in 5554..5682. Extra options come last, so none of them can
// take a value meant for an option CLIVM sets.
func EmulatorCommand(name string, port int, o EmulatorOptions) ([]string, error) {
	if !avdName.MatchString(name) || port < 5554 || port > 5682 || port%2 != 0 {
		return nil, errors.New("expected AVD name and even console port 5554..5682")
	}
	if err := ValidateEmulatorOptions(o.GPU, o.ExtraArgs); err != nil {
		return nil, err
	}
	args := []string{"-avd", name, "-no-window", "-no-audio"}
	if o.ReadOnly {
		args = append(args, "-read-only")
	}
	if o.Snapshot == "" {
		args = append(args, "-no-snapshot")
	} else {
		if !avdName.MatchString(o.Snapshot) {
			return nil, errors.New("invalid snapshot name")
		}
		args = append(args, "-snapshot", o.Snapshot, "-no-snapshot-save")
	}
	gpu := o.GPU
	if gpu == "" {
		gpu = DefaultGPU(runtime.GOOS, o.Snapshot)
	}
	args = append(args, "-gpu", gpu, "-no-boot-anim", "-port", strconv.Itoa(port))
	if o.GRPCPort != 0 {
		// Without -grpc-use-token, -grpc turns authentication off.
		args = append(args, "-grpc", strconv.Itoa(o.GRPCPort), "-grpc-use-token")
	}
	return append(args, o.ExtraArgs...), nil
}
