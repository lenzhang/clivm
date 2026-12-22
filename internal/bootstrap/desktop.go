package bootstrap

import (
	"os"
	"path/filepath"
	"strings"

	"clivm/internal/protocol"
	"clivm/internal/providers/darwin"
	"clivm/internal/providers/qemu"
	"clivm/internal/providers/unixnu"
	"clivm/internal/template"
)

func windowsQEMU() string {
	if executable("qemu-system-aarch64") == "" && executable("qemu-system-x86_64") != "" {
		return "qemu-system-x86_64"
	}
	return "qemu-system-aarch64"
}

func WindowsFirmware(dir string) string {
	if path := first(os.Getenv("CLIVM_QEMU_FIRMWARE"), os.Getenv("CLIVM_WIN_FIRMWARE")); path != "" {
		return path
	}
	bin := windowsQEMU()
	names := []string{"edk2-aarch64-code.fd", "AAVMF_CODE.fd"}
	if bin == "qemu-system-x86_64" {
		names = []string{"edk2-x86_64-code.fd", "OVMF_CODE.fd"}
	} else if executable(bin) == "" {
		names = append(names, "edk2-x86_64-code.fd", "OVMF_CODE.fd")
	}
	roots := []string{dir}
	if path := executable(bin); path != "" {
		roots = append(roots, filepath.Join(filepath.Dir(path), "../share/qemu"))
	}
	roots = append(roots, "/opt/homebrew/share/qemu", "/usr/local/share/qemu", "/usr/share/qemu", "/usr/share/AAVMF", "/usr/share/OVMF")
	for _, root := range roots {
		if root == "" {
			continue
		}
		for _, name := range names {
			if path := file(filepath.Join(root, name)); path != "" {
				return path
			}
		}
	}
	return ""
}

// windowsDevices describes the display and disk bus clivmd passes to QEMU
// for Windows, and the guest drivers they need.
func windowsDevices() (display, bus string) {
	device := strings.TrimSpace(os.Getenv("CLIVM_QEMU_DISPLAY"))
	resolution := strings.TrimSpace(os.Getenv("CLIVM_QEMU_RESOLUTION"))
	if device == "" && resolution != "" {
		device = "virtio-gpu-pci"
	}
	switch {
	case device == "":
		display = "virtio-gpu-pci for templates from clivm template prepare, ramfb at a fixed 1024x768 for others. After installing viogpudo in another guest, set CLIVM_QEMU_DISPLAY=virtio-gpu-pci. CLIVM_QEMU_RESOLUTION=1920x1080 sets the size"
	case device == "ramfb":
		display = "ramfb: Basic Display Adapter at a fixed 1024x768, 33 pictures per second at most. After installing viogpudo in the guest, unset CLIVM_QEMU_DISPLAY or set it to virtio-gpu-pci"
	case resolution != "":
		if _, _, err := qemu.ParseResolution(resolution); err != nil {
			display = "invalid CLIVM_QEMU_RESOLUTION: " + err.Error()
		} else {
			display = device + " " + resolution + ": needs the virtio-win viogpudo driver in the guest"
		}
	default:
		display = device + ": needs a matching guest display driver (viogpudo for virtio-gpu-pci)"
	}
	switch b := strings.ToLower(strings.TrimSpace(os.Getenv("CLIVM_QEMU_DISK_BUS"))); b {
	case "", qemu.DiskBusVirtio:
		bus = "virtio-blk: needs the virtio-win viostor driver in the guest, otherwise Windows stops at INACCESSIBLE_BOOT_DEVICE. CLIVM_QEMU_DISK_BUS=nvme boots without it"
	case qemu.DiskBusNVMe:
		bus = "nvme: uses the driver built into Windows"
	default:
		bus = "unsupported CLIVM_QEMU_DISK_BUS=" + b + ": use virtio or nvme"
	}
	return display, bus
}

func templateGuide(target protocol.TargetOS) string {
	if target == protocol.TargetWindows {
		return "clivm template build --name win11 --target windows --from-iso /path/to/Win11_Arm64.iso --out ~/.clivm/templates"
	}
	return "clivm template prepare --target macos --name macos --download (installs the newest macOS this Mac supports; needs macOS 27 or later)"
}

// Prefer an installed guest to staged installation media. In particular, an
// empty Windows install disk must never become the daemon's default template.
func findTemplate(target protocol.TargetOS, cfg HostConfig) (ready, staged string) {
	configured := cfg.MacOSTemplate
	names := []string{"macos", "unixnu", "macos-base"}
	if target == protocol.TargetWindows {
		configured = cfg.WindowsTemplate
		names = []string{"windows", "win11-arm64", "win11"}
	}
	roots := []string{os.Getenv("CLIVM_TEMPLATE_DIR")}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".clivm/templates"))
	}
	if configured != "" {
		roots = []string{configured}
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		dirs := []string{root}
		for _, name := range names {
			dirs = append(dirs, filepath.Join(root, name))
		}
		// Custom names are eligible only when the manifest identifies the OS.
		entries, _ := os.ReadDir(root)
		for _, entry := range entries {
			if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
				dir := filepath.Join(root, entry.Name())
				if file(filepath.Join(dir, "manifest.json")) != "" {
					dirs = append(dirs, dir)
				}
			}
		}
		for _, dir := range dirs {
			abs, err := filepath.Abs(dir)
			if err != nil {
				continue
			}
			if file(filepath.Join(dir, "manifest.json")) != "" {
				m, err := template.ReadManifest(dir)
				if err != nil || m.Target != target {
					continue
				}
				if m.SourceKind != "" {
					staged = first(staged, abs)
					continue
				}
			}
			if target == protocol.TargetWindows {
				if file(filepath.Join(dir, "disk.qcow2"), filepath.Join(dir, "disk.img"), filepath.Join(dir, "disk.raw")) != "" {
					return abs, ""
				}
			} else {
				c := unixnu.Config{}
				c.Template.FirmwarePath = file(filepath.Join(dir, "edk2.fd"))
				if _, err := c.ResolveTemplate(dir); err == nil {
					return abs, ""
				}
				if darwin.IsVZBundle(dir) {
					return abs, ""
				}
			}
		}
	}
	return "", staged
}
