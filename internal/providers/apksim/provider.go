// Package apksim runs one Android app per session as a process of this Mac,
// through apksim. That starts within about a second and draws at the speed of
// the Mac, but it is not a device: see the adapter's capabilities.
package apksim

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	adapter "clivm/internal/adapters/apksim"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

// Name is what clivm up --provider takes.
const Name = "apksim"

type Provider struct {
	// Binary is the launcher script of an apksim release.
	Binary string
	// StateDir keeps apksim's startup cache and the apps' data, apart from
	// those of the user's own apksim.
	StateDir string

	mu        sync.Mutex
	instances map[string]*instance
}

var (
	_ providers.RuntimeProvider = (*Provider)(nil)
	_ providers.Availability    = (*Provider)(nil)
	_ providers.OptIn           = (*Provider)(nil)
)

func New(binary, stateDir string) *Provider { return &Provider{Binary: binary, StateDir: stateDir} }

func (*Provider) Name() string                   { return Name }
func (*Provider) SupportedTargets() []p.TargetOS { return []p.TargetOS{p.TargetAndroid} }
func (*Provider) ExecutionKind() p.ExecutionKind { return p.ExecSimulator }

// OptIn keeps sessions that ask for Android on the emulator.
func (*Provider) OptIn() bool { return true }

func (*Provider) LifecycleCapabilities() p.LifecycleCapabilities {
	return p.LifecycleCapabilities{ColdBoot: p.CapAvailable, DiskClone: p.CapUnsupported, PauseResume: p.CapUnsupported, SaveRestore: p.CapUnsupported, ConcurrentMemoryFork: p.CapUnsupported}
}

// Supported tells whether apksim runs on this kind of computer as CLIVM uses
// it. On Linux it has no sandbox of its own.
func Supported() bool { return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" }

func (r *Provider) Available() error {
	if !Supported() {
		return errors.New("apksim sessions require a Mac with Apple silicon")
	}
	if r.Binary == "" {
		return errors.New("apksim is not installed: unpack a release of https://github.com/aglose/apksim, and put its apksim on PATH or name it in CLIVM_APKSIM_BIN")
	}
	if st, err := os.Stat(r.Binary); err != nil {
		return err
	} else if !st.Mode().IsRegular() || st.Mode()&0111 == 0 {
		return fmt.Errorf("%s is not an executable file", r.Binary)
	}
	return nil
}

func (r *Provider) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.InstanceID == "" {
		return nil, errors.New("missing instance ID")
	}
	if s.CheckpointPath != "" {
		return nil, errors.New("apksim has no snapshots: use --provider android-avd")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.instances[s.InstanceID] != nil {
		return nil, errors.New("instance exists")
	}
	if s.WorkDir != "" {
		if err := os.MkdirAll(s.WorkDir, 0700); err != nil {
			return nil, err
		}
	}
	dir, err := os.MkdirTemp(s.WorkDir, "clivm-apksim-")
	if err != nil {
		return nil, err
	}
	// The sandbox of apksim matches real paths.
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	var secret [32]byte
	rand.Read(secret[:])
	sum := sha256.Sum256([]byte(s.InstanceID))
	i := &instance{
		binary: r.Binary, state: r.StateDir, dir: dir,
		token: base64.RawURLEncoding.EncodeToString(secret[:]),
		// apksim takes a letter and at most 15 letters or digits.
		slot: "c" + hex.EncodeToString(sum[:])[:15],
	}
	if err = errors.Join(os.MkdirAll(r.StateDir, 0700), os.WriteFile(i.tokenFile(), []byte(i.token+"\n"), 0600)); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	i.adapter = &adapter.Adapter{App: i, Package: s.Recipe.AppID}
	if r.instances == nil {
		r.instances = map[string]*instance{}
	}
	r.instances[s.InstanceID] = i
	return &providers.InstanceHandle{InstanceID: s.InstanceID, ProviderName: Name, Target: p.TargetAndroid, Execution: p.ExecSimulator, WorkDir: dir, Metadata: map[string]string{"app_id": s.Recipe.AppID}}, nil
}

func (r *Provider) instance(id string) (*instance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if i := r.instances[id]; i != nil {
		return i, nil
	}
	return nil, errors.New("unknown apksim instance")
}

func (r *Provider) Adapter(id string) (*adapter.Adapter, error) {
	i, err := r.instance(id)
	if err != nil {
		return nil, err
	}
	return i.adapter, nil
}

// Start has nothing to boot: the process starts with its app.
func (r *Provider) Start(ctx context.Context, id string) error {
	if _, err := r.instance(id); err != nil {
		return err
	}
	return cmp.Or(ctx.Err(), r.Available())
}

// VerifyRestoreBarrier has no guest to check. The clock and the network are
// those of this Mac, and Launch reports whether the app draws.
func (r *Provider) VerifyRestoreBarrier(ctx context.Context, id string) (providers.BarrierReport, error) {
	if _, err := r.instance(id); err != nil {
		return providers.BarrierReport{}, err
	}
	return providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true}, ctx.Err()
}

func (*Provider) ResetScopes() []p.ResetScope {
	return []p.ResetScope{p.ResetProcess, p.ResetAppData, p.ResetDevice}
}

// Reset ends the app. The daemon starts it again.
func (r *Provider) Reset(ctx context.Context, id string, scope p.ResetScope) error {
	i, err := r.instance(id)
	if err != nil {
		return err
	}
	switch scope {
	case p.ResetProcess:
		return i.Stop(ctx)
	case p.ResetAppData, p.ResetDevice:
		return i.Clear(ctx)
	}
	return errors.ErrUnsupported
}

func (*Provider) Pause(context.Context, string) error             { return errors.ErrUnsupported }
func (*Provider) Resume(context.Context, string) error            { return errors.ErrUnsupported }
func (*Provider) FocusNativeWindow(context.Context, string) error { return errors.ErrUnsupported }

func (r *Provider) Destroy(ctx context.Context, id string) error {
	i, err := r.instance(id)
	if err != nil {
		return nil // gone already
	}
	if err = i.destroy(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.instances, id)
	return nil
}
