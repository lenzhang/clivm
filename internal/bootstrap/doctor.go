package bootstrap

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"

	"clivm/internal/protocol"
	"clivm/internal/providers/harmony"
)

type TargetReport struct {
	Target   protocol.TargetOS `json:"target"`
	Status   string            `json:"status"`
	Found    map[string]string `json:"found"`
	Missing  []string          `json:"missing,omitempty"`
	Optional map[string]string `json:"optional,omitempty"`
	Setup    string            `json:"setup,omitempty"`
}

type DoctorReport struct {
	Targets    []TargetReport `json:"targets"`
	FFmpeg     string         `json:"ffmpeg"`
	Hypervisor string         `json:"hypervisor"`
}

func (r DoctorReport) String() string {
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "TARGET\tSTATUS\tDETAILS")
	for _, t := range r.Targets {
		details := strings.Join(slices.Sorted(maps.Keys(t.Found)), ", ")
		if len(t.Missing) > 0 {
			details = "Need " + strings.Join(t.Missing, ", ") + "  →  " + t.Setup
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", t.Target, t.Status, details)
		for _, key := range slices.Sorted(maps.Keys(t.Optional)) {
			fmt.Fprintf(w, "\toptional\t%s  %s\n", key, t.Optional[key])
		}
	}
	w.Flush()
	fmt.Fprintf(&b, "Host   ffmpeg %s   acceleration %s", first(r.FFmpeg, "missing (MP4 unavailable)"), r.Hypervisor)
	return b.String()
}

func executable(name string) string {
	bin, _ := exec.LookPath(name)
	return bin
}

func file(paths ...string) string {
	for _, path := range paths {
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
			abs, _ := filepath.Abs(path)
			return abs
		}
	}
	return ""
}

func inspect(ctx context.Context, target protocol.TargetOS, cfg HostConfig) (TargetReport, error) {
	r := TargetReport{Target: target, Status: "ready", Found: map[string]string{}, Optional: map[string]string{}}
	check := func(name, path string) {
		if path == "" {
			r.Missing = append(r.Missing, name)
		} else {
			r.Found[name] = path
		}
	}
	switch target {
	case protocol.TargetHarmonyOS:
		img, err := harmony.ResolveImages(cfg.OpenHarmonyDir)
		bin := img.QEMU
		if bin == "" {
			bin = "qemu-system-aarch64"
			if runtime.GOARCH == "amd64" {
				bin = "qemu-system-x86_64"
			}
		}
		if err != nil {
			check("openharmony-qemu images", "")
		} else {
			check("openharmony-qemu images", img.Dir)
		}
		check(bin, executable(bin))
		check("qemu-img", executable("qemu-img"))
		hdc, _ := harmony.DiscoverHDC(cfg.HDCPath)
		check("hdc", hdc)
		r.Optional["deveco-emu"] = "not installed"
		if st, err := os.Stat("/Applications/DevEco-Studio.app"); err == nil && st.IsDir() {
			r.Optional["deveco-emu"] = "installed"
		}
	case protocol.TargetAndroid:
		a := discoverAndroid(ctx, cfg)
		check("adb", a.adb)
		check("emulator", a.emulator)
		check("AVD", a.avd)
		check("clivm-fastui.jar", a.jar)
		if a.root != "" {
			r.Found["Android SDK"] = a.root
		}
	case protocol.TargetIOS:
		cmd, udid := simulator(ctx, cfg.IOSTemplateUDID)
		check("simctl", cmd)
		check("iOS simulator", udid)
	case protocol.TargetMacOS, protocol.TargetWindows:
		dir, staged := findTemplate(target, cfg)
		if target == protocol.TargetMacOS {
			check("macOS template", dir)
			if dir == "" || file(filepath.Join(dir, "Disk.img")) == "" {
				check("qemu-system-aarch64", executable("qemu-system-aarch64"))
			}
			for _, name := range []string{"clivm-vz-runner", "clivm-macos-helper"} {
				r.Optional[name] = first(macHelper(name), "not installed")
			}
		} else {
			check("Windows template", dir)
			bin := windowsQEMU()
			check(bin, executable(bin))
			check("qemu-img", executable("qemu-img"))
			check("swtpm", executable("swtpm"))
			firmware := cfg.WindowsFirmware
			if firmware == "" {
				firmware = WindowsFirmware(first(dir, staged, cfg.WindowsTemplate))
			}
			check("UEFI firmware", file(firmware))
		}
		if dir == "" {
			r.Setup = templateGuide(target)
			if staged != "" {
				r.Found["installation media"] = staged
				r.Setup = fmt.Sprintf("Finish guest installation first. See clivm template inspect %q --json", staged)
			}
		}
	default:
		return r, fmt.Errorf("unknown target %q", target)
	}
	if len(r.Missing) > 0 {
		r.Status = "missing"
		r.Setup = first(r.Setup, "clivm setup --target "+string(target))
	}
	return r, ctx.Err()
}

func Doctor(ctx context.Context, target protocol.TargetOS) (DoctorReport, error) {
	var r DoctorReport
	cfg, err := LoadHostConfig()
	if err != nil {
		return r, err
	}
	selected := targets
	if target != "" && target != "all" {
		selected = []protocol.TargetOS{target}
	}
	for _, target := range selected {
		t, err := inspect(ctx, target, cfg.Effective())
		if err != nil {
			return r, err
		}
		r.Targets = append(r.Targets, t)
	}
	r.FFmpeg = executable("ffmpeg")
	r.Hypervisor = harmony.HostAcceleration(ctx)
	return r, ctx.Err()
}
