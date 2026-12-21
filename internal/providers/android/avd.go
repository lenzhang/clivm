// Package android owns one headless AVD process per configured console port.
package android

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	device "clivm/internal/adapters/android"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/storage"
)

var ErrNonEmulatorSerialRefused = device.ErrNonEmulatorSerialRefused

func ValidateEmulatorSerial(serial string) error { return device.ValidateEmulatorSerial(serial) }

var avdName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func EmulatorArgs(name string, port int) ([]string, error) {
	return EmulatorArgsWithSnapshot(name, port, "")
}

func EmulatorArgsWithSnapshot(name string, port int, snapshot string) ([]string, error) {
	return EmulatorArgsForInstance(name, port, snapshot, false)
}

func EmulatorArgsForInstance(name string, port int, snapshot string, readOnly bool) ([]string, error) {
	return EmulatorCommand(name, port, EmulatorOptions{Snapshot: snapshot, ReadOnly: readOnly})
}

type Provider struct {
	Snapshot string
	// GPU is the -gpu mode, DefaultGPU when empty (CLIVM_ANDROID_GPU).
	GPU string
	// ExtraArgs follow the emulator options CLIVM sets
	// (CLIVM_ANDROID_EMULATOR_ARGS).
	ExtraArgs []string
	// envErr reports a CLIVM_ANDROID_EMULATOR_ARGS value that does not parse.
	envErr error
	// readyWait bounds how long the restore barrier waits for boot.
	readyWait time.Duration
	warmBoot  bool
	readOnly  bool
	mu        sync.Mutex
	name      string
	port      int
	// ports assigns a console port in Create and takes it back in Destroy.
	// A nil pool keeps the fixed port from NewProvider.
	ports *PortPool
	id    string
	// dir holds this instance's emulator.log. Destroy removes it.
	dir     string
	adapter *device.Adapter
	emu     *emulator
}

var _ providers.RuntimeProvider = (*Provider)(nil)

func NewProvider(name string, port int) *Provider {
	return newProvider(name, port, nil)
}

// NewProviderWithPorts creates a provider whose console port is chosen when
// an instance is created and recycled when it is destroyed. Construction
// itself has no side effects, so provider selection can probe it freely.
func NewProviderWithPorts(name string, ports *PortPool) *Provider {
	return newProvider(name, 0, ports)
}

func newProvider(name string, port int, ports *PortPool) *Provider {
	r := &Provider{name: name, port: port, ports: ports, Snapshot: os.Getenv("CLIVM_ANDROID_SNAPSHOT"), GPU: strings.TrimSpace(os.Getenv("CLIVM_ANDROID_GPU")), readyWait: 180 * time.Second}
	var err error
	if r.ExtraArgs, err = providers.SplitArgs(os.Getenv("CLIVM_ANDROID_EMULATOR_ARGS")); err != nil {
		r.envErr = fmt.Errorf("CLIVM_ANDROID_EMULATOR_ARGS: %w", err)
	}
	return r
}

// PortPool hands out even Android emulator console ports in 5554..5682 and
// takes them back when an instance ends. Each instance also uses port+1 for
// adb, so both ports must be free on loopback.
type PortPool struct {
	mu    sync.Mutex
	base  int
	used  map[int]bool
	check func(port int) bool
}

func NewPortPool(base int) *PortPool {
	if base < 5554 || base > 5682 {
		base = 5554
	}
	if base%2 != 0 {
		base++
	}
	return &PortPool{base: base, check: portAvailable}
}

func portAvailable(port int) bool {
	for _, candidate := range []int{port, port + 1} {
		ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", candidate))
		if err != nil {
			return false
		}
		ln.Close()
	}
	return true
}

func (p *PortPool) acquire() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for port := p.base; port <= 5682; port += 2 {
		if p.used[port] {
			continue
		}
		if p.check != nil && !p.check(port) {
			continue
		}
		if p.used == nil {
			p.used = make(map[int]bool)
		}
		p.used[port] = true
		return port, nil
	}
	return 0, errors.New("no free Android emulator console port in 5554..5682")
}

func (p *PortPool) release(port int) {
	p.mu.Lock()
	delete(p.used, port)
	p.mu.Unlock()
}

// releasePortLocked returns a pooled port. Hold r.mu.
func (r *Provider) releasePortLocked() {
	if r.ports != nil && r.port != 0 {
		r.ports.release(r.port)
		r.port = 0
	}
}

func (r *Provider) emulatorArgs() ([]string, error) {
	if r.envErr != nil {
		return nil, r.envErr
	}
	return EmulatorCommand(r.name, r.port, EmulatorOptions{Snapshot: r.Snapshot, ReadOnly: r.readOnly, GPU: r.GPU, ExtraArgs: r.ExtraArgs})
}

func (*Provider) Name() string { return "android-avd" }

func (*Provider) SupportedTargets() []p.TargetOS { return []p.TargetOS{p.TargetAndroid} }

func (*Provider) ExecutionKind() p.ExecutionKind { return p.ExecEmulator }

func (*Provider) LifecycleCapabilities() p.LifecycleCapabilities {
	return p.LifecycleCapabilities{ColdBoot: p.CapAvailable, PauseResume: p.CapAvailable, DiskClone: p.CapUnsupported, SaveRestore: p.CapConditional, ConcurrentMemoryFork: p.CapUnsupported}
}

func (r *Provider) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.id != "" || s.InstanceID == "" {
		return nil, errors.New("missing ID or AVD already allocated")
	}
	if r.ports != nil {
		port, err := r.ports.acquire()
		if err != nil {
			return nil, err
		}
		r.port = port
	}
	created := false
	defer func() {
		if !created {
			r.releasePortLocked()
		}
	}()
	if _, err := r.emulatorArgs(); err != nil {
		return nil, err
	}
	serial := fmt.Sprintf("emulator-%d", r.port)
	a, err := device.NewAdapter(serial, s.Recipe.AppID)
	if err != nil {
		return nil, err
	}
	work := s.WorkDir
	if work == "" {
		work = storage.ResolveTierConfig().EphemeralRoot
	}
	if err := os.MkdirAll(work, 0700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(work, "android-"+strconv.Itoa(r.port)+"-")
	if err != nil {
		return nil, err
	}
	if s.CheckpointPath != "" {
		tag, err := r.restoreSnapshot(ctx, s.CheckpointPath)
		if err != nil {
			os.RemoveAll(dir)
			return nil, err
		}
		r.Snapshot, r.readOnly = tag, true
	}
	r.id, r.dir = s.InstanceID, dir
	a.AutoInject = s.Recipe.AutoInject
	r.adapter = a
	created = true
	return &providers.InstanceHandle{InstanceID: r.id, Target: p.TargetAndroid, ProviderName: r.Name(), Execution: r.ExecutionKind(), ControlEndpoint: serial, WorkDir: dir}, nil
}

func (r *Provider) Adapter(id string) (*device.Adapter, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.id != id || r.adapter == nil {
		return nil, errors.New("unknown AVD")
	}
	return r.adapter, nil
}

func (r *Provider) Start(ctx context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.id != id || r.adapter == nil {
		return errors.New("unknown AVD")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.emu != nil {
		select {
		case <-r.emu.done:
			r.emu.out.Close()
			r.emu = nil
		default:
			return errors.New("AVD already started")
		}
	}
	args, err := r.emulatorArgs()
	if err != nil {
		return err
	}
	bin, root, err := device.LookupSDKToolRoot("emulator", "emulator")
	if err != nil {
		return err
	}
	out, err := newOutputLog(filepath.Join(r.dir, "emulator.log"))
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, args...)
	if root != "" && os.Getenv("ANDROID_SDK_ROOT") == "" && os.Getenv("ANDROID_HOME") == "" {
		// Without these variables the emulator guesses its SDK from its
		// resolved path. That fails with "Cannot find AVD system path"
		// when the SDK's emulator directory links to another volume.
		cmd.Env = append(os.Environ(), "ANDROID_SDK_ROOT="+root)
	}
	cmd.Stdout, cmd.Stderr = out, out
	// A helper process that inherits the pipe must not hold up Wait.
	cmd.WaitDelay = 2 * time.Second
	if err = cmd.Start(); err != nil {
		out.Close()
		return fmt.Errorf("start emulator: %w", err)
	}
	emu := &emulator{cmd: cmd, out: out, done: make(chan struct{})}
	r.emu = emu
	r.warmBoot = r.Snapshot != ""
	go func() {
		emu.err = cmd.Wait()
		close(emu.done)
	}()
	return nil
}

func (r *Provider) SaveWarmSnapshot(ctx context.Context, id, snapshotName string) error {
	a, err := r.Adapter(id)
	if err != nil {
		return err
	}
	return a.SaveWarmSnapshot(ctx, snapshotName)
}

func (r *Provider) Pause(ctx context.Context, id string) error {
	a, err := r.Adapter(id)
	if err != nil {
		return err
	}
	return a.Power(ctx, false)
}

func (r *Provider) Resume(ctx context.Context, id string) error {
	a, err := r.Adapter(id)
	if err != nil {
		return err
	}
	return a.Power(ctx, true)
}

func (r *Provider) Reset(ctx context.Context, id string, scope p.ResetScope) error {
	a, err := r.Adapter(id)
	if err != nil {
		return err
	}
	switch scope {
	case p.ResetProcess:
		err = a.StopApp(ctx, a.Package)
	case p.ResetAppData:
		err = a.ClearApp(ctx)
	default:
		return errors.ErrUnsupported
	}
	if err == nil {
		_, err = a.LaunchApp(ctx, a.Package)
	}
	return err
}

func (r *Provider) VerifyRestoreBarrier(ctx context.Context, id string) (providers.BarrierReport, error) {
	var b providers.BarrierReport
	a, err := r.Adapter(id)
	if err != nil {
		return b, err
	}
	r.mu.Lock()
	emu, warm, wait := r.emu, r.warmBoot, r.readyWait
	r.mu.Unlock()
	if emu == nil {
		return b, errors.New("AVD not started")
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var w bootWait
	for {
		select {
		case <-emu.done:
			return b, emu.exitError()
		default:
		}
		w.probes++
		step := stepDevice
		ready, err := a.BootStatus(ctx)
		if err == nil {
			step = stepBoot
		}
		if err == nil && ready {
			step = stepPackages
			ready, err = a.PackageReady(ctx)
		}
		if errors.Is(err, ErrNonEmulatorSerialRefused) {
			return b, err
		}
		if ready && err == nil {
			break
		}
		// A probe cut short by the deadline says nothing about the device.
		if ctx.Err() == nil {
			// An error from an earlier step, such as "device offline"
			// while the guest kernel starts, does not explain this one.
			if step != w.step {
				w.lastErr = nil
			}
			w.step = step
			if err != nil {
				w.lastErr = err
			}
		}
		select {
		case <-ctx.Done():
			return b, w.timeout(a.Serial, emu, time.Since(start), ctx.Err())
		case <-emu.done:
			return b, emu.exitError()
		case <-time.After(250 * time.Millisecond):
		}
	}
	b.ChannelOK = true
	if b.ClockSkewMS, err = clockSkew(ctx, a); err != nil {
		return b, err
	}
	// Discard any restored app sockets before the daemon launches the target.
	if warm && a.Package != "" {
		if err := a.StopApp(ctx, a.Package); err != nil {
			return b, err
		}
	}
	r.mu.Lock()
	if r.emu == emu {
		r.warmBoot = false
	}
	r.mu.Unlock()
	b.NetworkResetOK = true
	_, err = a.CaptureFrame(ctx, 0)
	b.GraphicsCanaryOK = err == nil
	return b, err
}

// clockSkew measures the guest clock again after two seconds when the first
// reading is within a second of the daemon's 1000 ms limit. The emulator sets
// the guest clock from a whole-second RTC at boot and again after a snapshot
// load, so a reading taken just before an adjustment can be off.
func clockSkew(ctx context.Context, a *device.Adapter) (int64, error) {
	skew, err := a.ClockSkew(ctx)
	if err != nil || max(skew, -skew) <= 1000 || max(skew, -skew) > 2000 {
		return skew, err
	}
	select {
	case <-ctx.Done():
		return skew, nil
	case <-time.After(2 * time.Second):
	}
	return a.ClockSkew(ctx)
}

func (*Provider) FocusNativeWindow(context.Context, string) error { return errors.ErrUnsupported }

// Give the emulator time to release its AVD locks before forcing exit.
func (r *Provider) shutdown(ctx context.Context) error {
	select {
	case <-r.emu.done:
		return nil
	default:
	}
	grace, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if r.adapter.Shutdown(grace) == nil {
		select {
		case <-r.emu.done:
			return nil
		case <-grace.Done():
		}
	}
	if err := r.emu.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	<-r.emu.done
	return nil
}

func (r *Provider) Destroy(ctx context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id != r.id || r.adapter == nil {
		return errors.New("unknown AVD")
	}
	r.adapter.CloseAppBridge(ctx)
	r.adapter.DisableFastUI(ctx)
	if r.emu != nil {
		if err := r.shutdown(ctx); err != nil {
			return err
		}
		r.emu.out.Close()
	}
	if r.readOnly {
		r.Snapshot = os.Getenv("CLIVM_ANDROID_SNAPSHOT")
		r.readOnly = false
	}
	err := os.RemoveAll(r.dir)
	r.id, r.dir = "", ""
	r.emu = nil
	r.adapter = nil
	r.releasePortLocked()
	return err
}

type androidSnapshot struct {
	AVDName     string `json:"avd_name"`
	SnapshotTag string `json:"snapshot_tag"`
}

func sanitizeAVDSnapshotTag(name string) string {
	return "clivm_" + regexp.MustCompile(`[^a-zA-Z0-9_.-]`).ReplaceAllString(name, "_")
}

func (r *Provider) tagDir(tag string) (string, error) {
	home := os.Getenv("ANDROID_AVD_HOME")
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(user, ".android", "avd")
	}
	return filepath.Join(home, r.name+".avd", "snapshots", tag), nil
}

func (r *Provider) SaveSnapshot(ctx context.Context, id, dir string, opts providers.SnapshotSaveOptions) (providers.SnapshotArtifact, error) {
	out := providers.SnapshotArtifact{Provider: r.Name(), Target: p.TargetAndroid}
	tag := sanitizeAVDSnapshotTag(opts.Name)
	if err := r.SaveWarmSnapshot(ctx, id, tag); err != nil {
		return out, err
	}
	path, err := r.tagDir(tag)
	if err != nil {
		return out, err
	}
	if _, err = os.Stat(path); err == nil {
		if _, err = storage.NewDriver().CloneDir(ctx, path, filepath.Join(dir, "avd_snapshot")); err != nil {
			return out, err
		}
		out.Portable = true
	} else if !os.IsNotExist(err) {
		return out, err
	}
	b, err := json.Marshal(androidSnapshot{r.name, tag})
	if err != nil {
		return out, err
	}
	return out, os.WriteFile(filepath.Join(dir, "android_snapshot.json"), b, 0600)
}

// Concurrent restores of an imported snapshot must not observe a half-copied tag.
var tagMu sync.Mutex

func (r *Provider) restoreSnapshot(ctx context.Context, dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "android_snapshot.json"))
	if err != nil {
		return "", err
	}
	var meta androidSnapshot
	if err = json.Unmarshal(b, &meta); err != nil {
		return "", err
	}
	tag := meta.SnapshotTag
	if !avdName.MatchString(tag) || !avdName.MatchString(meta.AVDName) {
		return "", errors.New("invalid snapshot tag or AVD name")
	}
	path, err := r.tagDir(tag)
	if err != nil {
		return "", err
	}
	tagMu.Lock()
	defer tagMu.Unlock()
	if st, err := os.Lstat(path); err == nil {
		if !st.IsDir() {
			return "", errors.New("invalid AVD snapshot directory")
		}
		return tag, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	src := filepath.Join(dir, "avd_snapshot")
	if _, err = os.Stat(src); os.IsNotExist(err) {
		return tag, nil
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	_, err = storage.NewDriver().CloneDir(ctx, src, path)
	return tag, err
}
