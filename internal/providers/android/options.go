package android

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// DefaultGPU renders in software, so it also works on hosts without a GPU
// the emulator can use.
const DefaultGPU = "swiftshader_indirect"

// GPUModes lists the -gpu modes the emulator accepts. Recent releases take
// software, lavapipe, swiftshader and swangle. Older ones take the
// *_indirect names, guest and auto-no-window.
var GPUModes = []string{"auto", "auto-no-window", "host", "software", "lavapipe", "swiftshader", "swiftshader_indirect", "swangle", "swangle_indirect", "angle_indirect", "guest"}

// EmulatorOptions are the parts of the emulator command line that vary by
// instance or host.
type EmulatorOptions struct {
	// Snapshot boots a saved snapshot without saving it again on exit.
	Snapshot string
	// ReadOnly lets several emulators share one AVD.
	ReadOnly bool
	// GPU is the -gpu mode. Empty means DefaultGPU.
	GPU string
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
		gpu = DefaultGPU
	}
	args = append(args, "-gpu", gpu, "-no-boot-anim", "-port", strconv.Itoa(port))
	return append(args, o.ExtraArgs...), nil
}

// SplitArgs splits a shell-style argument string such as the value of
// CLIVM_ANDROID_EMULATOR_ARGS. Single and double quotes group words and a
// backslash escapes the next character. Nothing is expanded.
func SplitArgs(s string) ([]string, error) {
	var (
		args    []string
		word    strings.Builder
		inWord  bool
		quote   rune
		escaped bool
	)
	for _, r := range s {
		switch {
		case escaped:
			word.WriteRune(r)
			escaped = false
		case quote == '\'':
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\\':
			escaped, inWord = true, true
		case quote == '"':
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case unicode.IsSpace(r):
			if inWord {
				args = append(args, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 || escaped {
		return nil, errors.New("unterminated quote or trailing backslash")
	}
	if inWord {
		args = append(args, word.String())
	}
	return args, nil
}
