package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"clivm/internal/storage"
)

type deviceType struct {
	Identifier string
}

type simRuntime struct {
	Identifier           string
	IsAvailable          bool
	SupportedDeviceTypes []deviceType
}

const iosRuntimePrefix = "com.apple.CoreSimulator.SimRuntime.iOS-"

func simctlList(ctx context.Context, result any, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmdArgs := append([]string{"simctl", "list"}, args...)
	out, err := runCommandOutput(ctx, "xcrun", append(cmdArgs, "-j")...)
	if err != nil {
		return err
	}
	return json.Unmarshal(out, result)
}

func simulator(ctx context.Context, configured string) (string, string) {
	var list struct {
		Devices map[string][]struct {
			Name, UDID  string
			IsAvailable bool
		}
	}
	if simctlList(ctx, &list, "devices", "available") != nil || list.Devices == nil {
		return "", ""
	}
	var named string
	for _, key := range slices.Sorted(maps.Keys(list.Devices)) {
		if !strings.HasPrefix(key, iosRuntimePrefix) {
			continue
		}
		for _, dev := range list.Devices[key] {
			if !dev.IsAvailable || dev.UDID == "" {
				continue
			}
			if dev.Name == "CLIVM-iPhone" {
				named = dev.UDID
			}
			if configured == dev.UDID {
				return "xcrun simctl", dev.UDID
			}
		}
	}
	return "xcrun simctl", named
}

func runtimeVersion(id string) int {
	parts := strings.Split(strings.TrimPrefix(id, iosRuntimePrefix), "-")
	major, _ := strconv.Atoi(parts[0])
	minor := 0
	if len(parts) > 1 {
		minor, _ = strconv.Atoi(parts[1])
	}
	return major*100 + minor
}

func (r *SetupReport) createSimulator(ctx context.Context, cfg *HostConfig) error {
	var list struct{ Runtimes []simRuntime }
	if err := simctlList(ctx, &list, "runtimes"); err != nil {
		return fmt.Errorf("cannot list simulator runtimes: %w", err)
	}
	slices.SortStableFunc(list.Runtimes, func(a, b simRuntime) int { return runtimeVersion(b.Identifier) - runtimeVersion(a.Identifier) })
	var devices struct{ DeviceTypes []deviceType }
	hasIOS := false
	for _, rt := range list.Runtimes {
		if !rt.IsAvailable || !strings.HasPrefix(rt.Identifier, iosRuntimePrefix) {
			continue
		}
		hasIOS = true
		types := rt.SupportedDeviceTypes
		if len(types) == 0 {
			if devices.DeviceTypes == nil {
				if err := simctlList(ctx, &devices, "devicetypes"); err != nil {
					return fmt.Errorf("cannot list simulator device types: %w", err)
				}
			}
			types = devices.DeviceTypes
		}
		var phone string
		const prefix = "com.apple.CoreSimulator.SimDeviceType.iPhone-"
		for _, d := range types {
			if !strings.HasPrefix(d.Identifier, prefix) {
				continue
			}
			if phone == "" || d.Identifier == prefix+"15" {
				phone = d.Identifier
			}
			if d.Identifier == prefix+"16" {
				phone = d.Identifier
				break
			}
		}
		if phone == "" {
			continue
		}
		r.Steps = append(r.Steps, "Create CLIVM-iPhone "+phone+" "+rt.Identifier)
		if r.DryRun {
			return nil
		}
		cmd := exec.CommandContext(ctx, "xcrun", "simctl", "create", "CLIVM-iPhone", phone, rt.Identifier)
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("simctl create CLIVM-iPhone: %w", err)
		}
		udid := strings.TrimSpace(string(out))
		if udid == "" || strings.ContainsAny(udid, " \t\r\n") {
			return fmt.Errorf("invalid simctl create output %q", udid)
		}
		cfg.IOSTemplateUDID = udid
		r.Steps = append(r.Steps, "iOS simulator "+udid)
		return nil
	}
	if hasIOS {
		r.Steps = append(r.Steps, "Install an iPhone simulator device type in Xcode.")
	} else {
		r.Steps = append(r.Steps, "Run: xcodebuild -downloadPlatform iOS, then rerun clivm setup --target ios")
	}
	return nil
}

func macHelper(name string) string {
	home, _ := os.UserHomeDir()
	return first(executable(filepath.Join("bin", name)), executable(filepath.Join(home, ".clivm/bin", name)), executable(name))
}

// olderThanSources reports whether a checkout's Swift package in dir has
// changed since binary was built. Outside a checkout it is false.
func olderThanSources(binary, dir string) bool {
	built, err := os.Stat(binary)
	if err != nil {
		return true
	}
	newer := false
	for _, root := range []string{filepath.Join(dir, "Package.swift"), filepath.Join(dir, "Sources")} {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || newer {
				return nil
			}
			if info, err := d.Info(); err == nil && info.Mode().IsRegular() && info.ModTime().After(built.ModTime()) {
				newer = true
			}
			return nil
		})
	}
	return newer
}

// macTool is a Swift package in a CLIVM checkout.
type macTool struct{ dir, name string }

var (
	guestTools = []macTool{
		{"native/macos-helper", "clivm-macos-helper"},
		{"native/macos-vz-runner", "clivm-vz-runner"},
	}
	shareEncoder = macTool{"native/macos-encoder", "clivm-macos-encoder"}
)

// buildShareEncoder installs the program that compresses shared screens on
// the graphics hardware. Sharing works without it, so a failed build is only
// reported. Releases contain it.
func (r *SetupReport) buildShareEncoder(ctx context.Context) {
	if runtime.GOOS != "darwin" || file(filepath.Join(shareEncoder.dir, "Package.swift")) == "" {
		return
	}
	if err := r.buildMacTools(ctx, shareEncoder); err != nil {
		r.Steps = append(r.Steps, fmt.Sprintf("Shared screens use software compression: %v", err))
	}
}

func (r *SetupReport) buildMacTools(ctx context.Context, tools ...macTool) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	swift := executable("swift")
	for _, pkg := range tools {
		if installed := macHelper(pkg.name); installed != "" && !olderThanSources(installed, pkg.dir) {
			continue
		}
		if swift == "" || file(filepath.Join(pkg.dir, "Package.swift")) == "" {
			r.Steps = append(r.Steps, "Build "+pkg.name+" from a CLIVM checkout with Swift.")
			continue
		}
		sign := pkg.name == "clivm-vz-runner"
		entitlements := filepath.Join(pkg.dir, "clivm-vz.entitlements")
		if sign && (executable("codesign") == "" || file(entitlements) == "") {
			r.Steps = append(r.Steps, "Signing clivm-vz-runner requires codesign and "+entitlements)
			continue
		}
		r.Steps = append(r.Steps, "Build "+pkg.name+" with Swift")
		if sign {
			r.Steps = append(r.Steps, "Ad-hoc sign "+pkg.name+" with "+entitlements)
		}
		if r.DryRun {
			continue
		}
		if err := runTool(exec.CommandContext(ctx, swift, "build", "--package-path", pkg.dir, "-c", "release", "--product", pkg.name)); err != nil {
			return err
		}
		src := filepath.Join(pkg.dir, ".build", "release", pkg.name)
		if executable(src) == "" {
			return fmt.Errorf("missing Swift product %s", src)
		}
		if sign {
			if err := runTool(exec.CommandContext(ctx, "codesign", "--force", "--sign", "-", "--entitlements", entitlements, src)); err != nil {
				return err
			}
		}
		for _, dir := range []string{filepath.Join(home, ".clivm/bin"), "bin"} {
			if err := os.MkdirAll(dir, 0700); err != nil {
				return err
			}
			dst := filepath.Join(dir, pkg.name)
			// A new file, not an overwrite, so a running copy keeps its
			// valid code signature.
			if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if _, err := storage.NewDriver().CloneFile(ctx, src, dst); err != nil {
				return err
			}
			r.Steps = append(r.Steps, "Installed "+dst)
		}
	}
	return nil
}
