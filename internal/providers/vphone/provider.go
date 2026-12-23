// Package vphone runs virtual iPhones with vphone-cli: the real iOS on Apple's
// Hypervisor framework, which takes device builds of an app. Sessions are
// copies of one template with an identity of their own, so that several equal
// phones can run at once.
package vphone

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters/apple"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

// Name is what clivm up --provider takes.
const Name = "vphone"

const (
	// A machine boots in about 15 seconds. Several at once, or a busy host,
	// take longer.
	defaultBootTimeout = 4 * time.Minute
	commandTimeout     = 2 * time.Minute
	defaultCPUs        = 4
	defaultMemoryMiB   = 6144
)

type Config struct {
	// Binary is vphone-cli in its VPhone.bundle.
	Binary string
	// Dir has the machines, the template among them, apart from those of the
	// user's own vphone.
	Dir string
	// Template is the ID of the template that sessions are copies of.
	Template        string
	CPUs, MemoryMiB int
	// Max is how many phones may run at once. 0 derives it from this Mac.
	Max         int
	BootTimeout time.Duration
}

type Provider struct {
	Config

	mu     sync.Mutex
	phones map[string]*phone
	swept  bool
	// boots limits how many phones boot at once. A booting phone keeps all
	// of its processors busy, and half of the Mac's are for its user.
	boots chan struct{}
}

var (
	_ providers.RuntimeProvider  = (*Provider)(nil)
	_ providers.Availability     = (*Provider)(nil)
	_ providers.OptIn            = (*Provider)(nil)
	_ providers.ResetScoper      = (*Provider)(nil)
	_ providers.SnapshotProvider = (*Provider)(nil)
)

func New(cfg Config) *Provider {
	cfg.CPUs = cmp.Or(cfg.CPUs, defaultCPUs)
	cfg.MemoryMiB = cmp.Or(cfg.MemoryMiB, defaultMemoryMiB)
	cfg.BootTimeout = cmp.Or(cfg.BootTimeout, defaultBootTimeout)
	return &Provider{Config: cfg, phones: map[string]*phone{}, boots: make(chan struct{}, max(1, runtime.NumCPU()/2/cfg.CPUs))}
}

func (*Provider) Name() string                   { return Name }
func (*Provider) SupportedTargets() []p.TargetOS { return []p.TargetOS{p.TargetIOS} }
func (*Provider) ExecutionKind() p.ExecutionKind { return p.ExecNativeVM }

// OptIn keeps sessions that ask for iOS on the Simulator.
func (*Provider) OptIn() bool { return true }

func (*Provider) LifecycleCapabilities() p.LifecycleCapabilities {
	return p.LifecycleCapabilities{ColdBoot: p.CapAvailable, DiskClone: p.CapAvailable, PauseResume: p.CapAvailable, SaveRestore: p.CapAvailable, ConcurrentMemoryFork: p.CapUnsupported}
}

// Supported tells whether this kind of computer can run a virtual iPhone.
func Supported() bool { return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" }

func (r *Provider) library() string { return filepath.Join(r.Dir, "machines") }

// base names the machine that sessions are copies of. It comes from the
// template of that ID, has been started once and never runs again.
func (r *Provider) base() string { return baseOf(r.Template) }

func baseOf(template string) string { return "clivm-base-" + template }

var errUnsupported = errors.New("virtual iPhones require a Mac with an M2 or newer")

func (r *Provider) installed() error {
	if r.Binary == "" {
		return errors.New("vphone-cli is not installed: unpack VPhone-*.zip of https://github.com/Lakr233/vphone-cli/releases and run clivm setup --target ios --vphone VPhone.bundle")
	}
	if st, err := os.Stat(r.Binary); err != nil {
		return err
	} else if !st.Mode().IsRegular() || st.Mode()&0111 == 0 {
		return fmt.Errorf("%s is not an executable file", r.Binary)
	}
	return nil
}

func (r *Provider) Available() error {
	if !Supported() {
		return errUnsupported
	}
	if err := r.installed(); err != nil {
		return err
	}
	// The path of a socket has room for 103 characters.
	if n := len((&phone{r: r, name: newName()}).socket()); n > 103 {
		return fmt.Errorf("the path of %s is %d characters too long for a virtual iPhone. Name another folder in CLIVM_VPHONE_DIR", r.Dir, n-103)
	}
	if r.Template == "" {
		return errors.New("there is no virtual iPhone yet: run clivm setup --target ios --vphone " + r.Binary)
	}
	if !templateID.MatchString(r.Template) {
		return fmt.Errorf("invalid virtual iPhone template %q", r.Template)
	}
	if _, err := os.Stat(filepath.Join(r.library(), r.base(), "Disk.img")); err != nil {
		return fmt.Errorf("the virtual iPhone's template is gone: %w. Run clivm setup --target ios --vphone %s", err, r.Binary)
	}
	return nil
}

var templateID = regexp.MustCompile(`^[0-9a-f]{4,64}$`)

// Limit is how many phones may run at once.
func (r *Provider) Limit() int {
	if r.Max > 0 {
		return r.Max
	}
	return r.room(hostMemory(), runtime.NumCPU())
}

// room is how many phones leave a Mac usable for whoever sits at it: they get
// half of its memory, and no more processors than it has.
func (r *Provider) room(memory uint64, cpus int) int {
	return max(1, min(int(memory>>21)/r.MemoryMiB, cpus/r.CPUs))
}

// Run runs a command of vphone-cli that ends by itself.
func (r *Provider) run(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := r.command(ctx, args...)
	var out tail
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("vphone-cli %s: %w: %s", strings.Join(args[:min(2, len(args))], " "), cmp.Or(ctx.Err(), err), out.last(600))
	}
	return nil
}

func (r *Provider) command(ctx context.Context, args ...string) *exec.Cmd {
	if args[0] == "vm" {
		args = append(args, "--library-root", r.library())
	}
	cmd := exec.CommandContext(ctx, r.Binary, args...)
	cmd.Dir = r.Dir
	cmd.WaitDelay = 5 * time.Second
	// Settings of the user's own vphone must not reach a session.
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "VPHONE_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "VPHONE_ROOT="+r.Dir)
	return cmd
}

// Machines are named after the daemon that owns them, so that a later one can
// tell which have lost theirs.
var owned = regexp.MustCompile(`^clivm-([0-9]+)-[a-z2-7]{8}$`)

func newName() string {
	return fmt.Sprintf("clivm-%d-%s", os.Getpid(), strings.ToLower(rand.Text()[:8]))
}

// sweep removes the phones of daemons that ended without doing so.
func (r *Provider) sweep(ctx context.Context) {
	entries, _ := os.ReadDir(r.library())
	for _, e := range entries {
		m := owned.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		if pid, err := strconv.Atoi(m[1]); err != nil || pid == os.Getpid() || alive(pid) {
			continue
		}
		(&phone{r: r, name: e.Name()}).remove(ctx)
	}
}

func (r *Provider) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.InstanceID == "" {
		return nil, errors.New("missing instance ID")
	}
	if s.Recipe.ArtifactPath != "" {
		// Better now than after a boot.
		if err := apple.CheckDeviceBuild(ctx, s.Recipe.ArtifactPath); err != nil {
			return nil, err
		}
	}
	i := &phone{r: r, name: newName()}
	source, disk := r.base(), ""
	if s.CheckpointPath != "" {
		saved, err := readSnapshot(s.CheckpointPath)
		if err != nil {
			return nil, err
		}
		source = saved.Machine
		if saved.State != nil {
			source, disk = baseOf(saved.State.Template), filepath.Join(s.CheckpointPath, stateDir)
			if err := saved.State.fits(r); err == nil && !s.Cold {
				i.state, i.from, disk = disk, s.CheckpointPath, ""
			} else if !s.Cold {
				i.note = fmt.Sprintf("the memory in the snapshot was not used: %v. The phone booted from the snapshot's disk", err)
			}
		}
		if _, err := os.Stat(filepath.Join(r.library(), source, "Disk.img")); err != nil {
			return nil, fmt.Errorf("the phone of this snapshot is gone: %w", err)
		}
	}
	r.mu.Lock()
	if r.phones[s.InstanceID] != nil {
		r.mu.Unlock()
		return nil, errors.New("instance exists")
	}
	if n, limit := len(r.phones), r.Limit(); n >= limit {
		r.mu.Unlock()
		return nil, providers.Busy(fmt.Sprintf("%d virtual iPhones are running, which is the limit on this Mac. End one with clivm down, or set CLIVM_VPHONE_MAX before clivmd starts if nobody else needs the Mac", n))
	}
	first := !r.swept
	r.swept = true
	r.phones[s.InstanceID] = i // holds its place while the copy is made
	r.mu.Unlock()
	if first {
		r.sweep(ctx)
	}
	err := r.run(ctx, "vm", "clone", source, i.name, "--new-identity")
	if err == nil {
		err = r.run(ctx, "vm", "config", i.name, "--unlock-at-startup", "on", "--cpu", strconv.Itoa(r.CPUs), "--memory", strconv.Itoa(r.MemoryMiB))
	}
	if err == nil && disk != "" {
		err = i.takeDisk(ctx, disk)
	}
	if err != nil {
		err = errors.Join(err, i.remove(context.WithoutCancel(ctx)))
		r.mu.Lock()
		delete(r.phones, s.InstanceID)
		r.mu.Unlock()
		return nil, err
	}
	i.device = apple.NewPhone(apple.PhoneSocket(i.socket()), s.Recipe.AppID)
	return &providers.InstanceHandle{InstanceID: s.InstanceID, ProviderName: Name, Target: p.TargetIOS, Execution: p.ExecNativeVM, ControlEndpoint: i.socket(), WorkDir: i.dir(), Metadata: map[string]string{"app_id": s.Recipe.AppID, "machine": i.name}}, nil
}

func (r *Provider) phone(id string) (*phone, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if i := r.phones[id]; i != nil {
		return i, nil
	}
	return nil, errors.New("unknown virtual iPhone")
}

func (r *Provider) Adapter(id string) (*apple.Phone, error) {
	i, err := r.phone(id)
	if err != nil {
		return nil, err
	}
	return i.device, nil
}

func (r *Provider) Start(ctx context.Context, id string) error {
	i, err := r.phone(id)
	if err != nil {
		return err
	}
	return i.boot(ctx)
}

// VerifyRestoreBarrier waits for the guest. Boot has already waited for its
// daemon, which sets the clock.
func (r *Provider) VerifyRestoreBarrier(ctx context.Context, id string) (providers.BarrierReport, error) {
	var b providers.BarrierReport
	i, err := r.phone(id)
	if err != nil {
		return b, err
	}
	if i.continued {
		// Before anything else depends on it. A phone that boots cannot tell
		// the time this early.
		if _, err = i.clock(ctx); err != nil {
			return b, i.explain(err)
		}
	}
	if err = i.device.Ready(ctx); err != nil {
		return b, i.explain(err)
	}
	if b.ClockSkewMS, err = i.clock(ctx); err != nil {
		return b, i.explain(err)
	}
	b.ChannelOK, b.NetworkResetOK = true, true
	b.Continued, b.KeepApp, b.StartNote = i.continued, i.continued, i.note
	i.continued, i.note = false, ""
	if b.Continued && i.device.App() != "" && i.device.AppRunning(ctx) {
		// The app starts anew from its saved data, as after a boot.
		if err = i.device.StopApp(ctx, i.device.App()); err != nil {
			return b, i.explain(err)
		}
	}
	if b.Continued && r.twins(i) {
		b.StartNote = "another phone continued from the same saved state. They have the same UDID, and their Secure Enclaves make the same keys. Start them with --cold if that matters"
	}
	_, err = i.device.CaptureFrame(ctx, 0)
	b.GraphicsCanaryOK = err == nil
	return b, err
}

func (r *Provider) Pause(ctx context.Context, id string) error {
	i, err := r.phone(id)
	if err != nil {
		return err
	}
	return i.device.Socket.Send(ctx, map[string]any{"t": "pause"}, nil)
}

func (r *Provider) Resume(ctx context.Context, id string) error {
	i, err := r.phone(id)
	if err != nil {
		return err
	}
	return i.device.Socket.Send(ctx, map[string]any{"t": "resume"}, nil)
}

func (*Provider) ResetScopes() []p.ResetScope {
	return []p.ResetScope{p.ResetProcess, p.ResetAppData}
}

func (r *Provider) Reset(ctx context.Context, id string, scope p.ResetScope) error {
	i, err := r.phone(id)
	if err != nil {
		return err
	}
	switch scope {
	case p.ResetProcess, p.ResetAppData:
	default:
		return fmt.Errorf("a virtual iPhone resets its process or app-data. For a new phone run clivm down and clivm up: %w", errors.ErrUnsupported)
	}
	if err = i.device.StopApp(ctx, i.device.App()); err != nil {
		return err
	}
	if scope == p.ResetAppData {
		if err = i.device.ClearData(ctx); err != nil {
			return err
		}
	}
	_, err = i.device.LaunchApp(ctx, i.device.App())
	return err
}

func (r *Provider) Destroy(ctx context.Context, id string) error {
	i, err := r.phone(id)
	if err != nil {
		return nil // gone already
	}
	if err = i.remove(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.phones, id)
	return nil
}

// A snapshot of a running phone has its state in the snapshot's own folder. One
// without its memory is a machine that never runs, in the same library, because
// only there can vphone-cli copy it and only there does it share its disk with
// the template.
const (
	snapshotFile   = "vphone_snapshot.json"
	snapshotPrefix = "clivm-snap-"
)

var snapshotName = regexp.MustCompile(`^` + snapshotPrefix + `[a-z2-7]{12}$`)

// savedPhone has one of the two.
type savedPhone struct {
	Machine string      `json:"machine,omitempty"`
	State   *savedState `json:"state,omitempty"`
}

func (r *Provider) SaveSnapshot(ctx context.Context, id, dir string, opts providers.SnapshotSaveOptions) (out providers.SnapshotArtifact, err error) {
	i, err := r.phone(id)
	if err != nil {
		return out, err
	}
	out = providers.SnapshotArtifact{Provider: Name, Target: p.TargetIOS}
	if !opts.DiskOnly {
		if err = r.saveState(ctx, i, dir); err == nil {
			out.Metadata = map[string]string{"memory": "saved"}
			return out, nil
		}
		if ctx.Err() != nil {
			return out, i.explain(err)
		}
		log.Printf("Saving a snapshot without the virtual iPhone's memory: %v", err)
	}
	name, err := r.saveDisk(ctx, i, dir)
	if err != nil {
		return providers.SnapshotArtifact{}, err
	}
	out.Metadata = map[string]string{SnapshotKey: name}
	return out, nil
}

// saveDisk shuts the phone down, copies it and boots it again, as its disk and
// the state of its secure enclave must stop at the same moment.
func (r *Provider) saveDisk(ctx context.Context, i *phone, dir string) (string, error) {
	name := snapshotPrefix + strings.ToLower(rand.Text()[:12])
	running := i.device.AppRunning(ctx)
	if err := i.shutdown(ctx); err != nil {
		return "", err
	}
	err := r.run(ctx, "vm", "clone", i.name, name, "--new-identity")
	if err == nil {
		err = writeSnapshot(dir, savedPhone{Machine: name})
	}
	// The session goes on as it was, except that the app starts anew.
	resume := context.WithoutCancel(ctx)
	e := i.boot(resume)
	if e == nil {
		e = i.device.Ready(resume)
	}
	if e == nil && running {
		_, e = i.device.LaunchApp(resume, i.device.App())
	}
	if err = errors.Join(err, e); err != nil {
		return "", errors.Join(err, (&phone{r: r, name: name}).remove(resume))
	}
	return name, nil
}

// SnapshotKey is the metadata of a snapshot that names its machine.
const SnapshotKey = "vphone_machine"

// ReleaseSnapshot deletes the machine of a snapshot that is gone.
func (r *Provider) ReleaseSnapshot(name string) error {
	if !snapshotName.MatchString(name) {
		return errors.New("invalid virtual iPhone snapshot")
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	return (&phone{r: r, name: name}).remove(ctx)
}
