package qemu

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/storage"
)

// GuestProbe must reconnect to the helper and verify a changing display canary.
// windows.WindowsAdapter.Probe implements this contract.
type GuestProbe func(ctx context.Context, address string) (guestUnixMS int64, graphicsOK bool, err error)

// GuestReach returns nil once anything answers at address. It is a smaller
// request than GuestProbe and may run several times at once.
// windows.ReachGuest implements it.
type GuestReach func(ctx context.Context, address string) error

// ClockSync sets the guest clock to the host's and returns the offset the
// guest applied. windows.SyncGuestClock implements it.
type ClockSync func(ctx context.Context, address string) (offsetMS int64, err error)

// syncClockMS is the clock skew above which the barrier corrects the guest
// clock. Windows reads the hardware clock in whole seconds at boot and runs
// up to a second behind.
const syncClockMS = 100

type Config struct {
	QEMU, QEMUImg, SWTPM, Firmware string
	CPUs, MemoryMiB                int
	ControlPort, VNCPort           int // TCP ports, zero selects free loopback ports
	Probe                          GuestProbe
	// Reach, if set, finds the moment the guest answers sooner than Probe.
	Reach GuestReach
	// SyncClock, if set, corrects a guest clock that the probe finds more
	// than 100 ms off. Helpers without it keep the skew they report.
	SyncClock                            ClockSync
	DisableTPM                           bool
	KernelPath, InitrdPath, KernelAppend string
	GuestPort                            int
	// DisplayDevice is the QEMU display device. The default is virtio-gpu-pci
	// for templates from clivm template prepare, which have its driver, and
	// ramfb for others. Windows drives ramfb with the Basic Display Adapter
	// at a fixed 1024x768, and QEMU looks at it 33 times per second at most.
	// virtio-gpu-pci needs the virtio-win viogpudo driver in the guest.
	DisplayDevice string
	// Resolution, as WIDTHxHEIGHT, sets the virtio-gpu preferred mode.
	Resolution string
	// DiskBus is DiskBusVirtio (the default, needs viostor) or DiskBusNVMe.
	DiskBus   string
	ExtraArgs []string
	Target    protocol.TargetOS
	// DiagnosticsDir keeps the screendump of a guest that fails the restore
	// barrier. It defaults to "diagnostics" beside the instance directories.
	DiagnosticsDir string
	// BootTimeout is how long the barrier waits for the guest helper to
	// answer, 3 minutes by default. A busy host needs longer.
	BootTimeout time.Duration
}

type WindowsHVFProvider struct {
	cfg       Config
	mu        sync.Mutex
	instances map[string]*instance
	// How long the barrier retries a helper that answers with graphics_ok
	// false, e.g. while the desktop is still being composed after logon.
	graphicsWait time.Duration
	// How long the barrier waits for the helper to answer at all.
	barrierWait time.Duration
	// How long a guest that continues from saved memory has to answer
	// before it boots instead.
	continuedWait time.Duration
}

type instance struct {
	mu                       sync.Mutex
	dir, endpoint, socketDir string
	template                 string
	base, format             string // of the disk below the instance's overlay
	vnc                      int
	vm, chip                 *process
	destroyed                bool
	// memory is the snapshot whose memory state the first start continues.
	// continued tells that it did, until the barrier has passed.
	memory    string
	continued bool
}

var _ providers.RuntimeProvider = (*WindowsHVFProvider)(nil)

func NewWindowsHVFProvider(cfg Config) *WindowsHVFProvider {
	if cfg.QEMU == "" {
		cfg.QEMU = "qemu-system-aarch64"
	}
	if cfg.QEMUImg == "" {
		cfg.QEMUImg = "qemu-img"
	}
	if cfg.SWTPM == "" {
		cfg.SWTPM = "swtpm"
	}
	if cfg.CPUs == 0 {
		cfg.CPUs = 4
	}
	if cfg.MemoryMiB == 0 {
		cfg.MemoryMiB = 8192
	}
	if cfg.GuestPort == 0 {
		cfg.GuestPort = 7733
	}
	if cfg.DiskBus == "" {
		cfg.DiskBus = DiskBusVirtio
	}
	if cfg.Target == "" {
		cfg.Target = protocol.TargetWindows
	}
	if cfg.BootTimeout == 0 {
		cfg.BootTimeout = 3 * time.Minute
	}
	// Resolve boot files before QEMU switches to the instance directory.
	for _, path := range []*string{&cfg.KernelPath, &cfg.InitrdPath, &cfg.Firmware} {
		if *path != "" {
			if abs, err := filepath.Abs(*path); err == nil {
				*path = abs
			}
		}
	}
	return &WindowsHVFProvider{cfg: cfg, instances: map[string]*instance{}, graphicsWait: 15 * time.Second, barrierWait: cfg.BootTimeout, continuedWait: 30 * time.Second}
}

func (p *WindowsHVFProvider) Name() string {
	if p.cfg.Target == protocol.TargetWindows {
		return "qemu-hvf-win"
	}
	return "qemu-hvf-" + string(p.cfg.Target)
}

func (p *WindowsHVFProvider) SupportedTargets() []protocol.TargetOS {
	return []protocol.TargetOS{p.cfg.Target}
}

func (*WindowsHVFProvider) ExecutionKind() protocol.ExecutionKind { return protocol.ExecNativeVM }
func (p *WindowsHVFProvider) LifecycleCapabilities() protocol.LifecycleCapabilities {
	return protocol.LifecycleCapabilities{
		ColdBoot:             protocol.CapConditional,
		DiskClone:            protocol.CapAvailable,
		PauseResume:          protocol.CapAvailable,
		SaveRestore:          protocol.CapConditional,
		ConcurrentMemoryFork: protocol.CapUnsupported,
	}
}

func (p *WindowsHVFProvider) image(ctx context.Context, args ...string) error {
	b, err := exec.CommandContext(ctx, p.cfg.QEMUImg, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("qemu-img: %w: %s", err, b)
	}
	return nil
}

func allocate(port int) (int, error) {
	if port != 0 {
		return port, nil
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func (p *WindowsHVFProvider) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	if s.Recipe.Target != p.cfg.Target || s.InstanceID == "" {
		return nil, errors.New("matching QEMU target and instance ID required")
	}
	if p.cfg.KernelPath == "" && (p.cfg.Firmware == "" || p.cfg.InitrdPath != "" || p.cfg.KernelAppend != "") {
		return nil, errors.New("provide UEFI firmware or a kernel for direct boot")
	}
	if p.cfg.GuestPort < 1 || p.cfg.GuestPort > 65535 || p.cfg.CPUs < 1 || p.cfg.MemoryMiB < 1 {
		return nil, errors.New("invalid QEMU port, CPU or memory configuration")
	}
	if err := p.cfg.validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.WorkDir == "" {
		s.WorkDir = storage.ResolveTierConfig().EphemeralRoot
	}
	work, err := filepath.Abs(s.WorkDir)
	if err != nil {
		return nil, err
	}
	src := s.TemplateDir
	if s.CheckpointPath != "" {
		src = s.CheckpointPath
		if _, err := os.Stat(filepath.Join(src, manifest)); err == nil {
			if err = VerifyCheckpoint(src); err != nil {
				return nil, err
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	if src == "" {
		return nil, errors.New("no QEMU template: set CLIVM_QEMU_TEMPLATE_DIR or windows_template_dir in the host config (clivm setup --target windows), and restart clivmd")
	}
	src, err = filepath.Abs(src)
	if err != nil {
		return nil, err
	}
	base := filepath.Join(src, disk)
	if s.CheckpointPath == "" {
		for _, name := range []string{disk, "disk.raw", "disk.img"} {
			base = filepath.Join(src, name)
			if _, err := os.Stat(base); !errors.Is(err, os.ErrNotExist) {
				break
			}
		}
	}
	format, err := storage.DetectDiskFormat(ctx, p.cfg.QEMUImg, base)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(work, 0700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(work, "qemu-")
	if err != nil {
		return nil, err
	}
	i := &instance{dir: dir, template: src, memory: s.CheckpointPath}
	if s.Cold {
		i.memory = ""
	}
	keep := false
	defer func() {
		if !keep {
			i.cleanup()
		}
	}()
	// Darwin's sockaddr_un.sun_path has 104 bytes. Both the server and
	// our QMP client must be able to use the full socket address.
	if len(i.socket()) >= 104 {
		i.socketDir, err = os.MkdirTemp("", "qm-")
		if err != nil {
			return nil, err
		}
		if len(i.socket()) >= 104 {
			return nil, errors.New("temporary directory too long for QMP")
		}
	}
	if s.CheckpointPath != "" && format == "qcow2" {
		var template string
		if s.TemplateDir != "" {
			for _, name := range []string{disk, "disk.raw", "disk.img"} {
				path := filepath.Join(s.TemplateDir, name)
				if _, err := os.Stat(path); err == nil {
					template = path
					break
				}
			}
		}
		base, err = storage.SnapshotBase(ctx, p.cfg.QEMUImg, base, template, dir)
		if err != nil {
			return nil, err
		}
	}
	if err = p.copyPlatform(src, dir); err != nil {
		return nil, err
	}
	i.base, i.format = base, format
	if _, err = storage.CreateQCOW2Overlay(ctx, p.cfg.QEMUImg, base, format, filepath.Join(dir, disk)); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.instances[s.InstanceID] != nil {
		return nil, errors.New("duplicate instance")
	}
	control, err := allocate(p.cfg.ControlPort)
	if err != nil {
		return nil, err
	}
	vnc, err := allocate(p.cfg.VNCPort)
	if err != nil {
		return nil, err
	}
	if vnc < 5900 || vnc > 65535 || control < 1 || control > 65535 || control == vnc {
		return nil, errors.New("invalid or conflicting ports")
	}
	endpoint := "127.0.0.1:" + strconv.Itoa(control)
	for _, other := range p.instances {
		if other.vnc == vnc || other.endpoint == endpoint || other.vnc == control || other.endpoint == "127.0.0.1:"+strconv.Itoa(vnc) {
			return nil, errors.New("instance port conflict")
		}
	}
	i.endpoint, i.vnc = endpoint, vnc
	p.instances[s.InstanceID] = i
	keep = true
	return &providers.InstanceHandle{
		InstanceID:      s.InstanceID,
		ProviderName:    p.Name(),
		Target:          s.Recipe.Target,
		Execution:       p.ExecutionKind(),
		ControlEndpoint: endpoint,
		WorkDir:         dir,
		Metadata:        map[string]string{"qmp": i.socket(), "vnc_port": strconv.Itoa(vnc), "app_id": s.Recipe.AppID, "backing_format": format},
	}, nil
}

func (i *instance) socket() string {
	if i.socketDir != "" {
		return filepath.Join(i.socketDir, "qmp.sock")
	}
	return filepath.Join(i.dir, "qmp.sock")
}

func (i *instance) cleanup() error {
	err := os.RemoveAll(i.dir)
	if i.socketDir != "" {
		err = errors.Join(err, os.RemoveAll(i.socketDir))
	}
	return err
}

func escapeOption(path string) string { return strings.ReplaceAll(path, ",", ",,") }

// usbAwake takes away the Microsoft descriptor with which QEMU's input devices
// ask Windows to suspend them after a few idle seconds. While Windows wakes
// the tablet, QEMU merges the press with the movement that follows it. The
// first drag after a pause then began about 60 ms along its way, beside the
// title bar that the person had pressed.
const usbAwake = "msos-desc=off"

func (p *WindowsHVFProvider) commands(i *instance, display string) (chip, vm []string) {
	c := p.cfg
	vm = []string{"-machine", "virt,gic-version=3", "-accel", "hvf", "-cpu", "host", "-smp", strconv.Itoa(c.CPUs), "-m", strconv.Itoa(c.MemoryMiB),
		"-display", display, "-vnc", vncOption(i.vnc), "-device", c.displayDevice(i.dir)}
	if c.KernelPath != "" {
		vm = append(vm, "-kernel", c.KernelPath)
		if c.InitrdPath != "" {
			vm = append(vm, "-initrd", c.InitrdPath)
		}
		if c.KernelAppend != "" {
			vm = append(vm, "-append", c.KernelAppend)
		}
	} else {
		vm = append(vm,
			"-drive", "if=pflash,unit=0,format=raw,readonly=on,file.locking=off,file="+escapeOption(c.Firmware),
			"-drive", "if=pflash,unit=1,format=raw,file="+nvram)
	}
	vm = append(vm, "-drive", "if=none,id=os,format=qcow2,backing.read-only=on,backing.file.locking=off,file="+disk,
		"-device", c.diskDevice(), "-device", "qemu-xhci", "-device", "usb-kbd,"+usbAwake, "-device", "usb-tablet,"+usbAwake)
	if !c.DisableTPM {
		// The Physical Presence Interface maps a sub-page RAM region at an x86
		// address. HVF rejects it with HV_BAD_ARGUMENT and QEMU aborts. AArch64
		// virt firmware and Windows use the TPM without it.
		chip = []string{"socket", "--tpm2", "--tpmstate", "dir=" + tpm, "--ctrl", "type=unixio,path=tpm.sock", "--terminate"}
		vm = append(vm, "-chardev", "socket,id=chrtpm,path=tpm.sock", "-tpmdev", "emulator,id=tpm0,chardev=chrtpm", "-device", "tpm-tis-device,tpmdev=tpm0,ppi=off")
	}
	vm = append(vm, "-netdev", "user,id=net0,hostfwd=tcp:"+i.endpoint+"-:"+strconv.Itoa(c.GuestPort), "-device", "virtio-net-pci,id=nic0,netdev=net0",
		"-qmp", "unix:"+escapeOption(i.socket())+",server=on,wait=off")
	return chip, append(vm, c.ExtraArgs...)
}

type process struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func spawn(dir, bin string, args []string) (*process, error) {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	log, err := os.OpenFile(filepath.Join(dir, "runtime.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	cmd.Stderr = log
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	proc := &process{cmd: cmd, done: make(chan struct{})}
	go func() { proc.err = cmd.Wait(); close(proc.done) }()
	return proc, nil
}

func (proc *process) stop() {
	if proc == nil {
		return
	}
	_ = proc.cmd.Process.Signal(os.Interrupt)
	select {
	case <-proc.done:
	case <-time.After(3 * time.Second):
		_ = proc.cmd.Process.Kill()
		<-proc.done
	}
}

func (i *instance) stop() {
	i.vm.stop()
	i.chip.stop()
	i.vm = nil
	i.chip = nil
	os.Remove(i.socket())
	os.Remove(filepath.Join(i.dir, "tpm.sock"))
}

func (proc *process) waitReady(ctx context.Context, ready func() bool) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-proc.done:
			return fmt.Errorf("%s exited during startup: %v", proc.cmd.Path, proc.err)
		case <-time.After(50 * time.Millisecond):
			if ready() {
				return nil
			}
		}
	}
}

func (p *WindowsHVFProvider) withInstance(id string, fn func(*instance) error) error {
	p.mu.Lock()
	i := p.instances[id]
	p.mu.Unlock()
	if i == nil {
		return errors.New("unknown QEMU instance")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.destroyed {
		return errors.New("destroyed instance")
	}
	return fn(i)
}

func (p *WindowsHVFProvider) Start(ctx context.Context, id string) error {
	return p.withInstance(id, func(i *instance) error {
		if i.vm != nil {
			return errors.New("instance already started")
		}
		display := DisplayOption(ctx, p.cfg.QEMU)
		saved := i.memory
		i.memory, i.continued = "", false // later starts boot from the instance's own disk
		if key, err := p.memoryKey(ctx, i, display); err == nil && HasMemory(saved, key) {
			err := p.launch(ctx, i, display, saved)
			if err == nil {
				i.continued = true
				return nil
			}
			if ctx.Err() != nil {
				return err
			}
			log.Printf("Booting a snapshot, as its saved memory did not load: %v", err)
			return p.bootAgain(ctx, i, display)
		}
		return p.launch(ctx, i, display, "")
	})
}

// bootAgain boots a guest that could not continue from its saved memory. It
// starts from the snapshot's disk, as what the guest wrote since then belongs
// to the memory state.
func (p *WindowsHVFProvider) bootAgain(ctx context.Context, i *instance, display string) error {
	i.stop()
	i.continued = false
	for _, name := range []string{disk, nvram, tpm, PreparedFile} {
		if err := os.RemoveAll(filepath.Join(i.dir, name)); err != nil {
			return err
		}
	}
	if err := p.copyPlatform(i.template, i.dir); err != nil {
		return err
	}
	if _, err := storage.CreateQCOW2Overlay(ctx, p.cfg.QEMUImg, i.base, i.format, filepath.Join(i.dir, disk)); err != nil {
		return err
	}
	return p.launch(ctx, i, display, "")
}

// memoryKey identifies this machine for a saved memory state.
func (p *WindowsHVFProvider) memoryKey(ctx context.Context, i *instance, display string) (string, error) {
	_, vm := p.commands(i, display)
	files := []string{p.cfg.Firmware}
	if p.cfg.KernelPath != "" {
		files = []string{p.cfg.KernelPath}
		if p.cfg.InitrdPath != "" {
			files = append(files, p.cfg.InitrdPath)
		}
	}
	return MemoryKey(ctx, p.cfg.QEMU, vm, []string{i.socket(), i.dir, i.endpoint, vncOption(i.vnc)}, files)
}

func vncOption(port int) string { return fmt.Sprintf("127.0.0.1:%d", port-5900) }

// launch starts swtpm and QEMU. The guest continues from the memory state of
// the snapshot in saved, or boots if saved is empty.
func (p *WindowsHVFProvider) launch(ctx context.Context, i *instance, display, saved string) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	chip, vm := p.commands(i, display)
	defer func() {
		if err != nil {
			i.stop()
		}
	}()
	if !p.cfg.DisableTPM {
		i.chip, err = spawn(i.dir, p.cfg.SWTPM, chip)
		if err == nil {
			err = i.chip.waitReady(ctx, func() bool {
				info, e := os.Stat(filepath.Join(i.dir, "tpm.sock"))
				return e == nil && info.Mode()&os.ModeSocket != 0
			})
		}
		if err != nil {
			return p.startupError(i, fmt.Errorf("start swtpm: %w", err))
		}
	}
	if saved != "" {
		vm = append(vm, IncomingArgs...)
	}
	i.vm, err = spawn(i.dir, p.cfg.QEMU, vm)
	if err == nil {
		err = i.vm.waitReady(ctx, func() bool {
			return i.command(ctx, func(c *QMPClient) error { _, e := c.QueryStatus(ctx); return e }) == nil
		})
	}
	if err == nil && saved != "" {
		err = i.command(ctx, func(c *QMPClient) error { return c.LoadMemory(ctx, saved) })
	}
	if err != nil {
		return p.startupError(i, fmt.Errorf("start QEMU: %w", err))
	}
	return nil
}

func (i *instance) command(ctx context.Context, fn func(*QMPClient) error) error {
	if i.vm == nil {
		return errors.New("instance not started")
	}
	c, err := DialQMP(ctx, i.socket())
	if err != nil {
		return err
	}
	defer c.Close()
	return fn(c)
}

func (p *WindowsHVFProvider) SaveWarmSnapshot(ctx context.Context, id, name string) error {
	return p.withInstance(id, func(i *instance) error {
		return i.command(ctx, func(c *QMPClient) error { return c.SaveVM(ctx, name) })
	})
}

func (p *WindowsHVFProvider) CaptureFrame(ctx context.Context, id string) (data []byte, width, height int, err error) {
	err = p.withInstance(id, func(i *instance) error {
		return i.command(ctx, func(c *QMPClient) error {
			data, width, height, err = c.ScreendumpPNG(ctx, i.dir)
			return err
		})
	})
	return
}

// OpenLive connects to the running guest's display and pointer.
func (p *WindowsHVFProvider) OpenLive(ctx context.Context, id string) (adapters.LiveSession, error) {
	var port int
	if err := p.withInstance(id, func(i *instance) error { port = i.vnc; return nil }); err != nil {
		return nil, err
	}
	handOver := func(ctx context.Context, f *os.File) error {
		return p.withInstance(id, func(i *instance) error {
			return i.command(ctx, func(c *QMPClient) error { return c.AddDisplayClient(ctx, f) })
		})
	}
	return OpenLiveDisplay(ctx, handOver, "tcp4", "127.0.0.1:"+strconv.Itoa(port))
}

func (p *WindowsHVFProvider) Pause(ctx context.Context, id string) error {
	return p.withInstance(id, func(i *instance) error { return i.command(ctx, func(c *QMPClient) error { return c.Stop(ctx) }) })
}

func (p *WindowsHVFProvider) Resume(ctx context.Context, id string) error {
	return p.withInstance(id, func(i *instance) error { return i.command(ctx, func(c *QMPClient) error { return c.Cont(ctx) }) })
}

// ResetScopes reports that only the whole machine resets. The daemon
// restarts the app through the guest helper for a process reset.
func (*WindowsHVFProvider) ResetScopes() []protocol.ResetScope {
	return []protocol.ResetScope{protocol.ResetDevice}
}

func (p *WindowsHVFProvider) Reset(ctx context.Context, id string, scope protocol.ResetScope) error {
	if scope != protocol.ResetDevice {
		return errors.ErrUnsupported
	}
	return p.withInstance(id, func(i *instance) error { return i.command(ctx, func(c *QMPClient) error { return c.SystemReset(ctx) }) })
}

func (*WindowsHVFProvider) FocusNativeWindow(context.Context, string) error {
	return errors.ErrUnsupported
}

func (p *WindowsHVFProvider) VerifyRestoreBarrier(ctx context.Context, id string) (r providers.BarrierReport, err error) {
	err = p.withInstance(id, func(i *instance) (err error) {
		if p.cfg.Probe == nil {
			return errors.New("guest verification probe required")
		}
		wait := p.barrierWait
		if i.continued {
			wait = min(wait, p.continuedWait)
		}
		r, err = p.verify(ctx, i, wait)
		if err == nil {
			// From now on the session's own work is on the disk, and a later
			// reset boots the guest like any other.
			i.continued = false
			return nil
		}
		if !i.continued || ctx.Err() != nil {
			return err
		}
		// For example a helper from before memory snapshots, which refuses
		// to set the clock forward by more than a few seconds.
		log.Printf("Booting a snapshot, as the guest did not continue from its saved memory: %v", err)
		if err = p.bootAgain(ctx, i, DisplayOption(ctx, p.cfg.QEMU)); err != nil {
			return err
		}
		r, err = p.verify(ctx, i, p.barrierWait)
		return err
	})
	if err != nil {
		r.FailureReason = err.Error()
	}
	return
}

// verify waits up to wait for the guest's helper and checks what it reports.
func (p *WindowsHVFProvider) verify(ctx context.Context, i *instance, wait time.Duration) (r providers.BarrierReport, err error) {
	err = i.command(ctx, func(c *QMPClient) error {
		status, err := c.QueryStatus(ctx)
		if err != nil {
			return err
		}
		if !status.Running {
			return fmt.Errorf("guest is %s", status.Status)
		}
		link := func(ctx context.Context, up bool) error {
			return c.Execute(ctx, "set_link", map[string]any{"name": "nic0", "up": up}, nil)
		}
		if err = link(ctx, false); err != nil {
			return err
		}
		restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return link(restore, true)
	})
	if err != nil {
		return r, err
	}
	r.NetworkResetOK = true
	// QMP becomes available well before logon. Retry only the read-only
	// probe while the guest gets its DHCP lease and user desktop back.
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var guest int64
	var state probeState
	var graphicsUntil time.Time
	if p.cfg.Reach != nil {
		p.reach(ctx, i, &state)
	}
probe:
	for {
		state.attempts++
		unixMS, ok, err := p.cfg.Probe(ctx, i.endpoint)
		if err == nil {
			state.replies++
			guest, state.graphics = unixMS, ok
			if graphicsUntil.IsZero() {
				graphicsUntil = time.Now().Add(p.graphicsWait)
			}
			if ok || !time.Now().Before(graphicsUntil) {
				break
			}
		} else if ctx.Err() == nil || state.lastErr == nil {
			state.lastErr = err
		}
		select {
		case <-ctx.Done():
			if state.replies > 0 {
				break probe
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return r, p.barrierFailure(i, ctx.Err(), state, time.Since(start))
			}
			return r, errors.Join(ctx.Err(), err)
		case <-i.vm.done:
			return r, p.startupError(i, errors.New("QEMU exited while reconnecting"))
		case <-time.After(500 * time.Millisecond):
		}
	}
	r.ChannelOK = true
	r.ClockSkewMS = guest - time.Now().UnixMilli()
	tooFar := func() bool { return r.ClockSkewMS < -5000 || r.ClockSkewMS > 5000 }
	// The clock of a guest that continues from saved memory stood still
	// since then, which says nothing about its settings.
	if tooFar() && !i.continued {
		return r, clockSkewError(r.ClockSkewMS)
	}
	if p.cfg.SyncClock != nil && (r.ClockSkewMS < -syncClockMS || r.ClockSkewMS > syncClockMS) {
		if _, err := p.cfg.SyncClock(ctx, i.endpoint); err == nil {
			if guest, ok, err := p.cfg.Probe(ctx, i.endpoint); err == nil {
				r.ClockSkewMS = guest - time.Now().UnixMilli()
				state.graphics = state.graphics || ok
			}
		}
	}
	if tooFar() {
		return r, clockSkewError(r.ClockSkewMS)
	}
	if !state.graphics {
		return r, p.barrierFailure(i, errors.New("graphics canary failed"), state, time.Since(start))
	}
	r.GraphicsCanaryOK, r.Continued = true, i.continued
	return r, nil
}

const (
	reachEvery = 250 * time.Millisecond
	reachFor   = 10 * time.Second
)

// reach returns when the guest answers, or QEMU or ctx ends. QEMU's user
// network takes a connection at once and passes it on to the guest. A guest
// whose network is not up yet misses that, and QEMU repeats it only 6 seconds
// later. So a new attempt starts every reachEvery and the first answer wins.
func (p *WindowsHVFProvider) reach(ctx context.Context, i *instance, state *probeState) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error)
	tick := time.NewTicker(reachEvery)
	defer tick.Stop()
	for {
		state.attempts++
		go func() {
			ctx, cancel := context.WithTimeout(ctx, reachFor)
			defer cancel()
			err := p.cfg.Reach(ctx, i.endpoint)
			select {
			case results <- err:
			case <-ctx.Done():
			}
		}()
		for next := false; !next; {
			select {
			case err := <-results:
				if err == nil {
					return
				}
				state.lastErr = err
			case <-tick.C:
				next = true
			case <-i.vm.done:
				return
			case <-ctx.Done():
				return
			}
		}
	}
}

func (p *WindowsHVFProvider) Destroy(ctx context.Context, id string) error {
	p.mu.Lock()
	_, known := p.instances[id]
	p.mu.Unlock()
	if !known {
		// Create failed, or the instance is already gone.
		return nil
	}
	return p.withInstance(id, func(i *instance) error {
		i.stop()
		if err := i.cleanup(); err != nil {
			return err
		}
		i.destroyed = true
		p.mu.Lock()
		delete(p.instances, id)
		p.mu.Unlock()
		return nil
	})
}
