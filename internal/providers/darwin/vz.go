package darwin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters/apple"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

// Shared across all providers in the worker. A paused VM still owns its slot.
var macSlots = make(chan struct{}, 2)
var ErrVZCapacity = providers.Busy("apple-vz: two macOS VMs are already running, the most macOS allows on one Mac. End one with clivm down")

// A restored VM needs the machine identifier and MAC address it was saved
// with, and Virtualization refuses a second VM with them.
const snapshotOneCopy = "A macOS snapshot restores the saved VM itself, and macOS runs one copy of it at a time"

// ErrVZSnapshotInUse explains why a macOS snapshot runs in one session at a
// time.
var ErrVZSnapshotInUse = providers.Busy("apple-vz: this snapshot, or a clone of it, is already running in another session. " + snapshotOneCopy +
	". End that session with clivm down first, or start the second session from the template and deploy the app")

// VZRunner owns the entitled Virtualization.framework boundary. Start must
// create a fresh machine identity and return a VM-bound guest transport.
// An unsuccessful Start must leave no running VM.
type VZRunner interface {
	Start(ctx context.Context, id, bundle string) (apple.GuestBridge, error)
	Stop(ctx context.Context, id string) error
}

// A restore must reuse the saved machine identity and corresponding disk and
// auxiliary storage from the cloned template. A cold-only runner cannot do so.
type VZRestoreRunner interface {
	VZRunner
	StartWithOptions(ctx context.Context, id, bundle string, opts VZStartOptions) (apple.GuestBridge, error)
}

type VZSnapshotRunner interface {
	SaveSnapshot(ctx context.Context, id, statePath string) error
}

// VZPauser resumes a VM that SaveSnapshot left paused.
type VZPauser interface {
	Pause(ctx context.Context, id string) error
	Resume(ctx context.Context, id string) error
}

type VZStartOptions struct {
	RestoreStatePath string
	// Provision creates the first user on a fresh install's first boot.
	Provision *Provisioning
}

// Args appends to the native clivm-vz-runner run command.
func (o VZStartOptions) Args() []string {
	if o.RestoreStatePath == "" {
		return nil
	}
	return []string{"--restore-state", o.RestoreStatePath}
}

type CloneBundle func(ctx context.Context, src, dst string) error
type vm struct {
	dir string
	// source is the template or snapshot bundle the VM was cloned from. A
	// device reset clones it again.
	source  string
	appID   string
	options VZStartOptions
	// restored names the saved VM a restore brought back, or is empty.
	restored string
	running  bool
	bridge   apple.GuestBridge
}

// restoreKey names the saved VM that a restore brings back: its machine
// identifier, which clones of a snapshot share.
func restoreKey(bundle, state string) string {
	if id, err := os.ReadFile(filepath.Join(bundle, BundleIdentity)); err == nil && len(id) > 0 {
		return string(id)
	}
	return state
}

type VZProvider struct {
	mu       sync.Mutex
	Runner   VZRunner
	Clone    CloneBundle
	machines map[string]*vm
	// BarrierWait bounds how long the restore barrier waits for the guest
	// helper after a cold boot.
	BarrierWait time.Duration
	// DiagnosticsDir keeps the screen of a failed barrier. The default is
	// a diagnostics directory next to the instance directories.
	DiagnosticsDir string
	// Template is the configured VZ bundle. Available reports its absence
	// so the daemon can name the fix.
	Template string
	// RunnerError says why the runner found cannot be used, such as an
	// outdated build.
	RunnerError error
}

var _ providers.RuntimeProvider = (*VZProvider)(nil)

func NewVZProvider(runner VZRunner) *VZProvider { return &VZProvider{Runner: runner, Clone: CloneAPFS} }

// ErrNoVZRunner explains why apple-vz cannot start a guest without a runner.
var ErrNoVZRunner = errors.New("apple-vz: clivmd found no clivm-vz-runner next to itself, in ~/.clivm/bin or on PATH, so it cannot start VZ guests. Build it with clivm setup --target macos, or use a UniXNU template with --provider unixnu-virt")

// ErrNoVZTemplate explains why apple-vz has nothing to boot.
var ErrNoVZTemplate = errors.New("apple-vz: no macOS VZ template is configured. Create one with clivm template prepare --target macos, then clivm setup --target macos --dir DIR")

func (r *VZProvider) Available() error {
	switch {
	case r.Runner == nil:
		return ErrNoVZRunner
	case r.Template == "":
		return ErrNoVZTemplate
	}
	return r.RunnerError
}

// Clone the entire powered-off template, including auxiliary storage.
func CloneAPFS(ctx context.Context, src, dst string) error {
	abs, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	return exec.CommandContext(ctx, "/bin/cp", "-cR", abs, dst).Run()
}

func (*VZProvider) Name() string { return "apple-vz" }

func (*VZProvider) SupportedTargets() []p.TargetOS { return []p.TargetOS{p.TargetMacOS} }

func (*VZProvider) ExecutionKind() p.ExecutionKind { return p.ExecNativeVM }

func (r *VZProvider) LifecycleCapabilities() p.LifecycleCapabilities {
	restore := p.CapUnsupported
	if r.Runner != nil {
		restore = p.CapConditional
	}
	return p.LifecycleCapabilities{ColdBoot: p.CapConditional, DiskClone: p.CapConditional, PauseResume: p.CapUnsupported, SaveRestore: restore, ConcurrentMemoryFork: p.CapUnsupported}
}

func (r *VZProvider) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, err := os.Stat(s.CheckpointPath); err == nil && st.IsDir() {
		s.TemplateDir = filepath.Join(s.CheckpointPath, "bundle")
		if b, err := os.Stat(s.TemplateDir); err != nil || !b.IsDir() {
			return nil, errors.New("missing VZ snapshot bundle")
		}
		state := filepath.Join(s.CheckpointPath, "state.vzvmsave")
		s.CheckpointPath = ""
		if _, ok := r.Runner.(VZRestoreRunner); ok {
			if st, err := os.Stat(state); err == nil && st.Mode().IsRegular() {
				s.CheckpointPath = state
			}
		}
	}
	if s.InstanceID == "" || s.TemplateDir == "" || r.machines[s.InstanceID] != nil {
		return nil, errors.New("expected unique instance ID and a powered-off VM template directory")
	}
	restored := ""
	if s.CheckpointPath != "" {
		if s.Cold {
			return nil, errors.New("a macOS snapshot holds a running VM and cannot boot: leave out --cold, or start without --snapshot")
		}
		restored = restoreKey(s.TemplateDir, s.CheckpointPath)
		for _, other := range r.machines {
			if other.restored == restored {
				return nil, ErrVZSnapshotInUse
			}
		}
	}
	if s.CheckpointPath != "" {
		if _, ok := r.Runner.(VZRestoreRunner); !ok {
			return nil, errors.New("checkpoint requires a restore-capable VZ runner")
		}
	}
	if r.Clone == nil {
		return nil, errors.New("missing bundle clone hook")
	}
	if s.WorkDir != "" {
		if err := os.MkdirAll(s.WorkDir, 0700); err != nil {
			return nil, err
		}
	}
	dir, err := os.MkdirTemp(s.WorkDir, "mac-vm-")
	if err != nil {
		return nil, err
	}
	if err = r.Clone(ctx, s.TemplateDir, filepath.Join(dir, "bundle")); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	if r.machines == nil {
		r.machines = make(map[string]*vm)
	}
	r.machines[s.InstanceID] = &vm{dir: dir, source: s.TemplateDir, appID: s.Recipe.AppID, options: VZStartOptions{RestoreStatePath: s.CheckpointPath}, restored: restored}
	return &providers.InstanceHandle{InstanceID: s.InstanceID, Target: p.TargetMacOS, Execution: r.ExecutionKind(), ProviderName: r.Name(), WorkDir: dir, Metadata: map[string]string{"app_id": s.Recipe.AppID}, ControlEndpoint: "vsock://" + s.InstanceID}, nil
}

func (r *VZProvider) Start(ctx context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.machines[id]
	if v == nil || v.running {
		return errors.New("expected a stopped macOS VM")
	}
	if r.Runner == nil {
		return ErrNoVZRunner
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case macSlots <- struct{}{}:
	default:
		return ErrVZCapacity
	}
	var bridge apple.GuestBridge
	var err error
	bundle := filepath.Join(v.dir, "bundle")
	if v.options.RestoreStatePath == "" {
		bridge, err = r.Runner.Start(ctx, id, bundle)
	} else if runner, ok := r.Runner.(VZRestoreRunner); ok {
		bridge, err = runner.StartWithOptions(ctx, id, bundle, v.options)
	} else {
		err = errors.ErrUnsupported
	}
	if err != nil {
		<-macSlots
		return err
	}
	v.bridge = bridge
	v.running = true
	return nil
}

func (r *VZProvider) Bridge(id string) (apple.GuestBridge, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.machines[id]
	if v == nil || !v.running {
		return apple.GuestBridge{}, errors.New("macOS VM not running")
	}
	return v.bridge, nil
}

func (*VZProvider) Pause(context.Context, string) error { return errors.ErrUnsupported }

func (*VZProvider) Resume(context.Context, string) error { return errors.ErrUnsupported }

func (*VZProvider) FocusNativeWindow(context.Context, string) error { return errors.ErrUnsupported }

// ResetScopes lists the resets the guest helper performs, and device,
// which returns the whole VM to its template or snapshot.
func (*VZProvider) ResetScopes() []p.ResetScope {
	return []p.ResetScope{p.ResetProcess, p.ResetAppData, p.ResetDevice}
}

func (r *VZProvider) Reset(ctx context.Context, id string, scope p.ResetScope) error {
	if scope == p.ResetDevice {
		return r.resetDevice(ctx, id)
	}
	if scope != p.ResetProcess && scope != p.ResetAppData {
		return errors.ErrUnsupported
	}
	bridge, err := r.Bridge(id)
	if err != nil {
		return err
	}
	r.mu.Lock()
	appID := r.machines[id].appID
	r.mu.Unlock()
	return bridge.Call(ctx, "POST", "/reset", map[string]any{"scope": scope, "app_id": appID}, nil)
}

// resetDevice stops the VM, discards its disk and clones the template or
// snapshot again, then starts it the way the session first started: a cold
// boot with a fresh machine identity, or a restore of the saved state.
func (r *VZProvider) resetDevice(ctx context.Context, id string) error {
	r.mu.Lock()
	v := r.machines[id]
	if v == nil || !v.running {
		r.mu.Unlock()
		return errors.New("macOS VM not running")
	}
	r.mu.Unlock()
	stopErr := r.Runner.Stop(ctx, id)
	r.mu.Lock()
	v.running = false
	v.bridge = apple.GuestBridge{}
	<-macSlots
	r.mu.Unlock()
	if stopErr != nil {
		return stopErr
	}
	bundle := filepath.Join(v.dir, "bundle")
	if err := os.RemoveAll(bundle); err != nil {
		return err
	}
	if err := r.Clone(ctx, v.source, bundle); err != nil {
		return fmt.Errorf("clone %s again: %w", v.source, err)
	}
	return r.Start(ctx, id)
}

// CaptureFrame asks the guest helper for the screen. Virtualization has no
// public way to read a headless VM's display from the host.
func (r *VZProvider) CaptureFrame(ctx context.Context, id string) ([]byte, int, int, error) {
	bridge, err := r.Bridge(id)
	if err != nil {
		return nil, 0, 0, err
	}
	data, err := GuestScreen(ctx, bridge)
	if err != nil {
		return nil, 0, 0, err
	}
	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, fmt.Errorf("the guest helper's frame: %w", err)
	}
	return data, config.Width, config.Height, nil
}

type barrierReply struct {
	ChannelOK        bool   `json:"channel_ok"`
	ClockSkewMS      int64  `json:"clock_skew_ms"`
	NetworkResetOK   bool   `json:"network_reset_ok"`
	GraphicsCanaryOK bool   `json:"graphics_canary_ok"`
	FailureReason    string `json:"failure_reason"`
	Protocol         int    `json:"protocol"`
	ClockError       string `json:"clock_error"`
	HelperVersion    string `json:"helper_version"`
	Accessibility    *bool  `json:"accessibility"`
	// ClearedPrompts lists the system prompts the helper closed.
	ClearedPrompts []string `json:"cleared_prompts"`
}

// settled reports a barrier answer worth acting on: either everything is in
// place, or something is wrong that waiting will not fix.
func (b barrierReply) settled() bool {
	if b.Accessibility != nil && !*b.Accessibility {
		return true
	}
	return b.GraphicsCanaryOK && b.FailureReason == ""
}

// guestUnreachable reports a transport error: the helper is not serving yet.
func guestUnreachable(err error) bool {
	var transport *url.Error
	return errors.As(err, &transport)
}

func (r *VZProvider) VerifyRestoreBarrier(ctx context.Context, id string) (providers.BarrierReport, error) {
	var report providers.BarrierReport
	bridge, err := r.Bridge(id)
	if err != nil {
		return report, err
	}
	r.mu.Lock()
	v := r.machines[id]
	restored := v != nil && v.options.RestoreStatePath != ""
	r.mu.Unlock()
	wait := r.BarrierWait
	if wait <= 0 {
		wait = 4 * time.Minute
	}
	start := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var reply barrierReply
	answered := false
	for attempts := 1; ; attempts++ {
		var next barrierReply
		err = bridge.Call(waitCtx, "POST", "/barrier", apple.BarrierBody(), &next)
		if err == nil {
			reply, answered = next, true
		}
		if answered && (reply.settled() || waitCtx.Err() != nil) {
			// Out of time: report what the helper said last.
			break
		}
		if err == nil {
			// The helper starts with the login session, before the desktop
			// is drawn over the login progress screen. Ask again.
			select {
			case <-waitCtx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		if ctx.Err() != nil {
			return report, errors.Join(ctx.Err(), err)
		}
		if !guestUnreachable(err) {
			return report, r.barrierFailure(ctx, id, "the guest helper answered the barrier with an error",
				"the helper in the guest may be older than this CLIVM. Run clivm template prepare --target macos again", err)
		}
		if waitCtx.Err() != nil {
			return report, r.barrierFailure(ctx, id,
				fmt.Sprintf("the guest helper did not answer on vsock port %d within %s after %d attempts", GuestHelperPort, time.Since(start).Round(time.Second), attempts),
				"the guest may still be booting, stuck at the login window, or have no helper. Check the screen; prepare templates with clivm template prepare --target macos", err)
		}
		select {
		case <-waitCtx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	report = providers.BarrierReport{ChannelOK: reply.ChannelOK, ClockSkewMS: reply.ClockSkewMS, NetworkResetOK: reply.NetworkResetOK,
		GraphicsCanaryOK: reply.GraphicsCanaryOK, FailureReason: reply.FailureReason, Continued: restored, KeepApp: restored}
	if reply.Protocol >= 2 {
		// Set and measure the clock from here rather than trust the guest.
		skew, err := bridge.SyncClock(ctx, reply.Protocol)
		if err == nil || skew != 0 {
			report.ClockSkewMS = skew
		}
		if err != nil && reply.ClockError == "" {
			reply.ClockError = err.Error()
		}
		if report.ClockSkewMS < -1000 || report.ClockSkewMS > 1000 {
			hint := fmt.Sprintf("the guest clock is %d ms off the host's", report.ClockSkewMS)
			if reply.ClockError != "" {
				hint += ", and the helper could not set it: " + reply.ClockError
			}
			report.FailureReason = firstNonEmpty(report.FailureReason, hint)
		}
	}
	if report.FailureReason == "" && !report.GraphicsCanaryOK {
		report.FailureReason = "the guest helper did not see its graphics canary on the screen"
	}
	if report.FailureReason != "" {
		return report, r.barrierFailure(ctx, id, "the guest helper answered but the barrier failed",
			"see the helper's reason; the screen shows the guest's state", errors.New(report.FailureReason))
	}
	return report, nil
}

func (r *VZProvider) barrierFailure(ctx context.Context, id, summary, hint string, cause error) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %v", summary, cause)
	shot, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	data, err := r.screen(shot, id)
	cancel()
	if err == nil {
		if path, err := r.saveDiagnostic(id, data); err == nil {
			fmt.Fprintf(&b, "\n  screen: %s", path)
		}
	} else {
		fmt.Fprintf(&b, "\n  screen: unavailable (%v)", err)
	}
	fmt.Fprintf(&b, "\n  hint: %s", hint)
	return errors.New(b.String())
}

// screen reads the display through the guest helper.
func (r *VZProvider) screen(ctx context.Context, id string) ([]byte, error) {
	bridge, err := r.Bridge(id)
	if err != nil {
		return nil, err
	}
	return GuestScreen(ctx, bridge)
}

// GuestScreen asks the guest helper for a PNG of the screen.
func GuestScreen(ctx context.Context, bridge apple.GuestBridge) ([]byte, error) {
	capture := bridge.CaptureFrame
	if providers.LatestFrame(ctx) {
		capture = bridge.CaptureLatestFrame
	}
	frame, err := capture(ctx, 0)
	if err != nil {
		return nil, err
	}
	return frame.Data, nil
}

func (r *VZProvider) saveDiagnostic(id string, data []byte) (string, error) {
	r.mu.Lock()
	v := r.machines[id]
	r.mu.Unlock()
	if v == nil {
		return "", errors.New("unknown macOS VM")
	}
	dir := r.DiagnosticsDir
	if dir == "" {
		dir = filepath.Join(filepath.Dir(v.dir), "diagnostics")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, filepath.Base(v.dir)+"-barrier.png")
	return path, os.WriteFile(path, data, 0600)
}

func (r *VZProvider) Destroy(ctx context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.machines[id]
	if v == nil {
		return errors.New("unknown macOS VM")
	}
	if v.running {
		if err := r.Runner.Stop(ctx, id); err != nil {
			return err
		}
		v.running = false
		<-macSlots
	}
	if err := os.RemoveAll(v.dir); err != nil {
		return err
	}
	delete(r.machines, id)
	return nil
}

// SaveSnapshot saves memory first, while the VM is paused, then clones the
// bundle, so the disk matches the saved state. The VM resumes afterwards.
func (r *VZProvider) SaveSnapshot(ctx context.Context, id, dir string, _ providers.SnapshotSaveOptions) (out providers.SnapshotArtifact, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out = providers.SnapshotArtifact{Provider: r.Name(), Target: p.TargetMacOS, Portable: true}
	v := r.machines[id]
	if v == nil || r.Clone == nil {
		return out, errors.New("missing macOS VM or clone hook")
	}
	if saver, ok := r.Runner.(VZSnapshotRunner); ok && v.running {
		// The runner pauses the VM before saving. Register the resume before
		// the attempt so a failed or timed-out save cannot leave it paused.
		if pauser, ok := r.Runner.(VZPauser); ok {
			defer func() {
				if resumeErr := resumeSaved(ctx, pauser, id, 30*time.Second); resumeErr != nil {
					err = errors.Join(err, resumeErr)
				}
			}()
		}
		if err := saver.SaveSnapshot(ctx, id, filepath.Join(dir, "state.vzvmsave")); err != nil {
			return out, err
		}
	}
	return out, r.Clone(ctx, filepath.Join(v.dir, "bundle"), filepath.Join(dir, "bundle"))
}

// resumeSaved resumes a VM after a save attempt. A save the host stopped
// waiting for can still be running inside the runner, which answers other
// commands with "VM busy"; retry until the save ends or wait expires.
func resumeSaved(ctx context.Context, pauser VZPauser, id string, wait time.Duration) error {
	resume, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
	defer cancel()
	for {
		err := pauser.Resume(resume, id)
		if err == nil || resume.Err() != nil || !strings.Contains(err.Error(), "VM busy") {
			return err
		}
		select {
		case <-resume.Done():
			return err
		case <-time.After(250 * time.Millisecond):
		}
	}
}
