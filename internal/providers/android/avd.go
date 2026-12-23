// Package android owns one headless AVD process per configured console port.
package android

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
	// GPU is the -gpu mode (CLIVM_ANDROID_GPU). Empty means DefaultGPU.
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
	// saved describes the snapshot this instance continues. It is nil for
	// one that CLIVM did not save.
	saved *androidSnapshot
	// bootInstead accepts a boot if the snapshot does not load, and
	// startNote then tells why.
	bootInstead bool
	startNote   string
	mu          sync.Mutex
	name        string
	port        int
	grpcPort    int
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

func freePort() (int, error) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func (r *Provider) emulatorArgs() ([]string, error) {
	if r.envErr != nil {
		return nil, r.envErr
	}
	gpu := r.GPU
	if r.Snapshot != "" {
		// The emulator refuses a snapshot that another renderer saved.
		if path, err := r.tagDir(r.Snapshot); err == nil {
			gpu = cmp.Or(savedGPU(path), gpu)
		}
	}
	return EmulatorCommand(r.name, r.port, EmulatorOptions{Snapshot: r.Snapshot, ReadOnly: r.readOnly, GPU: gpu, GRPCPort: r.grpcPort, ExtraArgs: r.ExtraArgs})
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
		if s.Cold {
			os.RemoveAll(dir)
			return nil, errors.New("an Android snapshot holds a running guest and cannot boot: leave out --cold, or start without --snapshot")
		}
		saved, err := r.restoreSnapshot(ctx, s.CheckpointPath)
		switch {
		case err == nil:
			r.Snapshot, r.readOnly, r.saved = saved.SnapshotTag, true, saved
		case s.BootInstead && ctx.Err() == nil:
			r.startNote = "the emulator cannot load the saved guest: " + err.Error()
		default:
			os.RemoveAll(dir)
			return nil, err
		}
		r.bootInstead = s.BootInstead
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
	if port, err := freePort(); err == nil {
		r.grpcPort = port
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
	r.adapter.SetLiveEndpoint(r.grpcPort)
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
	emu, warm, wait, saved := r.emu, r.warmBoot, r.readyWait, r.saved
	name, bootInstead := r.Snapshot, r.bootInstead
	b.StartNote = r.startNote
	r.mu.Unlock()
	if emu == nil {
		return b, errors.New("AVD not started")
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	// The emulator boots if it cannot load the snapshot. That guest lacks
	// what the snapshot held, so it does only where a boot does too.
	booted := func(reason string) error {
		if !bootInstead {
			return fmt.Errorf("the emulator did not load snapshot %s but booted, without what the snapshot holds: %s", name, reason)
		}
		warm, b.StartNote = false, fmt.Sprintf("the emulator did not load snapshot %s: %s", name, reason)
		return nil
	}
	var w bootWait
	pause := 250 * time.Millisecond
	if warm {
		pause = 50 * time.Millisecond // it is up within seconds
	}
	for {
		select {
		case <-emu.done:
			return b, emu.exitError()
		default:
		}
		if warm {
			if reason := emu.out.snapshotRefused(); reason != "" {
				if err := booted(reason); err != nil {
					return b, err
				}
			}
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
		case <-time.After(pause):
		}
	}
	b.ChannelOK = true
	if warm && saved != nil && saved.BootID != "" {
		// The same kernel runs on only if the memory was loaded.
		id, err := a.BootID(ctx)
		if err != nil {
			return b, err
		}
		if id != saved.BootID {
			// The emulator may have told why since the last look.
			if err := booted(cmp.Or(emu.out.snapshotRefused(), "another kernel runs than the one saved")); err != nil {
				return b, err
			}
		}
	}
	b.Continued, b.KeepApp = warm, warm // ended below
	if warm {
		b.ClockSkewMS, err = catchUp(ctx, a)
	} else {
		b.ClockSkewMS, err = clockSkew(ctx, a)
	}
	if err != nil {
		return b, err
	}
	// Discard any restored app sockets before the daemon launches the target.
	if warm && a.Package != "" {
		if err := a.StopApp(ctx, a.Package); err != nil {
			return b, err
		}
	}
	// A late system process is no reason to refuse the guest.
	calm, done := context.WithTimeout(ctx, 10*time.Second)
	if err := a.AnswerHangs(calm); err != nil {
		log.Printf("Android guest %s: %v", a.Serial, err)
	}
	done()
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

// catchUp sets the clock of a guest that goes on from its saved memory. It
// still shows the time of the save, and the emulator corrects that only some
// seconds later. That is also what is left if the guest refuses the command.
func catchUp(ctx context.Context, a *device.Adapter) (int64, error) {
	skew, err := a.ClockSkew(ctx)
	if err != nil || max(skew, -skew) <= 1000 {
		return skew, err
	}
	_ = a.SetClock(ctx)
	for wait := time.Now().Add(clockWait); ; {
		skew, err = a.ClockSkew(ctx)
		if err != nil || max(skew, -skew) <= 1000 || time.Now().After(wait) {
			return skew, err
		}
		select {
		case <-ctx.Done():
			return skew, nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// clockWait bounds the wait for the emulator to correct the guest's clock.
var clockWait = 20 * time.Second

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
	r.saved, r.bootInstead, r.startNote = nil, false, ""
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
	// SnapshotID identifies the archived tag directory so a restore does not
	// reuse a stale local tag with the same name.
	SnapshotID string `json:"snapshot_id,omitempty"`
	// BootID is the running kernel's. A guest that continues still has it.
	BootID string `json:"boot_id,omitempty"`
	// AVDStamp changes with the AVD's settings and its system image.
	AVDStamp string `json:"avd_stamp,omitempty"`
}

const snapshotIDFile = ".clivm_snapshot_id"

func sanitizeAVDSnapshotTag(name string) string {
	return "clivm_" + regexp.MustCompile(`[^a-zA-Z0-9_.-]`).ReplaceAllString(name, "_")
}

// AVDHome returns the directory that holds AVD .ini files and .avd
// directories, matching the Android tools' environment variables.
func AVDHome(home string) string {
	user := firstNonEmpty(os.Getenv("ANDROID_USER_HOME"), filepath.Join(firstNonEmpty(os.Getenv("ANDROID_SDK_HOME"), home), ".android"))
	return firstNonEmpty(os.Getenv("ANDROID_AVD_HOME"), filepath.Join(firstNonEmpty(os.Getenv("ANDROID_EMULATOR_HOME"), user), "avd"))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// ResolveAVDPath returns the AVD data directory named by the .ini path= line,
// or the default <avd-home>/<name>.avd directory. It returns "" when neither
// exists.
func ResolveAVDPath(home, name string) string {
	if !avdName.MatchString(name) {
		return ""
	}
	dir := AVDHome(home)
	ini := filepath.Join(dir, name+".ini")
	// AVDs created with a custom data directory point to it in their .ini.
	if data, err := os.ReadFile(ini); err == nil {
		for line := range strings.Lines(string(data)) {
			if path, ok := strings.CutPrefix(strings.TrimSpace(line), "path="); ok && filepath.IsAbs(path) {
				return path
			}
		}
	}
	path := filepath.Join(dir, name+".avd")
	if st, err := os.Stat(path); err == nil && st.IsDir() {
		return path
	}
	return ""
}

func (r *Provider) tagDir(tag string) (string, error) {
	if !avdName.MatchString(tag) {
		return "", errors.New("invalid snapshot tag")
	}
	home, _ := os.UserHomeDir()
	dir := ResolveAVDPath(home, r.name)
	if dir == "" {
		return "", fmt.Errorf("AVD %q: cannot find its directory; check ANDROID_AVD_HOME and the AVD .ini path", r.name)
	}
	return filepath.Join(dir, "snapshots", tag), nil
}

func newSnapshotID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func readSnapshotID(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, snapshotIDFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (r *Provider) SaveSnapshot(ctx context.Context, id, dir string, opts providers.SnapshotSaveOptions) (providers.SnapshotArtifact, error) {
	out := providers.SnapshotArtifact{Provider: r.Name(), Target: p.TargetAndroid}
	tag := sanitizeAVDSnapshotTag(opts.Name)
	a, err := r.Adapter(id)
	if err != nil {
		return out, err
	}
	r.mu.Lock()
	readOnly := r.readOnly
	r.mu.Unlock()
	if readOnly {
		// The emulator keeps the disk's part of a snapshot in the AVD, which
		// this session does not write to.
		return out, errors.New("this session goes on from a saved guest on its own copy of the AVD's disk, which the emulator cannot save: start with clivm up --cold, prepare the app there and save that session")
	}
	path, err := r.tagDir(tag)
	if err != nil {
		return out, err
	}
	avd := filepath.Dir(filepath.Dir(path))
	if err = loadsSnapshots(avd); err != nil {
		return out, err
	}
	// Every guest that goes on from here would show such a dialog.
	if err = a.AnswerHangs(ctx); err != nil {
		return out, fmt.Errorf("a snapshot would keep this: %w. Close it or restart the session, then save again", err)
	}
	bootID, err := a.BootID(ctx)
	if err != nil {
		return out, fmt.Errorf("identify the running guest: %w", err)
	}
	if err = a.SaveWarmSnapshot(ctx, tag); err != nil {
		return out, err
	}
	// The store keeps the portable copy; the AVD tag holds a RAM-sized
	// directory that must not accumulate in the shared AVD home.
	defer os.RemoveAll(path)
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, fmt.Errorf("AVD snapshot directory %s was not created", path)
		}
		return out, err
	}
	if !st.IsDir() {
		return out, errors.New("invalid AVD snapshot directory")
	}
	archived := filepath.Join(dir, "avd_snapshot")
	if _, err = storage.NewDriver().CloneDir(ctx, path, archived); err != nil {
		return out, err
	}
	out.Portable = true
	snapshotID, err := newSnapshotID()
	if err != nil {
		return out, err
	}
	if err = os.WriteFile(filepath.Join(archived, snapshotIDFile), []byte(snapshotID), 0600); err != nil {
		return out, err
	}
	out.Metadata = map[string]string{"memory": "saved"}
	b, err := json.Marshal(androidSnapshot{r.name, tag, snapshotID, bootID, avdStamp(avd)})
	if err != nil {
		return out, err
	}
	return out, os.WriteFile(filepath.Join(dir, "android_snapshot.json"), b, 0600)
}

// Concurrent restores of an imported snapshot must not observe a half-copied tag.
var tagMu sync.Mutex

func (r *Provider) restoreSnapshot(ctx context.Context, dir string) (*androidSnapshot, error) {
	meta, err := readSaved(dir)
	if err != nil {
		return nil, err
	}
	path, err := r.tagDir(meta.SnapshotTag)
	if err != nil {
		return nil, err
	}
	if err = loadsSnapshots(filepath.Dir(filepath.Dir(path))); err != nil {
		return nil, err
	}
	src := filepath.Join(dir, "avd_snapshot")
	_, srcErr := os.Stat(src)
	if srcErr != nil && !os.IsNotExist(srcErr) {
		return nil, srcErr
	}
	archived := srcErr == nil
	tagMu.Lock()
	defer tagMu.Unlock()
	if st, err := os.Lstat(path); err == nil {
		if !st.IsDir() {
			return nil, errors.New("invalid AVD snapshot directory")
		}
		if !archived {
			return meta, nil
		}
		// Reuse only the copy made for this stored snapshot. A leaked or
		// modified tag is replaced by the archived one.
		if meta.SnapshotID != "" && readSnapshotID(path) == meta.SnapshotID {
			markUsed(path)
			return meta, nil
		}
		if err = os.RemoveAll(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if !archived {
		return nil, fmt.Errorf("snapshot has no AVD snapshot data and tag %s is missing from the AVD", meta.SnapshotTag)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	dropCopies(filepath.Dir(path))
	if _, err = storage.NewDriver().CloneDir(ctx, src, path); err != nil {
		return nil, err
	}
	markUsed(path)
	return meta, nil
}
