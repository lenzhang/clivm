package darwin

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"clivm/internal/adapters/apple"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

// Shared across all providers in the worker. A paused VM still owns its slot.
var macSlots = make(chan struct{}, 2)
var ErrVZCapacity = errors.New("apple-vz: both macOS VM slots occupied")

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

type VZStartOptions struct {
	RestoreStatePath string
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
	dir     string
	options VZStartOptions
	running bool
	bridge  apple.GuestBridge
}

type VZProvider struct {
	mu       sync.Mutex
	Runner   VZRunner
	Clone    CloneBundle
	machines map[string]*vm
}

var _ providers.RuntimeProvider = (*VZProvider)(nil)

func NewVZProvider(runner VZRunner) *VZProvider { return &VZProvider{Runner: runner, Clone: CloneAPFS} }

// ErrNoVZRunner explains why apple-vz cannot start a guest without a runner.
var ErrNoVZRunner = errors.New("apple-vz: this clivmd has no Virtualization.framework runner, so it cannot start VZ guests. Use a UniXNU template with --provider unixnu-virt (CLIVM_UNIXNU_TEMPLATE_DIR)")

func (r *VZProvider) Available() error {
	if r.Runner == nil {
		return ErrNoVZRunner
	}
	return nil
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
	r.machines[s.InstanceID] = &vm{dir: dir, options: VZStartOptions{RestoreStatePath: s.CheckpointPath}}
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

func (r *VZProvider) Reset(ctx context.Context, id string, scope p.ResetScope) error {
	bridge, err := r.Bridge(id)
	if err != nil {
		return err
	}
	return bridge.Call(ctx, "POST", "/reset", p.ResetRequest{Scope: scope}, nil)
}

func (r *VZProvider) VerifyRestoreBarrier(ctx context.Context, id string) (providers.BarrierReport, error) {
	var report providers.BarrierReport
	bridge, err := r.Bridge(id)
	if err != nil {
		return report, err
	}
	var reply struct {
		ChannelOK        bool   `json:"channel_ok"`
		ClockSkewMS      int64  `json:"clock_skew_ms"`
		NetworkResetOK   bool   `json:"network_reset_ok"`
		GraphicsCanaryOK bool   `json:"graphics_canary_ok"`
		FailureReason    string `json:"failure_reason"`
	}
	if err := bridge.Call(ctx, "POST", "/barrier", nil, &reply); err != nil {
		return report, err
	}
	return providers.BarrierReport{ChannelOK: reply.ChannelOK, ClockSkewMS: reply.ClockSkewMS, NetworkResetOK: reply.NetworkResetOK, GraphicsCanaryOK: reply.GraphicsCanaryOK, FailureReason: reply.FailureReason}, nil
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

func (r *VZProvider) SaveSnapshot(ctx context.Context, id, dir string, _ providers.SnapshotSaveOptions) (providers.SnapshotArtifact, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := providers.SnapshotArtifact{Provider: r.Name(), Target: p.TargetMacOS, Portable: true}
	v := r.machines[id]
	if v == nil || r.Clone == nil {
		return out, errors.New("missing macOS VM or clone hook")
	}
	if err := r.Clone(ctx, filepath.Join(v.dir, "bundle"), filepath.Join(dir, "bundle")); err != nil {
		return out, err
	}
	if saver, ok := r.Runner.(VZSnapshotRunner); ok && v.running {
		return out, saver.SaveSnapshot(ctx, id, filepath.Join(dir, "state.vzvmsave"))
	}
	return out, nil
}
