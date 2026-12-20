package template

import (
	"context"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/storage"
)

//go:embed specs/*/*
var specs embed.FS

type BuildSpec struct {
	Name      string
	Target    protocol.TargetOS
	Arch      string
	OSVersion string
	OutputDir string
	// For direct boot pass a kernel with Initrd, "kernel+initrd", or a
	// directory containing vmlinuz-virt and initramfs-clivm.cpio.gz.
	SourceImage      string
	FromISO          string
	FromIPSW         string
	Initrd           string
	GuestHelperBin   string
	HelperVersion    string
	SSHAuthorizedKey string
	HWModel          string // base64 hardware model accepted by clivm-vz-runner
}

// BuildTemplate stages installation media and guest provisioning instructions.
// Installation and verification of guest authorization are provider operations.
func BuildTemplate(ctx context.Context, s BuildSpec) (TemplateManifest, error) {
	if s.Arch == "" {
		s.Arch = "arm64"
	}
	if s.Arch != "arm64" && s.Arch != "amd64" {
		return TemplateManifest{}, errors.New("invalid architecture")
	}
	if s.HWModel != "" && s.Target != protocol.TargetMacOS {
		return TemplateManifest{}, errors.New("hardware model requires macOS")
	}
	var kind string
	if s.FromISO != "" || s.FromIPSW != "" {
		if s.SourceImage != "" || s.FromISO != "" && s.FromIPSW != "" {
			return TemplateManifest{}, errors.New("choose one of --source, --from-iso or --from-ipsw")
		}
		switch {
		case s.FromISO != "" && s.Target == protocol.TargetWindows:
			kind, s.SourceImage = "iso", s.FromISO
		case s.FromIPSW != "" && s.Target == protocol.TargetMacOS && s.Arch == "arm64":
			kind, s.SourceImage = "ipsw", s.FromIPSW
		default:
			return TemplateManifest{}, errors.New("--from-iso requires windows and --from-ipsw requires arm64 macos")
		}
		info, err := os.Stat(s.SourceImage)
		if err != nil {
			return TemplateManifest{}, err
		}
		if !strings.EqualFold(filepath.Ext(s.SourceImage), "."+kind) || !info.Mode().IsRegular() || info.Size() == 0 {
			return TemplateManifest{}, fmt.Errorf("expected a non-empty .%s file", kind)
		}
	}
	return publish(ctx, s.OutputDir, s.Name, func(dir string) (TemplateManifest, error) {
		m := TemplateManifest{Name: s.Name, Target: s.Target, OSVersion: s.OSVersion, Arch: s.Arch, CreatedAt: time.Now().UTC()}
		prov := filepath.Join(dir, "provisioning")
		if err := os.Mkdir(prov, 0700); err != nil {
			return m, err
		}
		clone := func(src, dst string) error {
			_, err := storage.NewDriver().CloneFile(ctx, src, filepath.Join(dir, dst))
			return err
		}
		var helper, media string
		switch s.Target {
		case protocol.TargetWindows:
			m.Provider, helper, media = "qemu-hvf-win", "ClivmWinHelper.exe", "install.iso"
		case protocol.TargetMacOS:
			m.Provider, helper, media = "apple-vz", "clivm-macos-helper", "restore.ipsw"
			if s.HWModel != "" {
				if err := initAux(ctx, dir, s.HWModel); err != nil {
					return m, err
				}
			}
		case protocol.TargetAndroid:
			m.Provider, helper, media = "android-avd", "clivm-android-agent", "system.img"
		case TargetLinux, TargetUniXNU:
			m.Provider, helper = "qemu-hvf-linux", "clivm-guest-agent"
			if s.Target == TargetUniXNU {
				m.Provider = "unixnu-virt"
			}
			kernel, initrd := s.SourceImage, s.Initrd
			if initrd == "" {
				if info, err := os.Stat(kernel); err == nil && info.IsDir() {
					initrd = filepath.Join(kernel, "initramfs-clivm.cpio.gz")
					kernel = filepath.Join(kernel, "vmlinuz-virt")
				} else {
					kernel, initrd, _ = strings.Cut(s.SourceImage, "+")
				}
			}
			if kernel == "" || initrd == "" {
				return m, errors.New("kernel and initramfs required")
			}
			if err := clone(kernel, "vmlinuz-virt"); err != nil {
				return m, err
			}
			if err := clone(initrd, "initramfs-clivm.cpio.gz"); err != nil {
				return m, err
			}
			if err := baseDisk(ctx, dir); err != nil {
				return m, err
			}
		default:
			return m, fmt.Errorf("unsupported template target %q", s.Target)
		}
		if media != "" {
			if err := writeSpecs(s, prov); err != nil {
				return m, err
			}
			if s.SourceImage != "" {
				ext := strings.ToLower(filepath.Ext(s.SourceImage))
				if ext == ".raw" || ext == ".img" || ext == ".qcow2" {
					switch s.Target {
					case protocol.TargetWindows:
						media = "disk" + ext
					case protocol.TargetMacOS:
						media = "Disk.img"
					}
				}
				if err := clone(s.SourceImage, media); err != nil {
					return m, err
				}
				if kind != "" {
					m.SourceKind, m.SourcePath = kind, media
					if err := planInstall(ctx, dir, &m); err != nil {
						return m, err
					}
				}
			}
		}
		if s.GuestHelperBin != "" {
			if err := clone(s.GuestHelperBin, filepath.Join("provisioning", helper)); err != nil {
				return m, err
			}
			if s.HelperVersion == "" {
				s.HelperVersion = "unknown"
			}
			m.Helpers = map[string]string{helper: s.HelperVersion}
		}
		if key := strings.TrimSpace(s.SSHAuthorizedKey); key != "" {
			if strings.ContainsAny(key, "\r\n\x00") || (!strings.HasPrefix(key, "ssh-") && !strings.HasPrefix(key, "ecdsa-") && !strings.HasPrefix(key, "sk-")) {
				return m, errors.New("expected one SSH public key")
			}
			if err := os.WriteFile(filepath.Join(prov, "authorized_keys"), []byte(key+"\n"), 0600); err != nil {
				return m, err
			}
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return m, err
		}
		defer root.Close()
		err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			f, err := fingerprint(ctx, root, path)
			if err != nil {
				return err
			}
			m.Files = append(m.Files, f)
			if path == m.SourcePath {
				m.SourceSHA256 = f.SHA256
			}
			return nil
		})
		return m, err
	})
}

func planInstall(ctx context.Context, dir string, m *TemplateManifest) error {
	m.InstallDisk = &DiskPlan{SizeBytes: 64 << 30, Sparse: true}
	if m.SourceKind == "ipsw" {
		m.InstallDisk.Path, m.InstallDisk.Format, m.InstallDisk.AuxiliaryPath = "Disk.img", "raw", "Aux.img"
		m.FirstBoot = "Restore macOS from restore.ipsw with Apple VZ to a sparse 64 GiB Disk.img using a compatible hardware model, fresh Aux.img and machine ID. Apply the provisioning profiles and launchd helper in the guest, then verify TCC permissions."
		return nil
	}
	m.InstallDisk.Path, m.InstallDisk.Format = "disk.qcow2", "qcow2"
	m.FirstBoot = "Boot install.iso with UEFI and TPM, a writable copy of disk.qcow2 and provisioning/autounattend.xml at the root of removable media. Select the edition and disk. Stage the helper per provisioning/provision.json before first logon, then detach the ISO. To prepare an already installed image, run provisioning/setup.ps1 in an elevated PowerShell in the guest."
	bin, err := exec.LookPath("qemu-img")
	if errors.Is(err, exec.ErrNotFound) {
		m.FirstBoot = "Create the disk with qemu-img create -f qcow2 disk.qcow2 64G. " + m.FirstBoot
		return nil
	}
	if err != nil {
		return err
	}
	return createQCOW(ctx, bin, dir, "64G")
}

func baseDisk(ctx context.Context, dir string) error {
	bin, err := exec.LookPath("qemu-img")
	if errors.Is(err, exec.ErrNotFound) {
		path := filepath.Join(dir, "disk.raw")
		if err = os.WriteFile(path, nil, 0600); err != nil {
			return err
		}
		return os.Truncate(path, 64<<20)
	}
	if err != nil {
		return err
	}
	return createQCOW(ctx, bin, dir, "64M")
}

func createQCOW(ctx context.Context, bin, dir, size string) error {
	path := filepath.Join(dir, "disk.qcow2")
	out, err := exec.CommandContext(ctx, bin, "create", "-f", "qcow2", path, size).CombinedOutput()
	if err != nil {
		return fmt.Errorf("qemu-img create: %w: %s", err, out)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("qemu-img did not produce a non-empty disk.qcow2")
	}
	return nil
}

func initAux(ctx context.Context, dir, model string) error {
	data, err := base64.StdEncoding.DecodeString(model)
	if err != nil || len(data) == 0 {
		return errors.New("invalid base64 hardware model")
	}
	if err = os.WriteFile(filepath.Join(dir, "HardwareModel.bin"), data, 0600); err != nil {
		return err
	}
	aux, id := filepath.Join(dir, "Aux.img"), filepath.Join(dir, "MachineID.bin")
	if err = exec.CommandContext(ctx, "clivm-vz-runner", "init-aux", "--hw-model", model, "--aux", aux, "--machine-id", id).Run(); err != nil {
		return fmt.Errorf("init-aux: %w", err)
	}
	for _, file := range []string{aux, id} {
		if info, e := os.Lstat(file); e != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return errors.New("missing VZ auxiliary storage or identity")
		}
	}
	return nil
}

func writeSpecs(s BuildSpec, dir string) error {
	folder := "specs/" + string(s.Target)
	entries, err := specs.ReadDir(folder)
	if err != nil {
		return err
	}
	for _, d := range entries {
		data, err := specs.ReadFile(folder + "/" + d.Name())
		if err != nil {
			return err
		}
		mode := fs.FileMode(0600)
		if strings.HasSuffix(d.Name(), ".sh") {
			mode = 0700
		}
		if s.Arch == "amd64" {
			switch d.Name() {
			case "autounattend.xml":
				data = []byte(strings.ReplaceAll(string(data), `processorArchitecture="arm64"`, `processorArchitecture="amd64"`))
			case "config.ini":
				data = []byte(strings.NewReplacer("arm64-v8a", "x86_64", "arm64", "x86_64").Replace(string(data)))
			}
		}
		if err = os.WriteFile(filepath.Join(dir, d.Name()), data, mode); err != nil {
			return err
		}
	}
	return nil
}

// GuestFile returns a provisioning file that CLIVM embeds for target, such
// as setup.ps1 for Windows.
func GuestFile(target protocol.TargetOS, name string) ([]byte, error) {
	return specs.ReadFile("specs/" + string(target) + "/" + name)
}
