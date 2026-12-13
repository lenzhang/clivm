package qemu

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/storage"
)

// GuestProbe must reconnect to the helper and verify a changing display canary.
// windows.WindowsAdapter.Probe implements this contract.
type GuestProbe func(ctx context.Context, address string) (guestUnixMS int64, graphicsOK bool, err error)

type Config struct {
	QEMU, QEMUImg, SWTPM, Firmware       string
	CPUs, MemoryMiB                      int
	ControlPort, VNCPort                 int // TCP ports, zero selects free loopback ports
	Probe                                GuestProbe
	DisableTPM                           bool
	KernelPath, InitrdPath, KernelAppend string
	GuestPort                            int
	DisplayDevice                        string
	ExtraArgs                            []string
	Target                               protocol.TargetOS
}

type WindowsHVFProvider struct {
	cfg       Config
	mu        sync.Mutex
	instances map[string]*instance
}

type instance struct {
	mu                       sync.Mutex
	dir, endpoint, socketDir string
	vnc                      int
	vm, chip                 *process
	destroyed                bool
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
	if cfg.DisplayDevice == "" {
		cfg.DisplayDevice = "ramfb"
	}
	if cfg.Target == "" {
		cfg.Target = protocol.TargetWindows
	}
	// Resolve boot files before QEMU switches to the instance directory.
	for _, path := range []*string{&cfg.KernelPath, &cfg.InitrdPath, &cfg.Firmware} {
		if *path != "" {
			if abs, err := filepath.Abs(*path); err == nil {
				*path = abs
			}
		}
	}
	return &WindowsHVFProvider{cfg: cfg, instances: map[string]*instance{}}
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
		return nil, errors.New("missing template")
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
	i := &instance{dir: dir}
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

func (p *WindowsHVFProvider) commands(i *instance) (chip, vm []string) {
	c := p.cfg
	vm = []string{"-machine", "virt,gic-version=3", "-accel", "hvf", "-cpu", "host", "-smp", strconv.Itoa(c.CPUs), "-m", strconv.Itoa(c.MemoryMiB),
		"-display", "none", "-vnc", fmt.Sprintf("127.0.0.1:%d", i.vnc-5900), "-device", c.DisplayDevice}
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
		"-device", "virtio-blk-pci,drive=os", "-device", "qemu-xhci", "-device", "usb-kbd", "-device", "usb-tablet")
	if !c.DisableTPM {
		chip = []string{"socket", "--tpm2", "--tpmstate", "dir=" + tpm, "--ctrl", "type=unixio,path=tpm.sock", "--terminate"}
		vm = append(vm, "-chardev", "socket,id=chrtpm,path=tpm.sock", "-tpmdev", "emulator,id=tpm0,chardev=chrtpm", "-device", "tpm-tis-device,tpmdev=tpm0")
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
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		chip, vm := p.commands(i)
		var err error
		defer func() {
			if err != nil {
				i.stop()
			}
		}()
		if !p.cfg.DisableTPM {
			i.chip, err = spawn(i.dir, p.cfg.SWTPM, chip)
			if err != nil {
				return err
			}
			err = i.chip.waitReady(ctx, func() bool {
				info, e := os.Stat(filepath.Join(i.dir, "tpm.sock"))
				return e == nil && info.Mode()&os.ModeSocket != 0
			})
			if err != nil {
				return err
			}
		}
		i.vm, err = spawn(i.dir, p.cfg.QEMU, vm)
		if err != nil {
			return err
		}
		err = i.vm.waitReady(ctx, func() bool {
			return i.command(ctx, func(c *QMPClient) error { _, e := c.QueryStatus(ctx); return e }) == nil
		})
		return err
	})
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

func (p *WindowsHVFProvider) Pause(ctx context.Context, id string) error {
	return p.withInstance(id, func(i *instance) error { return i.command(ctx, func(c *QMPClient) error { return c.Stop(ctx) }) })
}

func (p *WindowsHVFProvider) Resume(ctx context.Context, id string) error {
	return p.withInstance(id, func(i *instance) error { return i.command(ctx, func(c *QMPClient) error { return c.Cont(ctx) }) })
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
	err = p.withInstance(id, func(i *instance) error {
		if p.cfg.Probe == nil {
			return errors.New("guest verification probe required")
		}
		err := i.command(ctx, func(c *QMPClient) error {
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
			return err
		}
		r.NetworkResetOK = true
		// QMP becomes available well before logon. Retry only the read-only
		// probe while the guest gets its DHCP lease and user desktop back.
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		var guest int64
		var ok bool
		for {
			guest, ok, err = p.cfg.Probe(ctx, i.endpoint)
			if err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return errors.Join(ctx.Err(), err)
			case <-i.vm.done:
				return errors.New("QEMU exited while reconnecting")
			case <-time.After(500 * time.Millisecond):
			}
		}
		r.ChannelOK = true
		r.ClockSkewMS = guest - time.Now().UnixMilli()
		if r.ClockSkewMS < -5000 || r.ClockSkewMS > 5000 {
			return errors.New("guest clock skew exceeds five seconds")
		}
		if !ok {
			return errors.New("graphics canary failed")
		}
		r.GraphicsCanaryOK = true
		return nil
	})
	if err != nil {
		r.FailureReason = err.Error()
	}
	return
}

func (p *WindowsHVFProvider) Destroy(ctx context.Context, id string) error {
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
