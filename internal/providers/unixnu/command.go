package unixnu

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"clivm/internal/providers/qemu"
)

// InstancePaths contains resolved image paths. Boot and Data are private
// writable clones or overlays. Firmware and SystemOS refer directly to the template.
type InstancePaths struct {
	TemplateBundle
	QCOW2                               bool
	WorkDir, SocketPath                 string
	ControlPort, AppBridgePort, VNCPort int // TCP ports, zero AppBridgePort disables forwarding
}

func (i InstancePaths) socket(b Backend) string {
	if i.SocketPath != "" {
		return i.SocketPath
	}
	if b.qemu() {
		return filepath.Join(i.WorkDir, "qmp.sock")
	}
	return filepath.Join(i.WorkDir, "crosvm.sock")
}

func validPort(n int) bool { return n > 0 && n <= 65535 }

// QEMU options that would open a window, take over the terminal or replace
// the loopback VNC and QMP endpoints that CLIVM manages. The Windows QEMU
// provider rejects the same options in CLIVM_QEMU_EXTRA_ARGS.
var reservedQEMUArgs = map[string]bool{
	"display": true, "vnc": true, "spice": true, "nographic": true, "curses": true,
	"qmp": true, "qmp-pretty": true, "monitor": true, "mon": true, "daemonize": true,
}

func (c Config) validate(i InstancePaths) error {
	if c.CPUs < 1 || c.CPUs > 256 || c.MemoryMiB < 1 {
		return errors.New("invalid vCPU count or memory size")
	}
	switch c.GPU {
	case "virtio-gpu", "ramfb":
	case "droidvm-gpu":
		// QEMU has no device of that name and would exit at startup.
		if c.Backend.qemu() {
			return errors.New("GPU droidvm-gpu requires a crosvm backend: QEMU supports virtio-gpu or ramfb")
		}
	default:
		return fmt.Errorf("unknown GPU %q: use virtio-gpu, ramfb or, with crosvm, droidvm-gpu", c.GPU)
	}
	if c.Resolution != "" {
		if _, _, err := qemu.ParseResolution(c.Resolution); err != nil {
			return err
		}
		if c.Backend.qemu() && c.GPU != "virtio-gpu" || !c.Backend.qemu() && c.GPU != "ramfb" {
			return fmt.Errorf("resolution %s requires virtio-gpu with QEMU or ramfb with crosvm, not %s with %s", c.Resolution, c.GPU, c.Backend)
		}
	}
	if len(c.ExtraArgs) > 0 && !c.Backend.qemu() {
		return errors.New("extra arguments require a QEMU backend")
	}
	for _, arg := range c.ExtraArgs {
		if name, ok := strings.CutPrefix(arg, "-"); ok {
			name, _, _ = strings.Cut(strings.TrimPrefix(name, "-"), "=")
			if reservedQEMUArgs[name] {
				return fmt.Errorf("extra QEMU argument %s is managed by CLIVM", arg)
			}
		}
	}
	if c.EnableKSM && c.Backend != BackendQEMUKVM {
		return errors.New("KSM requires qemu-kvm")
	}
	if c.CPUAffinity && c.Backend != BackendCrosvmGunyah {
		return errors.New("CPU affinity requires crosvm-gunyah")
	}
	if i.SocketPath == "" && i.WorkDir == "" {
		return errors.New("missing monitor socket or working directory")
	}
	seen := make(map[string]bool)
	for _, path := range []string{i.FirmwarePath, i.BootImagePath, i.SystemOSPath, i.DataStorePath, i.socket(c.Backend)} {
		if path == "" || strings.ContainsRune(path, 0) || seen[filepath.Clean(path)] {
			return fmt.Errorf("invalid or duplicate path %q", path)
		}
		seen[filepath.Clean(path)] = true
	}
	if !validPort(i.VNCPort) || i.VNCPort < 5900 {
		return errors.New("VNC requires a TCP port between 5900 and 65535")
	}
	if c.Backend.qemu() {
		if !validPort(i.ControlPort) || !validPort(c.GuestHelperPort) || i.ControlPort == i.VNCPort {
			return errors.New("invalid control port")
		}
		if i.AppBridgePort != 0 && (!validPort(i.AppBridgePort) || !validPort(c.GuestBridgePort) ||
			i.AppBridgePort == i.ControlPort || i.AppBridgePort == i.VNCPort || c.GuestBridgePort == c.GuestHelperPort) {
			return errors.New("invalid App Bridge port")
		}
	}
	return nil
}

func loopback(port int) string      { return "127.0.0.1:" + strconv.Itoa(port) }
func qemuEscape(path string) string { return strings.ReplaceAll(path, ",", ",,") }

func BuildQEMUArgs(cfg Config, inst InstancePaths) ([]string, error) {
	if !cfg.Backend.qemu() {
		return nil, fmt.Errorf("expected QEMU backend, got %q", cfg.Backend)
	}
	c := cfg.defaults()
	if err := c.validate(inst); err != nil {
		return nil, err
	}
	accel := "hvf"
	if c.Backend == BackendQEMUKVM {
		accel = "kvm"
	}
	machine := "virt,gic-version=3,highmem=on"
	mem := strconv.Itoa(c.MemoryMiB)
	if c.EnableKSM {
		machine += ",memory-backend=ram"
	}
	args := []string{"-M", machine, "-accel", accel, "-cpu", "host",
		"-smp", strconv.Itoa(c.CPUs), "-m", mem, "-bios", inst.FirmwarePath,
		"-display", "none", "-vnc", loopback(inst.VNCPort - 5900),
		"-qmp", "unix:" + qemuEscape(inst.socket(c.Backend)) + ",server=on,wait=off"}
	if c.EnableKSM {
		args = append(args, "-object", "memory-backend-memfd,id=ram,size="+mem+"M,merge=on,share=on")
	}
	gpu := c.GPU
	if gpu == "virtio-gpu" {
		gpu = "virtio-gpu-pci"
		if c.Resolution != "" {
			w, h, _ := qemu.ParseResolution(c.Resolution)
			gpu += fmt.Sprintf(",xres=%d,yres=%d", w, h)
		}
	}
	args = append(args, "-device", gpu)
	writable := "format=raw,readonly=off"
	if inst.QCOW2 || c.OverlayMode == "qcow2" {
		writable = "format=qcow2,backing.read-only=on,backing.file.locking=off"
	}
	for n, d := range []struct{ id, path, options string }{
		{"boot", inst.BootImagePath, writable},
		{"system", inst.SystemOSPath, "format=raw,readonly=on,file.locking=off"},
		{"data", inst.DataStorePath, writable},
	} {
		args = append(args, "-drive", "if=none,id="+d.id+","+d.options+",file="+qemuEscape(d.path),
			"-device", "virtio-blk-pci,drive="+d.id+",bootindex="+strconv.Itoa(n+1))
	}
	netdev := "user,id=net0,hostfwd=tcp:" + loopback(inst.ControlPort) + "-:" + strconv.Itoa(c.GuestHelperPort)
	if inst.AppBridgePort != 0 {
		netdev += ",hostfwd=tcp:" + loopback(inst.AppBridgePort) + "-:" + strconv.Itoa(c.GuestBridgePort)
	}
	args = append(args, "-netdev", netdev, "-device", "virtio-net-pci,id=nic0,netdev=net0")
	return append(args, c.ExtraArgs...), nil
}

// BuildCrosvmArgs targets DroidVM's crosvm with VNC support.
func BuildCrosvmArgs(cfg Config, inst InstancePaths) ([]string, error) {
	if cfg.Backend != BackendCrosvmGunyah && cfg.Backend != BackendCrosvmKVM {
		return nil, fmt.Errorf("expected crosvm backend, got %q", cfg.Backend)
	}
	c := cfg.defaults()
	if err := c.validate(inst); err != nil {
		return nil, err
	}
	args := []string{"run"}
	if c.Backend == BackendCrosvmGunyah {
		args = append(args, "--hypervisor", "gunyah", "--protected-vm-without-firmware",
			"--hugepages", "--prepare-lend-mthp-mode", "chunked")
		if c.CPUAffinity {
			pins := make([]string, c.CPUs)
			for n := range pins {
				pins[n] = fmt.Sprintf("%d=%d", n, n)
			}
			args = append(args, "--cpu-affinity", strings.Join(pins, ":"))
		}
	} else {
		args = append(args, "--hypervisor", "kvm")
	}
	for _, path := range []string{inst.BootImagePath, inst.SystemOSPath, inst.DataStorePath} {
		if strings.ContainsAny(path, ",\"'") {
			return nil, fmt.Errorf("invalid crosvm block path %q", path)
		}
	}
	args = append(args, "--cpus", strconv.Itoa(c.CPUs), "--mem", strconv.Itoa(c.MemoryMiB),
		"--bios", inst.FirmwarePath, "--socket", inst.socket(c.Backend),
		"--block", inst.BootImagePath, "--block", inst.SystemOSPath+",ro", "--block", inst.DataStorePath)
	if c.CrosvmNet != "" {
		args = append(args, "--net", c.CrosvmNet)
	}
	if c.GPU == "ramfb" {
		w, h := 1920, 1080
		if c.Resolution != "" {
			w, h, _ = qemu.ParseResolution(c.Resolution)
		}
		args = append(args, "--simplefb", fmt.Sprintf("width=%d,height=%d", w, h))
	} else {
		args = append(args, "--gpu", "backend=2d,displays=[[hidden=true]]")
	}
	return append(args, "--vnc-server", "host=127.0.0.1,port="+strconv.Itoa(inst.VNCPort)), nil
}
