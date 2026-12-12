package bootstrap

import (
	"os"
	"path/filepath"
	"strings"

	"clivm/internal/protocol"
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

func templateGuide(target protocol.TargetOS) string {
	if target == protocol.TargetWindows {
		return "clivm template build --name win11 --target windows --from-iso /path/to/Win11_Arm64.iso --out ~/.clivm/templates"
	}
	return "clivm template build --name macos-base --target macos --from-ipsw /path/to/UniversalMac.ipsw --out ~/.clivm/templates"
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
				if file(filepath.Join(dir, "Disk.img")) != "" && file(filepath.Join(dir, "Aux.img")) != "" && file(filepath.Join(dir, "HardwareModel.bin")) != "" && file(filepath.Join(dir, "MachineID.bin")) != "" {
					return abs, ""
				}
			}
		}
	}
	return "", staged
}
