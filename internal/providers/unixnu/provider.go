package unixnu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/providers/qemu"
	"clivm/internal/storage"
)

var _ providers.RuntimeProvider = (*Provider)(nil)

type Provider struct {
	cfg       Config
	mu        sync.Mutex
	instances map[string]*instance
	// How long the restore barrier waits for the guest helper.
	barrierWait time.Duration
}

type instance struct {
	mu                sync.Mutex
	paths             InstancePaths
	socketDir         string // owned separately only for long work paths
	dataSource        string
	target            protocol.TargetOS
	args              []string
	vm                Process
	paused, destroyed bool
}

func NewProvider(cfg Config) *Provider {
	if cfg.Backend == "" {
		cfg.Backend = DefaultBackend()
	}
	if cfg.Binary == "" {
		cfg.Binary = "crosvm"
		if cfg.Backend.qemu() {
			cfg.Binary = "qemu-system-aarch64"
		}
	}
	if cfg.Storage == nil {
		cfg.Storage = defaultStorage()
	}
	if cfg.Starter == nil {
		cfg.Starter = execStarter{}
	}
	return &Provider{cfg: cfg.defaults(), instances: make(map[string]*instance), barrierWait: 90 * time.Second}
}

func (*Provider) Name() string { return "unixnu-virt" }
func (*Provider) SupportedTargets() []protocol.TargetOS {
	return []protocol.TargetOS{protocol.TargetMacOS, protocol.TargetIOS}
}
func (*Provider) ExecutionKind() protocol.ExecutionKind { return protocol.ExecNativeVM }
func (*Provider) LifecycleCapabilities() protocol.LifecycleCapabilities {
	return protocol.LifecycleCapabilities{
		ColdBoot:             protocol.CapConditional,
		DiskClone:            protocol.CapAvailable,
		PauseResume:          protocol.CapAvailable,
		SaveRestore:          protocol.CapConditional,
		ConcurrentMemoryFork: protocol.CapUnsupported,
	}
}
func (*Provider) FocusNativeWindow(context.Context, string) error { return errors.ErrUnsupported }

// The daemon can construct a separate provider for each session. Keep logical
// port reservations until Destroy, even between process restarts.
var ports = struct {
	sync.Mutex
	used map[int]bool
}{used: make(map[int]bool)}

func reservePort() (int, error) {
	for range 64 {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		n := l.Addr().(*net.TCPAddr).Port
		ports.Lock()
		free := n >= 5900 && !ports.used[n]
		if free {
			ports.used[n] = true
		}
		ports.Unlock()
		l.Close()
		if free {
			return n, nil
		}
	}
	return 0, errors.New("cannot allocate distinct loopback ports")
}

func (i *instance) cleanup() error {
	s := i.paths
	if err := os.RemoveAll(s.WorkDir); err != nil {
		return err
	}
	if i.socketDir != "" {
		if err := os.RemoveAll(i.socketDir); err != nil {
			return err
		}
	}
	ports.Lock()
	defer ports.Unlock()
	delete(ports.used, s.ControlPort)
	delete(ports.used, s.AppBridgePort)
	delete(ports.used, s.VNCPort)
	return nil
}

func (p *Provider) cloneWritable(ctx context.Context, source, dest string, overlay bool) (storage.Method, error) {
	if overlay {
		report, err := storage.CreateQCOW2Overlay(ctx, p.cfg.QEMUImg, source, "", dest)
		return report.Method, err
	}
	report, err := p.cfg.Storage.CloneFile(ctx, source, dest)
	if err != nil {
		return "", err
	}
	if report.Method == storage.MethodQCOW2 {
		return "", errors.New("raw disks require file clones, not qcow2 overlays")
	}
	return report.Method, os.Chmod(dest, 0600)
}

func (p *Provider) Create(ctx context.Context, s providers.InstanceSpec) (handle *providers.InstanceHandle, err error) {
	if s.InstanceID == "" || (s.Recipe.Target != protocol.TargetMacOS && s.Recipe.Target != protocol.TargetIOS) {
		return nil, errors.New("expected instance ID and macOS or iOS target")
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, err := p.cfg.ResolveTemplate(s.TemplateDir)
	if err != nil {
		return nil, err
	}
	if s.WorkDir == "" {
		s.WorkDir = storage.ResolveTierConfig().EphemeralRoot
	}
	parent, err := filepath.Abs(s.WorkDir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(parent, 0700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, "unixnu-")
	if err != nil {
		return nil, err
	}
	i := &instance{target: s.Recipe.Target, dataSource: b.DataStorePath}
	x := &i.paths
	x.WorkDir = dir
	defer func() {
		if err != nil {
			err = errors.Join(err, i.cleanup())
		}
	}()
	x.FirmwarePath, x.SystemOSPath = b.FirmwarePath, b.SystemOSPath
	x.QCOW2, err = p.cfg.useQCOW2(b.DataStorePath, dir)
	if err != nil {
		return nil, err
	}
	if s.CheckpointPath != "" {
		_, err = os.Stat(filepath.Join(s.CheckpointPath, "boot.qcow2"))
		qcow := err == nil
		if qcow && !p.cfg.Backend.qemu() {
			return nil, errors.New("qcow2 snapshot requires QEMU")
		}
		for _, disk := range []struct {
			name string
			path *string
		}{{"boot", &b.BootImagePath}, {"data-store", &b.DataStorePath}} {
			if qcow {
				*disk.path, err = storage.SnapshotBase(ctx, p.cfg.QEMUImg, filepath.Join(s.CheckpointPath, disk.name+".qcow2"), *disk.path, dir)
				if err != nil {
					return nil, err
				}
			} else {
				*disk.path = filepath.Join(s.CheckpointPath, disk.name+".img")
			}
		}
		i.dataSource = b.DataStorePath
		x.QCOW2 = x.QCOW2 || qcow
	}
	ext := ".img"
	if x.QCOW2 {
		ext = ".qcow2"
	}
	x.BootImagePath = filepath.Join(dir, "boot"+ext)
	x.DataStorePath = filepath.Join(dir, "data-store"+ext)
	x.SocketPath = x.socket(p.cfg.Backend)
	// sockaddr_un.sun_path has only 104 bytes on Darwin.
	if len(x.SocketPath) >= 104 {
		i.socketDir, err = os.MkdirTemp("", "ux-")
		if err != nil {
			return nil, err
		}
		x.SocketPath = filepath.Join(i.socketDir, filepath.Base(x.SocketPath))
		if len(x.SocketPath) >= 104 {
			return nil, errors.New("temporary directory too long for Unix socket")
		}
	}
	for _, n := range []*int{&x.ControlPort, &x.AppBridgePort, &x.VNCPort} {
		*n, err = reservePort()
		if err != nil {
			return nil, err
		}
	}
	socketKey := "qmp"
	if p.cfg.Backend.qemu() {
		i.args, err = BuildQEMUArgs(p.cfg, *x)
	} else {
		socketKey = "crosvm"
		i.args, err = BuildCrosvmArgs(p.cfg, *x)
	}
	if err != nil {
		return nil, err
	}
	boot, err := p.cloneWritable(ctx, b.BootImagePath, x.BootImagePath, x.QCOW2)
	if err != nil {
		return nil, err
	}
	data, err := p.cloneWritable(ctx, b.DataStorePath, x.DataStorePath, x.QCOW2)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.instances[s.InstanceID] != nil {
		return nil, errors.New("duplicate instance")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.instances[s.InstanceID] = i
	return &providers.InstanceHandle{
		InstanceID: s.InstanceID, ProviderName: p.Name(), Target: s.Recipe.Target, Execution: p.ExecutionKind(),
		WorkDir: dir, ControlEndpoint: loopback(x.ControlPort), AppBridgeAddr: loopback(x.AppBridgePort),
		Metadata: map[string]string{
			"backend": string(p.cfg.Backend), socketKey: x.SocketPath, "vnc_port": strconv.Itoa(x.VNCPort),
			"systemos": x.SystemOSPath, "boot_clone": string(boot), "data_clone": string(data),
		},
	}, nil
}

// Never hold the registry lock across disk I/O, monitor calls or guest probes.
func (p *Provider) withInstance(id string, fn func(*instance) error) error {
	p.mu.Lock()
	i := p.instances[id]
	p.mu.Unlock()
	if i == nil {
		return errors.New("unknown UniXNU instance")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.destroyed {
		return errors.New("destroyed UniXNU instance")
	}
	return fn(i)
}

// errExited marks errors about a VM process that is no longer running.
var errExited = errors.New("VM process exited")

func (i *instance) alive() error {
	if i.vm == nil {
		return errors.New("instance not started")
	}
	select {
	case <-i.vm.Done():
		err := errExited
		if e := i.vm.Err(); e != nil {
			err = fmt.Errorf("%w: %w", errExited, e)
		}
		return i.withLog(err)
	default:
		return nil
	}
}

// withLog keeps err wrapped and appends the end of the VM's output, where
// QEMU and crosvm print the fatal error before they exit. Destroy removes
// runtime.log, so the error is the only place it survives.
func (i *instance) withLog(err error) error {
	if tail := qemu.TailFile(filepath.Join(i.paths.WorkDir, "runtime.log")); tail != "" {
		return fmt.Errorf("%w\nruntime.log:\n%s", err, tail)
	}
	return err
}

func (i *instance) stop() error {
	if i.vm != nil {
		if err := i.vm.Stop(); err != nil {
			return err
		}
		i.vm = nil
		i.paused = false
	}
	if err := os.Remove(i.paths.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (i *instance) qmp(ctx context.Context, command func(*qemu.QMPClient, context.Context) error) error {
	c, err := qemu.DialQMP(ctx, i.paths.SocketPath)
	if err != nil {
		return err
	}
	defer c.Close()
	return command(c, ctx)
}

func running(c *qemu.QMPClient, ctx context.Context) error {
	s, err := c.QueryStatus(ctx)
	if err != nil {
		return err
	}
	if !s.Running {
		return fmt.Errorf("guest not running: %s", s.Status)
	}
	return nil
}

func (p *Provider) Start(ctx context.Context, id string) error {
	return p.withInstance(id, func(i *instance) error { return p.start(ctx, i) })
}

func (p *Provider) start(ctx context.Context, i *instance) error {
	if i.vm != nil {
		if i.alive() == nil {
			return errors.New("instance already running")
		}
		if err := i.stop(); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	vm, err := p.cfg.Starter.Start(ctx, i.paths.WorkDir, p.cfg.Binary, i.args)
	if err != nil {
		return fmt.Errorf("start %s: %w", filepath.Base(p.cfg.Binary), err)
	}
	i.vm = vm
	if err := i.waitReady(ctx, p.cfg.Backend); err != nil {
		if !errors.Is(err, errExited) {
			err = i.withLog(err)
		}
		return errors.Join(fmt.Errorf("start %s: %w", filepath.Base(p.cfg.Binary), err), i.stop())
	}
	return nil
}

func (i *instance) waitReady(ctx context.Context, backend Backend) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	start := time.Now()
	what := "QEMU monitor"
	if !backend.qemu() {
		what = "crosvm control socket"
	}
	var last error
	timedOut := func() error {
		return fmt.Errorf("%s %s did not answer within %s, last error: %v: %w",
			what, i.paths.SocketPath, time.Since(start).Round(100*time.Millisecond), last, ctx.Err())
	}
	for {
		// The socket can exist briefly between bind and listen.
		var err error
		if backend.qemu() {
			err = i.qmp(ctx, running)
		} else {
			var info os.FileInfo
			info, err = os.Stat(i.paths.SocketPath)
			if err == nil && info.Mode()&os.ModeSocket == 0 {
				return errors.New("invalid crosvm control socket")
			}
		}
		if err == nil {
			return errors.Join(ctx.Err(), i.alive())
		}
		// An attempt the deadline cut short fails with a timeout of its
		// own, so report the attempt before it. A dial compares the
		// deadline with the clock and can time out a moment before the
		// context's timer ends it.
		if deadline, ok := ctx.Deadline(); ctx.Err() != nil || ok && !time.Now().Before(deadline) {
			if last == nil {
				last = err
			}
			<-ctx.Done()
			return timedOut()
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED) {
			return fmt.Errorf("%s: %w", what, err)
		}
		last = err
		select {
		case <-ctx.Done():
			return timedOut()
		case <-i.vm.Done():
			return i.alive()
		case <-ticker.C:
		}
	}
}

func (p *Provider) setPaused(ctx context.Context, i *instance, paused bool) error {
	if err := i.alive(); err != nil {
		return err
	}
	var err error
	if p.cfg.Backend.qemu() {
		cmd := (*qemu.QMPClient).Cont
		if paused {
			cmd = (*qemu.QMPClient).Stop
		}
		err = i.qmp(ctx, cmd)
	} else {
		cmd := "resume"
		if paused {
			cmd = "suspend"
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		ctrl, e := p.cfg.Starter.Start(ctx, i.paths.WorkDir, p.cfg.Binary, []string{cmd, i.paths.SocketPath})
		if e != nil {
			return e
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), ctrl.Stop())
		case <-ctrl.Done():
			err = ctrl.Err()
		}
	}
	if err == nil {
		i.paused = paused
	}
	return err
}

func (p *Provider) Pause(ctx context.Context, id string) error {
	return p.withInstance(id, func(i *instance) error { return p.setPaused(ctx, i, true) })
}

func (p *Provider) Resume(ctx context.Context, id string) error {
	return p.withInstance(id, func(i *instance) error { return p.setPaused(ctx, i, false) })
}

func (p *Provider) Reset(ctx context.Context, id string, scope protocol.ResetScope) error {
	return p.withInstance(id, func(i *instance) error {
		if err := i.alive(); err != nil {
			return err
		}
		paused := i.paused
		switch scope {
		case protocol.ResetDevice:
			if p.cfg.Backend.qemu() {
				return i.qmp(ctx, (*qemu.QMPClient).SystemReset)
			}
			if err := i.stop(); err != nil {
				return err
			}
		case protocol.ResetAppData, protocol.ResetScenario:
			// Stage before shutting down. A failed clone leaves the VM intact.
			next := i.paths.DataStorePath + ".new"
			defer os.Remove(next)
			if _, err := p.cloneWritable(ctx, i.dataSource, next, i.paths.QCOW2); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := i.stop(); err != nil {
				return err
			}
			if err := os.Rename(next, i.paths.DataStorePath); err != nil {
				return err
			}
		default:
			return errors.ErrUnsupported
		}
		if err := p.start(ctx, i); err != nil {
			return err
		}
		if paused {
			return p.setPaused(ctx, i, true)
		}
		return nil
	})
}

// CaptureFrame reads the virtual display directly, without guest helper access.
func (p *Provider) CaptureFrame(ctx context.Context, id string) (data []byte, width, height int, err error) {
	if !p.cfg.Backend.qemu() {
		return nil, 0, 0, errors.ErrUnsupported
	}
	err = p.withInstance(id, func(i *instance) error {
		if err := i.alive(); err != nil {
			return err
		}
		return i.qmp(ctx, func(c *qemu.QMPClient, ctx context.Context) error {
			data, width, height, err = c.ScreendumpPNG(ctx, i.paths.WorkDir)
			return err
		})
	})
	return
}

func (p *Provider) VerifyRestoreBarrier(ctx context.Context, id string) (r providers.BarrierReport, err error) {
	err = p.withInstance(id, func(i *instance) error {
		if err := i.alive(); err != nil {
			return err
		}
		if i.paused || p.cfg.GuestProbe == nil {
			return errors.New("restore requires a running guest and a guest probe")
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(ctx, p.barrierWait)
		defer cancel()
		if p.cfg.Backend.qemu() {
			if err := i.qmp(ctx, running); err != nil {
				if errors.Is(err, context.Canceled) {
					return err
				}
				return p.barrierFailure(i, "QEMU did not report a running guest",
					"a paused guest must be resumed first. guest-panicked or internal-error means the guest crashed: check the screen", err)
			}
		}
		endpoint := loopback(i.paths.ControlPort)
		r, err = p.cfg.GuestProbe(ctx, endpoint)
		var unreachable *GuestUnreachableError
		switch {
		case err != nil && errors.Is(ctx.Err(), context.Canceled):
			return errors.Join(ctx.Err(), err)
		case errors.As(err, &unreachable) || err != nil && ctx.Err() != nil:
			last, attempts := err, 0
			if unreachable != nil {
				last, attempts = unreachable.Err, unreachable.Attempts
			}
			summary := fmt.Sprintf("guest helper did not answer on %s (guest TCP %d) within %s", endpoint, p.cfg.GuestHelperPort,
				time.Since(start).Round(100*time.Millisecond))
			if attempts > 0 {
				summary += fmt.Sprintf(" after %d attempts", attempts)
			}
			cause := ctx.Err()
			if cause == nil {
				cause = err
			}
			if last != cause {
				summary += fmt.Sprintf(", last error: %v", last)
			}
			return p.barrierFailure(i, summary, p.unreachableHint(endpoint, last), cause)
		case err != nil:
			return p.barrierFailure(i, fmt.Sprintf("guest helper on %s answered with an error", endpoint),
				"the guest helper is running but could not complete the barrier. Check that it matches this CLIVM release", err)
		}
		var failed error
		hint := "the guest helper reported the failure. Its log in the guest has details"
		switch {
		case r.FailureReason != "":
			failed = errors.New(r.FailureReason)
		case !r.ChannelOK:
			failed = errors.New("guest helper disconnected")
		case r.ClockSkewMS < -1000 || r.ClockSkewMS > 1000:
			failed = fmt.Errorf("guest clock skew %d ms", r.ClockSkewMS)
			hint = "the guest clock differs from the host by more than one second. Enable time sync in the guest"
		case !r.NetworkResetOK:
			failed = errors.New("guest network reset failed")
		case !r.GraphicsCanaryOK:
			failed = errors.New("graphics canary did not change")
			hint = "the helper saw no change between two canary frames. Check the screen and the display device (CLIVM_UNIXNU_GPU)"
		}
		if failed != nil {
			return p.barrierFailure(i, fmt.Sprintf("guest helper on %s answered but the barrier failed", endpoint), hint, failed)
		}
		return i.alive()
	})
	if err != nil {
		r.FailureReason = err.Error()
	}
	return
}

func (p *Provider) unreachableHint(endpoint string, last error) string {
	switch {
	case !p.cfg.Backend.qemu():
		return fmt.Sprintf("crosvm has no user-mode network. The host network manager (CrosvmNet) must forward %s to guest TCP %d", endpoint, p.cfg.GuestHelperPort)
	case refused(last):
		return fmt.Sprintf("the guest network is up but nothing listens on TCP %d. Start the CLIVM guest helper at boot in the image", p.cfg.GuestHelperPort)
	default:
		return fmt.Sprintf("the guest never accepted the connection. Check the screen: the guest may be stuck in firmware or still booting, or its firewall drops TCP %d", p.cfg.GuestHelperPort)
	}
}

// QEMU's user network accepts the host connection itself and closes it when
// the guest resets the forwarded one.
func refused(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED)
}

// barrierFailure adds the QEMU state, a screendump saved outside the instance
// directory so it outlives the session, and a hint to a failed barrier step.
// cause stays wrapped, so a timeout still matches context.DeadlineExceeded.
func (p *Provider) barrierFailure(i *instance, summary, hint string, cause error) error {
	var b strings.Builder
	exited := i.alive()
	switch {
	case exited != nil:
		fmt.Fprintf(&b, "\n  %v", exited)
	case p.cfg.Backend.qemu():
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var frame []byte
		err := i.qmp(ctx, func(c *qemu.QMPClient, ctx context.Context) error {
			status, err := c.QueryStatus(ctx)
			if err != nil {
				return err
			}
			state := status.Status
			if state == "" {
				state = map[bool]string{true: "running", false: "stopped"}[status.Running]
			}
			fmt.Fprintf(&b, "\n  QEMU: %s", state)
			frame, _, _, err = c.ScreendumpPNG(ctx, i.paths.WorkDir)
			return err
		})
		if err != nil {
			fmt.Fprintf(&b, "\n  QEMU monitor: %v", err)
		}
		if len(frame) > 0 {
			if path, err := p.saveDiagnostic(i, frame); err != nil {
				fmt.Fprintf(&b, "\n  screen not saved: %v", err)
			} else {
				fmt.Fprintf(&b, "\n  screen: %s", path)
			}
		}
	default:
		fmt.Fprintf(&b, "\n  screen: crosvm has no screendump. Its VNC server listens on 127.0.0.1:%d", i.paths.VNCPort)
	}
	fmt.Fprintf(&b, "\n  hint: %s", hint)
	return fmt.Errorf("%s: %w%s", summary, cause, b.String())
}

func (p *Provider) saveDiagnostic(i *instance, png []byte) (string, error) {
	dir := p.cfg.DiagnosticsDir
	if dir == "" {
		dir = filepath.Join(filepath.Dir(i.paths.WorkDir), "diagnostics")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, filepath.Base(i.paths.WorkDir)+"-barrier.png")
	return path, os.WriteFile(path, png, 0600)
}

func (p *Provider) Destroy(_ context.Context, id string) error {
	return p.withInstance(id, func(i *instance) error {
		if err := i.stop(); err != nil {
			return err
		}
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

func (p *Provider) SaveSnapshot(ctx context.Context, id, dir string, _ providers.SnapshotSaveOptions) (providers.SnapshotArtifact, error) {
	out := providers.SnapshotArtifact{Provider: p.Name(), Portable: true}
	err := p.withInstance(id, func(i *instance) (err error) {
		out.Target = i.target
		if i.vm != nil && i.alive() == nil && !i.paused {
			if err = p.setPaused(ctx, i, true); err != nil {
				return err
			}
			defer func() {
				resume, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				err = errors.Join(err, p.setPaused(resume, i, false))
			}()
		}
		for _, src := range []string{i.paths.BootImagePath, i.paths.DataStorePath} {
			if err = storage.CloneSnapshotDisk(ctx, p.cfg.Storage, p.cfg.QEMUImg, src, filepath.Join(dir, filepath.Base(src))); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}
