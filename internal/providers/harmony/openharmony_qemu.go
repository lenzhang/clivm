package harmony

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"image/png"
	"log"
	"maps"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/providers/qemu"
	"clivm/internal/storage"
)

type OpenHarmonyQEMUConfig struct {
	QEMU, QEMUImg, HDCPath, Accel  string
	Width, Height, CPUs, MemoryMiB int
	BootTimeout                    time.Duration
	VerifyGuest                    func(context.Context, HDC) (network, graphics bool, err error)
	// DiagnosticsDir keeps the screendump of a guest that does not finish
	// booting. It defaults to "diagnostics" beside the instance directories.
	DiagnosticsDir string
}

type OpenHarmonyQEMUProvider struct {
	cfg       OpenHarmonyQEMUConfig
	mu        sync.Mutex
	instances map[string]*ohosInstance
	// How long the barrier retries a screen of a single color, e.g. while
	// the launcher draws its first frame after boot. On a busy host that
	// can take a minute after the guest reports that it has booted.
	graphicsWait time.Duration
}

type ohosInstance struct {
	dir, socket, alias string
	accel              string // accelerator of the running QEMU
	images             OpenHarmonyImages
	hdc                HDC
	mu                 sync.Mutex
	reservation        net.Listener
	cmd, server        *exec.Cmd
	done               chan struct{}
	qmp                *qemu.QMPClient
	memory             string            // the snapshot whose memory state the first start continues
	continued          bool              // tells that it did, until the barrier
	bases              map[string]string // the image below each of writableDisks
	format             string            // of the bases
	destroyed          bool
}

var _ providers.RuntimeProvider = (*OpenHarmonyQEMUProvider)(nil)

func NewOpenHarmonyQEMUProvider(cfg OpenHarmonyQEMUConfig) *OpenHarmonyQEMUProvider {
	if cfg.Width == 0 {
		cfg.Width = 360
	}
	if cfg.Height == 0 {
		cfg.Height = 720
	}
	if cfg.CPUs == 0 {
		cfg.CPUs = min(max(runtime.NumCPU(), 2), 6)
	}
	if cfg.MemoryMiB == 0 {
		cfg.MemoryMiB = 4096
	}
	if cfg.QEMUImg == "" {
		cfg.QEMUImg = "qemu-img"
	}
	if cfg.BootTimeout == 0 {
		cfg.BootTimeout = 3 * time.Minute
	}
	return &OpenHarmonyQEMUProvider{cfg: cfg, instances: make(map[string]*ohosInstance), graphicsWait: 90 * time.Second}
}

// validate rejects sizes and limits that QEMU or the guest cannot use.
func (c OpenHarmonyQEMUConfig) validate() error {
	if _, _, err := qemu.ParseResolution(fmt.Sprintf("%dx%d", c.Width, c.Height)); err != nil {
		return fmt.Errorf("OpenHarmony display: %w", err)
	}
	// With one vCPU the window manager never becomes ready, so the guest
	// does not finish booting however long it is given.
	if c.CPUs < 2 || c.CPUs > 256 {
		return fmt.Errorf("invalid OpenHarmony CPU count %d: expected 2 to 256, as the guest does not finish booting on one", c.CPUs)
	}
	if c.MemoryMiB < 1024 {
		return fmt.Errorf("OpenHarmony needs at least 1024 MiB of memory, not %d", c.MemoryMiB)
	}
	if c.BootTimeout <= 0 {
		return fmt.Errorf("invalid OpenHarmony boot timeout %s", c.BootTimeout)
	}
	return nil
}

func (*OpenHarmonyQEMUProvider) Name() string { return "openharmony-qemu" }
func (*OpenHarmonyQEMUProvider) SupportedTargets() []protocol.TargetOS {
	return []protocol.TargetOS{protocol.TargetHarmonyOS}
}
func (*OpenHarmonyQEMUProvider) ExecutionKind() protocol.ExecutionKind { return protocol.ExecNativeVM }
func (*OpenHarmonyQEMUProvider) LifecycleCapabilities() protocol.LifecycleCapabilities {
	return protocol.LifecycleCapabilities{ColdBoot: protocol.CapAvailable, DiskClone: protocol.CapAvailable,
		PauseResume: protocol.CapAvailable, SaveRestore: protocol.CapAvailable, ConcurrentMemoryFork: protocol.CapUnsupported}
}

func DiscoverHDC(explicit string) (string, error) {
	if explicit == "" {
		explicit = strings.TrimSpace(os.Getenv("CLIVM_HDC_PATH"))
	}
	if explicit != "" {
		return exec.LookPath(explicit)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if bin, err := exec.LookPath(filepath.Join(home, ".clivm/openharmony/toolchains/hdc")); err == nil {
			return bin, nil
		}
	}
	for _, sdk := range []string{os.Getenv("DEVECO_SDK_HOME"), "/Applications/DevEco-Studio.app/Contents/sdk"} {
		if sdk == "" {
			continue
		}
		for _, dir := range []string{"default/openharmony", "openharmony", ""} {
			if bin, err := exec.LookPath(filepath.Join(sdk, dir, "toolchains/hdc")); err == nil {
				return bin, nil
			}
		}
	}
	return exec.LookPath("hdc")
}

type OpenHarmonyImages struct{ Dir, Kernel, QEMU, Console string }

// ResolveImages also returns the detected architecture when a disk is missing.
func ResolveImages(root string) (OpenHarmonyImages, error) {
	var result OpenHarmonyImages
	if root == "" {
		return result, errors.New("missing OpenHarmony directory")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return result, err
	}
	for _, dir := range []string{root, filepath.Join(root, "images")} {
		for _, img := range []OpenHarmonyImages{
			{dir, "Image", "qemu-system-aarch64", "ttyAMA0"},
			{dir, "bzImage", "qemu-system-x86_64", "ttyS0"},
		} {
			if st, err := os.Stat(filepath.Join(dir, img.Kernel)); err != nil || !st.Mode().IsRegular() {
				continue
			}
			for _, name := range []string{"ramdisk.img", "updater.img", "system.img", "vendor.img", "userdata.img"} {
				file := filepath.Join(dir, name)
				st, err := os.Stat(file)
				if err != nil {
					return img, err
				}
				if !st.Mode().IsRegular() {
					return img, fmt.Errorf("expected regular image %s", file)
				}
			}
			return img, nil
		}
	}
	return result, fmt.Errorf("missing Image or bzImage in %s or its images directory", root)
}

// Resolve existing ancestors before creating work directories, including when
// a symlink points back into the shared template.
func separateWorkDir(template, work string) (string, error) {
	template, err := filepath.Abs(template)
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(template)
	if err != nil {
		return "", err
	}
	work, err = filepath.Abs(work)
	if err != nil {
		return "", err
	}
	parent := work
	for {
		resolved, err := filepath.EvalSymlinks(parent)
		if err == nil {
			if rel, e := filepath.Rel(root, resolved); e == nil && filepath.IsLocal(rel) {
				return "", errors.New("instance directory inside template")
			}
			break
		}
		if !os.IsNotExist(err) || parent == filepath.Dir(parent) {
			return "", err
		}
		parent = filepath.Dir(parent)
	}
	return work, os.MkdirAll(work, 0700)
}

func (p *OpenHarmonyQEMUProvider) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	if s.Recipe.Target != protocol.TargetHarmonyOS || s.InstanceID == "" || s.WorkDir == "" || s.TemplateDir == "" {
		return nil, errors.New("expected HarmonyOS target, instance ID, template and work directory")
	}
	if err := p.cfg.validate(); err != nil {
		return nil, err
	}

	images, err := ResolveImages(s.TemplateDir)
	if err != nil {
		return nil, err
	}
	hdc, err := DiscoverHDC(p.cfg.HDCPath)
	if err != nil {
		return nil, err
	}
	work, err := separateWorkDir(s.TemplateDir, s.WorkDir)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(work, "ohos-qemu-")
	if err != nil {
		return nil, err
	}
	i := &ohosInstance{dir: dir, images: images, socket: filepath.Join(dir, "qmp.sock"), memory: s.CheckpointPath}
	if s.Cold {
		i.memory = ""
	}
	installed := false
	defer func() {
		if !installed {
			i.cleanup()
		}
	}()
	// Darwin's sockaddr_un has room for only 103 path bytes. Keep the
	// socket in the instance even when TMPDIR itself consumes most of that.
	if len(i.socket) > 103 {
		i.alias, err = os.MkdirTemp("/tmp", "ohos-")
		if err != nil {
			return nil, err
		}
		if err = os.Symlink(dir, filepath.Join(i.alias, "vm")); err != nil {
			return nil, err
		}
		i.socket = filepath.Join(i.alias, "vm", "qmp.sock")
	}
	i.bases, i.format = map[string]string{}, "raw"
	for _, disk := range writableDisks {
		i.bases[disk] = filepath.Join(images.Dir, disk+".img")
		if s.CheckpointPath != "" {
			i.format = "qcow2"
			i.bases[disk], err = storage.SnapshotBase(ctx, p.cfg.QEMUImg, filepath.Join(s.CheckpointPath, disk+".qcow2"), i.bases[disk], dir)
			if err != nil {
				return nil, err
			}
		}
	}
	if err = p.createDisks(ctx, i); err != nil {
		return nil, err
	}
	i.reservation, err = net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	i.hdc = HDC{Path: hdc, Target: i.reservation.Addr().String()}
	if err := ValidateTarget(i.hdc.Target); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.instances[s.InstanceID] != nil {
		return nil, errors.New("duplicate instance ID")
	}
	p.instances[s.InstanceID] = i
	installed = true
	return &providers.InstanceHandle{InstanceID: s.InstanceID, ProviderName: p.Name(), Target: s.Recipe.Target, Execution: p.ExecutionKind(),
		ControlEndpoint: i.hdc.Target, WorkDir: dir, Metadata: map[string]string{"hdc": hdc, "qmp": i.socket, "app_id": s.Recipe.AppID}}, nil
}

// writableDisks are the images that the guest writes to, each through an
// overlay in the instance.
var writableDisks = []string{"updater", "userdata"}

// createDisks gives the instance fresh overlays, in place of any it has.
func (p *OpenHarmonyQEMUProvider) createDisks(ctx context.Context, i *ohosInstance) error {
	for _, disk := range writableDisks {
		dst := filepath.Join(i.dir, disk+".qcow2")
		if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if i.format == "qcow2" {
			if _, err := storage.CreateQCOW2Overlay(ctx, p.cfg.QEMUImg, i.bases[disk], i.format, dst); err != nil {
				return err
			}
			continue
		}
		out, err := exec.CommandContext(ctx, p.cfg.QEMUImg, "create", "-f", "qcow2", "-F", i.format, "-b", i.bases[disk], dst).CombinedOutput()
		if err != nil {
			return fmt.Errorf("create %s overlay: %w: %.500s", disk, err, out)
		}
	}
	return nil
}

// vncSocket serves the live screen. Its name is as long as qmp.sock, so the
// same path length limit holds.
func (i *ohosInstance) vncSocket() string {
	return filepath.Join(filepath.Dir(i.socket), "vnc.sock")
}

func (i *ohosInstance) cleanup() error {
	if i.reservation != nil {
		i.reservation.Close()
	}
	var err error
	if i.alias != "" {
		err = os.RemoveAll(i.alias)
	}
	return errors.Join(err, os.RemoveAll(i.dir))
}

func HostAcceleration(ctx context.Context) string {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.CommandContext(ctx, "sysctl", "-n", "kern.hv_support").Output()
		if err == nil && strings.TrimSpace(string(out)) == "1" {
			return "hvf"
		}
	case "linux":
		if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err == nil {
			f.Close()
			return "kvm"
		}
	}
	return "tcg"
}

func (p *OpenHarmonyQEMUProvider) args(ctx context.Context, i *ohosInstance, display string) ([]string, string, error) {
	c := p.cfg
	arm := i.images.Kernel == "Image"
	accel := c.Accel
	if accel == "" {
		accel = strings.TrimSpace(os.Getenv("CLIVM_OPENHARMONY_ACCEL"))
	}
	if accel == "" || accel == "auto" {
		accel = "tcg"
		if arm && runtime.GOARCH == "arm64" || !arm && runtime.GOARCH == "amd64" && runtime.GOOS == "linux" {
			accel = HostAcceleration(ctx)
		}
	}
	machine := "q35"
	if arm {
		machine = "virt,gic-version=3"
		if accel == "kvm" {
			machine = "virt,gic-version=host"
		}
	}
	args := []string{"-machine", machine}
	ratio := 1
	switch accel {
	case "hvf":
		args = append(args, "-accel", "hvf", "-cpu", "host")
	case "kvm":
		args = append(args, "-enable-kvm", "-cpu", "host")
	case "tcg":
		ratio = 20
		cpu := "max"
		if arm {
			cpu += ",pauth-impdef=on"
		}
		args = append(args, "-accel", "tcg,thread=multi", "-cpu", cpu)
	default:
		return nil, "", fmt.Errorf("invalid OpenHarmony accelerator %q", accel)
	}
	args = append(args, "-smp", strconv.Itoa(c.CPUs), "-m", fmt.Sprintf("%dM", c.MemoryMiB),
		"-display", display, "-audiodev", "none,id=snd0",
		"-device", fmt.Sprintf("virtio-gpu-pci,xres=%d,yres=%d,max_outputs=1,addr=08.0", c.Width, c.Height),
		"-device", "virtio-tablet-pci", "-device", "virtio-keyboard-pci")
	escape := func(s string) string { return strings.ReplaceAll(s, ",", ",,") }
	for index, disk := range []string{"updater", "system", "vendor", "userdata"} {
		dir, ext, format, extra := i.dir, ".qcow2", "qcow2", ",backing.read-only=on,backing.file.locking=off"
		if disk == "system" || disk == "vendor" {
			dir, ext, format, extra = i.images.Dir, ".img", "raw", ",readonly=on,file.locking=off"
		}
		drive := fmt.Sprintf("if=none,file=%s,format=%s,id=%s,index=%d%s", escape(filepath.Join(dir, disk+ext)), format, disk, index, extra)
		args = append(args, "-drive", drive, "-device", "virtio-blk-pci,drive="+disk)
	}
	cmdline := fmt.Sprintf("ip=dhcp loglevel=4 video=Virtual-1:%dx%d console=%s,115200 panic=5 init=init root=/dev/ram0 rw "+
		"ohos.boot.hardware=emulator ohos.boot.timeout_ratio=%d ohos.boot.appfreeze_ratio=%d vivid.node_types=0x1 vivid.num_inputs=1 "+
		"ohos.required_mount.system=/dev/block/vdb@/usr@ext4@ro,barrier=1@wait,required "+
		"ohos.required_mount.vendor=/dev/block/vdc@/vendor@ext4@ro,barrier=1@wait,required "+
		"ohos.required_mount.misc=/dev/block/vda@/misc@none@none=@wait,required", c.Width, c.Height, i.images.Console, ratio, min(1000*ratio, 9999))
	return append(args, "-initrd", filepath.Join(i.images.Dir, "ramdisk.img"), "-kernel", filepath.Join(i.images.Dir, i.images.Kernel),
		"-append", cmdline, "-rtc", "base=utc,clock=host", "-boot", "c",
		"-netdev", "user,id=net0,hostfwd=tcp:"+i.hdc.Target+"-:55555", "-device", "virtio-net-pci,netdev=net0,romfile=",
		"-serial", "file:"+filepath.Join(i.dir, "serial.log"), "-qmp", "unix:"+escape(i.socket)+",server=on,wait=off", "-monitor", "none",
		"-vnc", "unix:"+escape(i.vncSocket())), accel, nil
}

func (p *OpenHarmonyQEMUProvider) lookup(id string) (*ohosInstance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := p.instances[id]
	if i == nil {
		return nil, errors.New("unknown OpenHarmony instance")
	}
	return i, nil
}

func (p *OpenHarmonyQEMUProvider) Start(ctx context.Context, id string) error {
	i, err := p.lookup(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, p.cfg.BootTimeout)
	defer cancel()
	bin := p.cfg.QEMU
	if bin == "" {
		bin = i.images.QEMU
	}
	args, accel, err := p.args(ctx, i, qemu.DisplayOption(ctx, bin))
	if err != nil {
		return err
	}
	i.mu.Lock()
	saved := i.memory
	i.memory, i.continued = "", false // later starts boot from the instance's own disks
	i.mu.Unlock()
	if saved != "" {
		if key, err := i.memoryKey(ctx, bin, args); err == nil && qemu.HasMemory(saved, key) {
			err := p.boot(ctx, i, bin, append(slices.Clone(args), qemu.IncomingArgs...), accel, saved)
			if err == nil {
				i.mu.Lock()
				i.continued = true
				i.mu.Unlock()
			}
			if err == nil || ctx.Err() != nil {
				return err
			}
			log.Printf("Booting a snapshot, as the guest did not continue from its saved memory: %v", err)
			// What the guest wrote since then belongs to the memory state.
			if err := p.createDisks(ctx, i); err != nil {
				return err
			}
		}
	}
	return p.boot(ctx, i, bin, args, accel, "")
}

// memoryKey identifies this machine for a saved memory state. The system and
// vendor images are in no snapshot, so their stamps count too.
func (i *ohosInstance) memoryKey(ctx context.Context, bin string, args []string) (string, error) {
	var files []string
	for _, name := range []string{i.images.Kernel, "ramdisk.img", "system.img", "vendor.img"} {
		files = append(files, filepath.Join(i.images.Dir, name))
	}
	return qemu.MemoryKey(ctx, bin, args, []string{i.socket, i.vncSocket(), i.dir, i.hdc.Target}, files)
}

// boot starts QEMU and waits until the guest is up. The guest continues from
// the memory state of the snapshot in saved, or boots if saved is empty.
func (p *OpenHarmonyQEMUProvider) boot(ctx context.Context, i *ohosInstance, bin string, args []string, accel, saved string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.Command(bin, args...)
	cmd.Dir = i.dir
	i.mu.Lock()
	if i.destroyed || i.cmd != nil {
		i.mu.Unlock()
		return errors.New("instance destroyed or already started")
	}
	if err := ctx.Err(); err != nil {
		i.mu.Unlock()
		return err
	}
	stderr, err := os.Create(filepath.Join(i.dir, "qemu.log"))
	if err != nil {
		i.mu.Unlock()
		return err
	}
	cmd.Stderr = stderr
	if i.reservation != nil {
		i.reservation.Close()
		i.reservation = nil
	}
	err = cmd.Start()
	stderr.Close()
	if err != nil {
		i.reserve()
		i.mu.Unlock()
		return err
	}
	done := make(chan struct{})
	var waitErr error
	i.cmd, i.done, i.accel = cmd, done, accel
	i.mu.Unlock()
	go func() {
		waitErr = cmd.Wait()
		close(done)
		cancel()
	}()
	if saved != "" {
		err = i.continueFrom(ctx, saved, done)
	}
	if err == nil {
		wait := ctx
		if saved != "" {
			var stop context.CancelFunc
			wait, stop = context.WithTimeout(ctx, continueWait)
			defer stop()
		}
		err = p.waitBoot(wait, i, done)
	}
	if err != nil {
		i.mu.Lock()
		defer i.mu.Unlock()
		i.stopServer()
		select {
		case <-done:
			status := "exit status 0"
			if waitErr != nil {
				status = waitErr.Error()
			}
			err = fmt.Errorf("QEMU exited before boot completed: %s%s", status, i.logTails())
		default:
			cmd.Process.Kill()
			<-done
			err = fmt.Errorf("OpenHarmony boot: %w", err)
		}
		i.release()
		return err
	}
	return nil
}

// continueWait is how long a guest that continues from saved memory has to
// answer before it boots instead.
const continueWait = 30 * time.Second

// continueFrom loads the memory state of a snapshot into the waiting QEMU.
func (i *ohosInstance) continueFrom(ctx context.Context, saved string, done <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	i.mu.Lock()
	defer i.mu.Unlock()
	for {
		// QEMU opens its monitor socket shortly after it starts.
		err := i.withQMP(ctx, func(c *qemu.QMPClient) error { return c.LoadMemory(ctx, saved) })
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return errors.New("QEMU exited")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// release forgets a QEMU process that has exited, so Start can run again
// without Destroy. Call it with i.mu held.
func (i *ohosInstance) release() {
	if i.qmp != nil {
		i.qmp.Close()
		i.qmp = nil
	}
	i.cmd, i.done = nil, nil
	for _, socket := range []string{i.socket, i.vncSocket()} {
		os.Remove(socket)
	}
	i.reserve()
}

// reserve holds the HDC forward port again until the next Start.
func (i *ohosInstance) reserve() {
	if l, err := net.Listen("tcp4", i.hdc.Target); err == nil {
		i.reservation = l
	}
}

// logTails returns the end of QEMU's stderr, where it prints a fatal error
// last, and of the guest console, which shows how far the kernel and init got.
func (i *ohosInstance) logTails() string {
	var b strings.Builder
	for _, name := range []string{"qemu.log", "serial.log"} {
		if tail := qemu.TailFile(filepath.Join(i.dir, name)); tail != "" {
			fmt.Fprintf(&b, "\n%s:\n%s", name, tail)
		}
	}
	return b.String()
}

// HDC returns the live VM's scoped connection, including a private server
// address if the default HDC server was unavailable during boot.
func (p *OpenHarmonyQEMUProvider) HDC(id string) (HDC, error) {
	i, err := p.lookup(id)
	if err != nil {
		return HDC{}, err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.destroyed || i.cmd == nil {
		return HDC{}, errors.New("OpenHarmony VM not running")
	}
	select {
	case <-i.done:
		return HDC{}, errors.New("OpenHarmony VM exited")
	default:
	}
	return i.hdc, nil
}

func (i *ohosInstance) stopServer() {
	if i.server != nil {
		i.server.Process.Kill()
		i.server.Wait()
		i.server = nil
		i.hdc.Server = ""
	}
}

// An HDC server on another port can hold the SDK's global PID lock, preventing
// auto-start on the default port. Never stop or reconfigure that server.
func (i *ohosInstance) privateServer() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.destroyed {
		return errors.New("instance destroyed")
	}
	if i.server != nil {
		return nil
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addr := l.Addr().String()
	l.Close()
	cmd := exec.Command(i.hdc.Path, "-s", addr, "-t", i.hdc.Target, "-m")
	cmd.Env = append(os.Environ(), "TMPDIR="+i.dir+string(os.PathSeparator))
	if err := cmd.Start(); err != nil {
		return err
	}
	i.server, i.hdc.Server = cmd, addr
	return nil
}

// Reconnect refreshes the transport of a local TCP emulator only.
func (h HDC) Reconnect(ctx context.Context) error {
	if !strings.HasPrefix(h.Target, "127.0.0.1:") || ValidateTarget(h.Target) != nil ||
		h.Server != "" && (!strings.HasPrefix(h.Server, "127.0.0.1:") || ValidateTarget(h.Server) != nil) {
		return errors.New("expected loopback HDC connection")
	}
	_, _ = tconn(ctx, h, true)
	var last error
	for {
		out, err := tconn(ctx, h, false)
		if diag := strings.TrimSpace(string(out)); err != nil && diag != "" {
			err = fmt.Errorf("hdc tconn: %w: %s", err, diag)
		} else if err != nil {
			err = fmt.Errorf("hdc tconn: %w", err)
		} else {
			var b []byte
			b, err = h.Run(ctx, "shell", "param", "get", "bootevent.boot.completed")
			value := strings.TrimSpace(string(b))
			if err == nil && (value == "1" || value == "true") {
				return nil
			}
			if err == nil {
				err = fmt.Errorf("bootevent.boot.completed is %q", value)
			}
		}
		// An attempt cut short by the deadline says nothing about the guest.
		if ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			if last == nil {
				return fmt.Errorf("reconnect hdc %s: %w before any attempt finished", h.Target, ctx.Err())
			}
			return fmt.Errorf("reconnect hdc %s: %w, last attempt: %v", h.Target, ctx.Err(), last)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func tconn(ctx context.Context, h HDC, remove bool) ([]byte, error) {
	args := []string{"tconn", h.Target}
	if h.Server != "" {
		args = append([]string{"-s", h.Server}, args...)
	}
	if remove {
		args = append(args, "-remove")
	}
	cmd := exec.CommandContext(ctx, h.Path, args...)
	cmd.WaitDelay = time.Second
	return cmd.CombinedOutput()
}

// bootProgress records what waitBoot saw, to explain a boot that stalls.
type bootProgress struct {
	attempts, reads int    // hdc attempts and successful boot flag reads
	flag            string // last value of bootevent.boot.completed
	lastErr         error  // error of the latest attempt, nil after a read
}

func (p *OpenHarmonyQEMUProvider) waitBoot(ctx context.Context, i *ohosInstance, done <-chan struct{}) error {
	start := time.Now()
	var s bootProgress
	for {
		i.mu.Lock()
		h := i.hdc
		i.mu.Unlock()
		s.attempts++
		step, stop := context.WithTimeout(ctx, 5*time.Second)
		out, err := tconn(step, h, false)
		unavailable := step.Err() != nil || strings.Contains(string(out), "Connect server failed")
		ready := false
		var attemptErr error
		if err != nil || unavailable {
			attemptErr = tconnFailure(err, out, step.Err())
		} else if flag, err := bootFlag(step, h); err != nil {
			attemptErr = fmt.Errorf("read bootevent.boot.completed: %w", err)
		} else {
			s.reads++
			s.flag = flag
			ready = flag == "1" || flag == "true"
		}
		// An attempt cut short by the overall deadline says little, unless
		// nothing else is known, for example when hdc itself hangs.
		if ctx.Err() == nil || s.reads == 0 && s.lastErr == nil {
			s.lastErr = attemptErr
		}
		stop()
		if ready {
			return ctx.Err()
		}
		if ctx.Err() == nil && unavailable && h.Server == "" {
			if err := i.privateServer(); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return p.bootFailure(i, s, ctx.Err(), time.Since(start))
			}
			return ctx.Err()
		case <-done:
			return errors.New("QEMU exited")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func tconnFailure(err error, out []byte, step error) error {
	msg := strings.TrimSpace(string(out))
	switch {
	case step != nil:
		return fmt.Errorf("hdc tconn did not return within 5s: %w", step)
	case err == nil:
		return fmt.Errorf("hdc tconn: %s", msg)
	case msg == "":
		return fmt.Errorf("hdc tconn: %w", err)
	}
	return fmt.Errorf("hdc tconn: %w: %s", err, msg)
}

// bootFlag reads bootevent.boot.completed, which init sets when boot ends.
// It returns "" while the parameter does not exist yet, for which param get
// prints an error such as `Get parameter "..." fail! errNum is:106!`.
func bootFlag(ctx context.Context, h HDC) (string, error) {
	b, err := h.Run(ctx, "shell", "param", "get", "bootevent.boot.completed")
	flag := strings.TrimSpace(string(b))
	if strings.Contains(flag, "fail! errNum") {
		flag = ""
	}
	return flag, err
}

var bootEvent = regexp.MustCompile(`(?m)^\s*(bootevent\.[\w.-]+)\s*=\s*(\S*)`)

// pendingBootEvents lists the boot events that init still waits for, which
// names the service that holds up the boot.
func pendingBootEvents(ctx context.Context, h HDC) []string {
	out, err := h.Run(ctx, "shell", "param", "get")
	if err != nil {
		return nil
	}
	var pending []string
	for _, m := range bootEvent.FindAllSubmatch(out, -1) {
		name, value := string(m[1]), string(m[2])
		if name != "bootevent.boot.completed" && value != "true" && value != "1" {
			pending = append(pending, name+"="+value)
		}
	}
	if len(pending) > 12 {
		pending = append(pending[:12], fmt.Sprintf("and %d more", len(pending)-12))
	}
	return pending
}

func booted(ctx context.Context, h HDC) bool {
	value, err := bootFlag(ctx, h)
	return err == nil && (value == "1" || value == "true")
}

// bootFailure explains a boot that did not finish: the stalled step and its
// last error, the QEMU state, a screendump kept outside the instance
// directory so it outlives the session, a hint and the ends of qemu.log and
// serial.log. cause stays wrapped.
func (p *OpenHarmonyQEMUProvider) bootFailure(i *ohosInstance, s bootProgress, cause error, waited time.Duration) error {
	i.mu.Lock()
	h, accel := i.hdc, i.accel
	i.mu.Unlock()
	waited = waited.Round(100 * time.Millisecond)
	var summary string
	if s.reads == 0 {
		summary = fmt.Sprintf("hdc did not reach the guest on %s (guest TCP 55555) within %s after %d attempts", h.Target, waited, s.attempts)
	} else {
		state := fmt.Sprintf("stayed %.80q", s.flag)
		if s.flag == "" {
			state = "was never set"
		}
		summary = fmt.Sprintf("the guest answered hdc on %s %d times but bootevent.boot.completed %s within %s", h.Target, s.reads, state, waited)
	}
	if s.lastErr != nil {
		summary += fmt.Sprintf(", last error: %v", s.lastErr)
	}
	var b strings.Builder
	if h.Server != "" {
		fmt.Fprintf(&b, "\n  hdc server: private, on %s", h.Server)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.reads > 0 {
		if pending := pendingBootEvents(ctx, h); len(pending) > 0 {
			fmt.Fprintf(&b, "\n  boot events not reached: %s", strings.Join(pending, ", "))
		}
	}
	status, frame, err := i.inspect(ctx)
	if status != "" {
		fmt.Fprintf(&b, "\n  QEMU: %s", status)
	}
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
	arch := "x86_64"
	if i.images.Kernel == "Image" {
		arch = "arm64"
	}
	switch {
	case accel == "tcg":
		fmt.Fprintf(&b, "\n  hint: QEMU emulates this %s guest with TCG, which is many times slower than hardware acceleration. Use an image for the host CPU with CLIVM_OPENHARMONY_ACCEL=hvf (Apple silicon) or kvm (Linux), or raise CLIVM_OPENHARMONY_BOOT_TIMEOUT (now %s)", arch, p.cfg.BootTimeout)
	case s.reads == 0:
		b.WriteString("\n  hint: hdcd in the guest never answered on TCP 55555. serial.log shows whether the kernel panicked or init stopped")
	default:
		fmt.Fprintf(&b, "\n  hint: the guest runs but has not finished booting. A system service may be restarting: see serial.log or run hdc -t %s shell hilog, or raise CLIVM_OPENHARMONY_BOOT_TIMEOUT (now %s)", h.Target, p.cfg.BootTimeout)
	}
	b.WriteString(i.logTails())
	return fmt.Errorf("%s: %w%s", summary, cause, b.String())
}

// inspect reads the QEMU run state and the screen through the monitor.
func (i *ohosInstance) inspect(ctx context.Context) (status string, frame []byte, err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.destroyed || i.cmd == nil {
		return "", nil, errors.New("OpenHarmony VM not running")
	}
	err = i.withQMP(ctx, func(c *qemu.QMPClient) error {
		s, err := c.QueryStatus(ctx)
		if err != nil {
			return err
		}
		status = s.Status
		frame, _, _, err = c.ScreendumpPNG(ctx, i.dir)
		return err
	})
	return status, frame, err
}

func (p *OpenHarmonyQEMUProvider) saveDiagnostic(i *ohosInstance, png []byte) (string, error) {
	dir := p.cfg.DiagnosticsDir
	if dir == "" {
		dir = filepath.Join(filepath.Dir(i.dir), "diagnostics")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, filepath.Base(i.dir)+"-boot.png")
	return path, os.WriteFile(path, png, 0600)
}

// Keep one negotiated monitor per VM. Exclude shutdown from ongoing commands
// and reconnect on the next request if the transport fails.
func (i *ohosInstance) monitor(ctx context.Context, command string) ([]byte, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.destroyed || i.cmd == nil {
		return nil, errors.New("OpenHarmony VM not running")
	}
	select {
	case <-i.done:
		return nil, errors.New("OpenHarmony VM exited")
	default:
	}
	return i.execute(ctx, command)
}

func (i *ohosInstance) execute(ctx context.Context, command string) (frame []byte, err error) {
	err = i.withQMP(ctx, func(c *qemu.QMPClient) (err error) {
		if command == "screendump" {
			frame, _, _, err = c.ScreendumpPNG(ctx, i.dir)
			return err
		}
		return c.Execute(ctx, command, nil, nil)
	})
	return frame, err
}

// withQMP runs fn on the monitor connection. Call it with i.mu held.
func (i *ohosInstance) withQMP(ctx context.Context, fn func(*qemu.QMPClient) error) (err error) {
	if i.qmp == nil {
		if i.qmp, err = qemu.DialQMP(ctx, i.socket); err != nil {
			return err
		}
	}
	if err = fn(i.qmp); err != nil {
		i.qmp.Close()
		i.qmp = nil
	}
	return err
}

func (p *OpenHarmonyQEMUProvider) ScreendumpPNG(ctx context.Context, id string) ([]byte, error) {
	i, err := p.lookup(id)
	if err != nil {
		return nil, err
	}
	return i.monitor(ctx, "screendump")
}

// OpenLive connects to the running guest's display and pointer.
func (p *OpenHarmonyQEMUProvider) OpenLive(ctx context.Context, id string) (adapters.LiveSession, error) {
	i, err := p.lookup(id)
	if err != nil {
		return nil, err
	}
	i.mu.Lock()
	running := !i.destroyed && i.cmd != nil
	i.mu.Unlock()
	if !running {
		return nil, errors.New("OpenHarmony VM not running")
	}
	handOver := func(ctx context.Context, f *os.File) error {
		i.mu.Lock()
		defer i.mu.Unlock()
		if i.destroyed || i.cmd == nil {
			return errors.New("OpenHarmony VM not running")
		}
		return i.withQMP(ctx, func(c *qemu.QMPClient) error { return c.AddDisplayClient(ctx, f) })
	}
	return qemu.OpenLiveDisplay(ctx, handOver, "unix", i.vncSocket())
}

func (p *OpenHarmonyQEMUProvider) control(ctx context.Context, id, command string) error {
	i, err := p.lookup(id)
	if err != nil {
		return err
	}
	_, err = i.monitor(ctx, command)
	return err
}
func (p *OpenHarmonyQEMUProvider) Pause(ctx context.Context, id string) error {
	return p.control(ctx, id, "stop")
}
func (p *OpenHarmonyQEMUProvider) Resume(ctx context.Context, id string) error {
	return p.control(ctx, id, "cont")
}
func (*OpenHarmonyQEMUProvider) FocusNativeWindow(context.Context, string) error {
	return errors.ErrUnsupported
}

// ResetScopes reports that only the device resets. The daemon restarts the
// app through hdc for a process reset.
func (*OpenHarmonyQEMUProvider) ResetScopes() []protocol.ResetScope {
	return []protocol.ResetScope{protocol.ResetDevice}
}

func (p *OpenHarmonyQEMUProvider) Reset(ctx context.Context, id string, scope protocol.ResetScope) error {
	if scope != protocol.ResetDevice {
		return errors.ErrUnsupported
	}
	if err := p.control(ctx, id, "system_reset"); err != nil {
		return err
	}
	i, err := p.lookup(id)
	if err != nil {
		return err
	}
	i.mu.Lock()
	done := i.done
	i.mu.Unlock()
	if done == nil {
		return errors.New("OpenHarmony VM not running")
	}
	ctx, cancel := context.WithTimeout(ctx, p.cfg.BootTimeout)
	defer cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Second):
	}
	if err := p.waitBoot(ctx, i, done); err != nil {
		return fmt.Errorf("OpenHarmony boot after reset: %w", err)
	}
	return nil
}

// Only the ephemeral QEMU guest may be adjusted, through its scoped HDC transport.
func syncQEMUClock(ctx context.Context, h HDC) error {
	now := time.Now().UTC()
	out, err := h.Run(ctx, "shell", "date", "-u", "-s", "@"+strconv.FormatInt(now.Unix(), 10))
	// Guest shell errors may be reported on stdout with a successful HDC exit.
	msg := strings.ToLower(string(out))
	if err == nil && !strings.Contains(msg, "date:") && !strings.Contains(msg, "usage:") && !strings.Contains(msg, "error:") {
		return nil
	}
	_, err = h.Run(ctx, "shell", "date", "-u", time.Now().UTC().Format("010215042006.05"))
	return err
}

func (p *OpenHarmonyQEMUProvider) VerifyRestoreBarrier(ctx context.Context, id string) (r providers.BarrierReport, err error) {
	defer func() {
		if err != nil {
			r.FailureReason = err.Error()
		}
	}()
	h, err := p.HDC(id)
	if err != nil {
		return r, err
	}
	i, err := p.lookup(id)
	if err != nil {
		return r, err
	}
	i.mu.Lock()
	r.Continued, i.continued = i.continued, false
	i.mu.Unlock()
	r.ClockSkewMS, _, _, err = measureGuestClockSkew(ctx, h)
	if err != nil {
		return r, err
	}
	r.ChannelOK = true
	if checkClockSkew(r.ClockSkewMS) != nil {
		syncErr := syncQEMUClock(ctx, h)
		r.ClockSkewMS, _, _, err = measureGuestClockSkew(ctx, h)
		if err != nil {
			return r, errors.Join(err, syncErr)
		}
		if err := checkClockSkew(r.ClockSkewMS); err != nil {
			return r, errors.Join(err, syncErr)
		}
	}
	keepAwake(ctx, h, p.cfg.Width, p.cfg.Height)
	if p.cfg.VerifyGuest != nil {
		r.NetworkResetOK, r.GraphicsCanaryOK, err = p.cfg.VerifyGuest(ctx, h)
	} else {
		// A fresh param read traverses the loopback-only TCP guest forward.
		r.NetworkResetOK = booted(ctx, h)
		if r.NetworkResetOK {
			start := time.Now()
			err = p.graphicsCanary(ctx, id)
			r.GraphicsCanaryOK = err == nil
			if err == nil && time.Since(start) > time.Second {
				// The guest drew its first picture only now, so the swipe
				// above had no lock screen to land on.
				keepAwake(ctx, h, p.cfg.Width, p.cfg.Height)
			}
		}
	}
	if err == nil && (!r.NetworkResetOK || !r.GraphicsCanaryOK) {
		err = errors.New("OpenHarmony network or graphics probe failed")
	}
	return r, err
}

var screenLocked = regexp.MustCompile(`screenLocked\s+(true|false)`)

// keepAwake dismisses the lock screen and keeps the display on. The
// OpenHarmony images boot to a swipe lock screen, which turns the display off
// after 10 seconds without input. Then screendumps are black, and taps only
// wake the screen or land on the lock screen. The override must come before
// the wakeup, which restarts the screen-off timer, and the lock screen
// replaces it with its own while it shows, so repeat until both hold. Images
// without power-shell or a PIN lock keep their state, and the graphics canary
// or the next action shows it.
func keepAwake(ctx context.Context, h HDC, width, height int) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	forever := strconv.Itoa(math.MaxInt32)
	lockScreen := func() (locked, known bool) {
		out, _ := h.Run(ctx, "shell", "hidumper", "-s", "3704", "-a", "-all")
		m := screenLocked.FindSubmatch(out)
		return m != nil && string(m[1]) == "true", m != nil
	}
	pause := func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	for {
		_, _ = h.Run(ctx, "shell", "power-shell", "timeout", "-o", forever)
		_, _ = h.Run(ctx, "shell", "power-shell", "wakeup")
		locked, known := lockScreen()
		if locked {
			// Swipe up from the bottom edge, as a person unlocks the device.
			// Right after boot the lock screen does not react yet, so look
			// for the effect only briefly before the next swipe.
			w := strconv.Itoa(width / 2)
			_, _ = h.Run(ctx, "shell", "uitest", "uiInput", "swipe", w, strconv.Itoa(height*9/10), w, strconv.Itoa(height/5), "2500")
			for until := time.Now().Add(700 * time.Millisecond); locked && time.Now().Before(until) && pause(50*time.Millisecond); {
				locked, known = lockScreen()
			}
			if locked {
				continue
			}
			// The lock screen has replaced the override with its own.
			_, _ = h.Run(ctx, "shell", "power-shell", "timeout", "-o", forever)
			_, _ = h.Run(ctx, "shell", "power-shell", "wakeup")
		}
		power, err := h.Run(ctx, "shell", "hidumper", "-s", "3301", "-a", "-a")
		if err != nil || !known || !locked && bytes.Contains(power, []byte("OverrideTimeout="+forever+"ms")) || !pause(200*time.Millisecond) {
			return
		}
	}
}

// graphicsCanary requires a screendump that decodes and is not a single
// color. A static launcher or lock screen passes.
func (p *OpenHarmonyQEMUProvider) graphicsCanary(ctx context.Context, id string) error {
	deadline := time.Now().Add(p.graphicsWait)
	for {
		frame, err := p.ScreendumpPNG(ctx, id)
		if err != nil {
			return fmt.Errorf("graphics canary: %w", err)
		}
		err = frameDetail(frame)
		if err == nil || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// frameDetail rejects a frame that does not decode or has only one color.
func frameDetail(data []byte) error {
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("graphics canary: screendump is not a PNG: %w", err)
	}
	b := img.Bounds()
	if b.Empty() {
		return errors.New("graphics canary: empty screendump")
	}
	first := color.NRGBA64Model.Convert(img.At(b.Min.X, b.Min.Y))
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if color.NRGBA64Model.Convert(img.At(x, y)) != first {
				return nil
			}
		}
	}
	c := first.(color.NRGBA64)
	return fmt.Errorf("graphics canary: the %dx%d screen is a single color (#%02x%02x%02x): the display may be off or nothing has been drawn",
		b.Dx(), b.Dy(), c.R>>8, c.G>>8, c.B>>8)
}

func (p *OpenHarmonyQEMUProvider) Destroy(ctx context.Context, id string) error {
	i, err := p.lookup(id)
	if err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.destroyed {
		return nil
	}
	i.destroyed = true
	if i.cmd != nil {
		step, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, _ = tconn(step, i.hdc, true)
		i.stopServer()
		cancel()
		select {
		case <-i.done:
		default:
			step, cancel = context.WithTimeout(ctx, 2*time.Second)
			if _, err = i.execute(step, "quit"); err != nil {
				_ = i.cmd.Process.Signal(os.Interrupt)
			}
			select {
			case <-i.done:
			case <-step.Done():
				i.cmd.Process.Kill()
				<-i.done
			}
			cancel()
		}
	}
	if i.qmp != nil {
		i.qmp.Close()
	}
	err = i.cleanup()
	p.mu.Lock()
	delete(p.instances, id)
	p.mu.Unlock()
	return err
}

func (p *OpenHarmonyQEMUProvider) SaveSnapshot(ctx context.Context, id, dir string, opts providers.SnapshotSaveOptions) (out providers.SnapshotArtifact, err error) {
	i, err := p.lookup(id)
	if err != nil {
		return out, err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.destroyed {
		return out, errors.New("OpenHarmony VM destroyed")
	}
	metadata := map[string]string{}
	if i.cmd != nil {
		i.hdc.syncGuest(ctx)
		if _, err = i.execute(ctx, "stop"); err != nil {
			return out, err
		}
		defer func() {
			resume, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, e := i.execute(resume, "cont")
			err = errors.Join(err, e)
		}()
		if !opts.DiskOnly {
			saved, err := p.saveMemory(ctx, i, dir)
			if err != nil {
				return out, err
			}
			maps.Copy(metadata, saved)
		}
	}
	for _, name := range []string{"updater.qcow2", "userdata.qcow2"} {
		if err = storage.CloneSnapshotDisk(ctx, storage.NewDriver(), p.cfg.QEMUImg, filepath.Join(i.dir, name), filepath.Join(dir, name)); err != nil {
			return out, err
		}
	}
	metadata["kernel"] = i.images.Kernel
	return providers.SnapshotArtifact{Provider: p.Name(), Target: protocol.TargetHarmonyOS, Portable: true, Metadata: metadata}, nil
}

// saveMemory saves the state of the stopped guest. Call it with i.mu held.
func (p *OpenHarmonyQEMUProvider) saveMemory(ctx context.Context, i *ohosInstance, dir string) (metadata map[string]string, err error) {
	bin := p.cfg.QEMU
	if bin == "" {
		bin = i.images.QEMU
	}
	args, _, err := p.args(ctx, i, qemu.DisplayOption(ctx, bin))
	if err != nil {
		return nil, err
	}
	err = i.withQMP(ctx, func(c *qemu.QMPClient) error {
		metadata, err = c.TrySaveMemory(ctx, dir, p.cfg.MemoryMiB, func() (string, error) { return i.memoryKey(ctx, bin, args) })
		return err
	})
	return metadata, err
}
