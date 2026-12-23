// Package torture implements the headless, deterministic CLIVM test application.
package torture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/storage"
)

var (
	_          providers.RuntimeProvider = (*Provider)(nil)
	_          adapters.DeviceAdapter    = (*Instance)(nil)
	_          adapters.AppAdapter       = (*Instance)(nil)
	errOffline                           = errors.New("torture control channel unavailable")
)

type Provider struct {
	mu        sync.Mutex
	instances map[string]*Instance
}

func NewProvider() *Provider { return &Provider{instances: make(map[string]*Instance)} }

func (*Provider) Name() string { return "torture" }

// OptIn keeps its made-up screens from standing in for a missing emulator.
func (*Provider) OptIn() bool { return true }

func (*Provider) SupportedTargets() []p.TargetOS {
	return []p.TargetOS{p.TargetAndroid, p.TargetIOS, p.TargetMacOS, p.TargetWindows, p.TargetHarmonyOS}
}

func (*Provider) ExecutionKind() p.ExecutionKind { return p.ExecSimulator }

func (*Provider) LifecycleCapabilities() p.LifecycleCapabilities {
	return p.LifecycleCapabilities{ColdBoot: p.CapAvailable, PauseResume: p.CapAvailable, DiskClone: p.CapAvailable, SaveRestore: p.CapAvailable, ConcurrentMemoryFork: p.CapUnsupported}
}

type Faults struct {
	ClockSkew             time.Duration
	BrokenGraphics        bool
	Offline               bool
	Hang                  bool
	DisconnectAfterSubmit bool
	DelayedFailure        bool
}

// Instance implements both adapter interfaces. All application state, including
// the order transaction and publication of its events, is serialized by mu.
type Instance struct {
	mu                            sync.Mutex
	id, session, app, build, dir  string
	epoch, frame, seq             uint64
	running, closed, disconnected bool
	stop, done                    chan struct{}

	rev, inputRev, statusRev, formRev, listRev, modalRev uint64
	crashed, modal, recycled, deleted, focused           bool
	item, text, status                                   string
	orders                                               int
	faults                                               Faults
	frozen, expires                                      time.Time
	events                                               []p.ObservedEvent
	db                                                   database
	target                                               p.TargetOS
}

func (r *Provider) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.InstanceID == "" || r.instances[s.InstanceID] != nil {
		return nil, errors.New("missing or duplicate instance ID")
	}
	if s.WorkDir != "" {
		if err := os.MkdirAll(s.WorkDir, 0700); err != nil {
			return nil, err
		}
	}
	dir, err := os.MkdirTemp(s.WorkDir, "torture-")
	if err != nil {
		return nil, err
	}
	a := &Instance{id: s.InstanceID, app: s.Recipe.AppID, build: "torture-1", dir: dir, epoch: 1, stop: make(chan struct{}), done: make(chan struct{})}
	if a.app == "" {
		a.app = "dev.clivm.torture"
	}
	if s.CheckpointPath != "" {
		if _, err = storage.NewDriver().CloneFile(ctx, filepath.Join(s.CheckpointPath, "app.db"), filepath.Join(dir, "app.db")); err != nil {
			os.RemoveAll(dir)
			return nil, err
		}
	}
	if err = a.db.start(ctx, filepath.Join(dir, "app.db")); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	a.initialize()
	if s.CheckpointPath != "" {
		if err = a.restoreState(s.CheckpointPath); err != nil {
			a.db.close()
			os.RemoveAll(dir)
			return nil, err
		}
	}
	if f := s.Recipe.DefaultFixture; f != "" {
		if err = a.fixture(f); err != nil {
			a.db.close()
			os.RemoveAll(dir)
			return nil, err
		}
	}
	if r.instances == nil {
		r.instances = make(map[string]*Instance)
	}
	r.instances[a.id] = a
	go a.background()
	target := s.Recipe.Target
	if target == "" {
		target = p.TargetAndroid
	}
	a.target = target
	return &providers.InstanceHandle{InstanceID: a.id, ProviderName: r.Name(), Target: target, Execution: r.ExecutionKind(), ControlEndpoint: "torture://" + a.id, AppBridgeAddr: "torture://" + a.id, WorkDir: dir}, nil
}

func (a *Instance) initialize() {
	a.rev++
	a.inputRev, a.statusRev, a.formRev, a.listRev, a.modalRev = a.rev, a.rev, a.rev, a.rev, a.rev
	a.crashed, a.modal, a.recycled, a.deleted, a.focused, a.disconnected = false, false, false, false, false, false
	a.item, a.text, a.status = "order-1001", "", "Ready"
	a.events = nil
	a.frozen = time.Time{}
	a.expires = time.Now().Add(30 * time.Second)
}

func (r *Provider) Instance(id string) (*Instance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.instances[id]
	if a == nil {
		return nil, fmt.Errorf("unknown instance %q", id)
	}
	return a, nil
}

func (a *Instance) Epoch() uint64 { a.mu.Lock(); defer a.mu.Unlock(); return a.epoch }

func (a *Instance) BindSession(id string) { a.mu.Lock(); defer a.mu.Unlock(); a.session = id }

func (a *Instance) SetFaults(f Faults) { a.mu.Lock(); defer a.mu.Unlock(); a.faults = f }

func (a *Instance) ready() bool { return a.running && !a.closed && !a.disconnected }

func (r *Provider) setRunning(ctx context.Context, id string, on bool) error {
	a, err := r.Instance(id)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.closed {
		return errOffline
	}
	a.running = on
	if on {
		a.disconnected = false
		a.poll()
	}
	return nil
}

func (r *Provider) Start(ctx context.Context, id string) error { return r.setRunning(ctx, id, true) }

func (r *Provider) Pause(ctx context.Context, id string) error { return r.setRunning(ctx, id, false) }

func (r *Provider) Resume(ctx context.Context, id string) error { return r.Start(ctx, id) }

func (*Provider) FocusNativeWindow(context.Context, string) error { return errors.ErrUnsupported }

func (r *Provider) Reset(ctx context.Context, id string, scope p.ResetScope) error {
	a, err := r.Instance(id)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return errOffline
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch scope {
	case p.ResetProcess:
	case p.ResetAppData, p.ResetDevice, p.ResetScenario:
		if err := a.db.write(ctx, "DELETE FROM orders"); err != nil {
			return err
		}
		a.orders = 0
	default:
		return errors.New("unknown reset scope")
	}
	if scope == p.ResetScenario {
		a.faults = Faults{}
	}
	a.epoch++
	a.initialize()
	a.running = true
	a.poll()
	return nil
}

func (r *Provider) VerifyRestoreBarrier(ctx context.Context, id string) (providers.BarrierReport, error) {
	var b providers.BarrierReport
	a, err := r.Instance(id)
	if err != nil {
		return b, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return b, err
	}
	b.ChannelOK = a.ready()
	b.ClockSkewMS = a.faults.ClockSkew.Milliseconds()
	b.NetworkResetOK = b.ChannelOK && !a.faults.Offline
	switch {
	case !b.ChannelOK:
		b.FailureReason = "control disconnected"
	case !b.NetworkResetOK:
		b.FailureReason = "network offline"
	default:
		first, err := a.render("png")
		if err != nil {
			return b, err
		}
		second, err := a.render("png")
		if err != nil {
			return b, err
		}
		b.GraphicsCanaryOK = dynamic(first, second) && !a.faults.Hang
		if a.faults.Hang {
			b.FailureReason = "main thread hung"
		} else if !b.GraphicsCanaryOK {
			b.FailureReason = "blank or frozen graphics canary"
		}
	}
	return b, nil
}

func (r *Provider) Destroy(ctx context.Context, id string) error {
	r.mu.Lock()
	a := r.instances[id]
	delete(r.instances, id)
	r.mu.Unlock()
	if a == nil {
		return nil
	}
	a.mu.Lock()
	a.closed = true
	close(a.stop)
	a.mu.Unlock()
	<-a.done
	return errors.Join(a.db.close(), os.RemoveAll(a.dir))
}

type snapshotState struct {
	App, Build, Item, Text, Status    string
	Orders                            int
	Modal, Recycled, Deleted, Focused bool
}

func (a *Instance) restoreState(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, "torture_state.json"))
	if err != nil {
		return err
	}
	var s snapshotState
	if err = json.Unmarshal(b, &s); err != nil {
		return err
	}
	a.app, a.build, a.item, a.text, a.status = s.App, s.Build, s.Item, s.Text, s.Status
	a.orders, a.modal, a.recycled, a.deleted, a.focused = s.Orders, s.Modal, s.Recycled, s.Deleted, s.Focused
	return nil
}

func (r *Provider) SaveSnapshot(ctx context.Context, id, dir string, _ providers.SnapshotSaveOptions) (providers.SnapshotArtifact, error) {
	var out providers.SnapshotArtifact
	a, err := r.Instance(id)
	if err != nil {
		return out, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return out, errOffline
	}
	path := strings.ReplaceAll(filepath.Join(dir, "app.db"), "'", "''")
	if err = a.db.write(ctx, "VACUUM INTO '"+path+"'"); err != nil {
		return out, err
	}
	s := snapshotState{a.app, a.build, a.item, a.text, a.status, a.orders, a.modal, a.recycled, a.deleted, a.focused}
	b, err := json.Marshal(s)
	if err != nil {
		return out, err
	}
	out = providers.SnapshotArtifact{Provider: r.Name(), Target: a.target, Portable: true}
	return out, os.WriteFile(filepath.Join(dir, "torture_state.json"), b, 0600)
}
