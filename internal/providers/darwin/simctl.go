// Package darwin contains headless Apple runtime providers.
package darwin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"clivm/internal/adapters/apple"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

type SimctlProvider struct {
	TemplateUDID string
	WDAURL       string
	Run          apple.Runner
	mu           sync.Mutex
	devices      map[string]*simctlDevice
}

type simctlDevice struct {
	*apple.Simulator
	bootRequested bool // protected by the provider mutex
}

var _ providers.RuntimeProvider = (*SimctlProvider)(nil)

func NewSimctlProvider(templateUDID string) *SimctlProvider {
	return &SimctlProvider{TemplateUDID: templateUDID}
}

func (*SimctlProvider) Name() string { return "apple-simctl" }

func (*SimctlProvider) SupportedTargets() []p.TargetOS { return []p.TargetOS{p.TargetIOS} }

func (*SimctlProvider) ExecutionKind() p.ExecutionKind { return p.ExecSimulator }

func (*SimctlProvider) LifecycleCapabilities() p.LifecycleCapabilities {
	return p.LifecycleCapabilities{ColdBoot: p.CapAvailable, DiskClone: p.CapAvailable, PauseResume: p.CapUnsupported, SaveRestore: p.CapUnsupported, ConcurrentMemoryFork: p.CapUnsupported}
}

func (r *SimctlProvider) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.TemplateUDID == "" || s.InstanceID == "" || r.devices[s.InstanceID] != nil {
		return nil, errors.New("expected template UDID and unique instance ID")
	}
	device := &apple.Simulator{AppID: s.Recipe.AppID, Run: r.Run}
	wdaURL := strings.TrimSpace(r.WDAURL)
	if wdaURL == "" {
		wdaURL = strings.TrimSpace(os.Getenv("CLIVM_IOS_WDA_URL"))
	}
	if wdaURL != "" {
		device.WDA = &apple.WDAClient{BaseURL: wdaURL, BundleID: device.AppID, Scale: 1}
	}
	if s.Recipe.ArtifactPath != "" {
		if _, err := device.ValidateBundle(ctx, s.Recipe.ArtifactPath); err != nil {
			return nil, err
		}
	}
	out, err := r.Run.Simctl(ctx, "clone", r.TemplateUDID, "clivm-"+s.InstanceID)
	if err != nil {
		return nil, err
	}
	udid := strings.TrimSpace(string(out))
	if udid == "" || strings.ContainsAny(udid, " \n\t") || udid == r.TemplateUDID {
		return nil, fmt.Errorf("invalid cloned UDID %q", udid)
	}
	if r.devices == nil {
		r.devices = make(map[string]*simctlDevice)
	}
	device.UDID = udid
	r.devices[s.InstanceID] = &simctlDevice{Simulator: device}
	return &providers.InstanceHandle{InstanceID: s.InstanceID, ProviderName: r.Name(), Target: p.TargetIOS, Execution: r.ExecutionKind(), ControlEndpoint: udid, WorkDir: s.WorkDir}, nil
}

func (r *SimctlProvider) Adapter(id string) (*apple.Simulator, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.devices[id]
	if s == nil {
		return nil, errors.New("unknown simulator")
	}
	return s.Simulator, nil
}

func (r *SimctlProvider) Start(ctx context.Context, id string) error {
	s, err := r.Adapter(id)
	if err != nil {
		return err
	}
	if _, err = r.Run.Simctl(ctx, "boot", s.UDID); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if device := r.devices[id]; device != nil && device.Simulator == s {
		device.bootRequested = true
	}
	return nil
}

func (*SimctlProvider) Pause(context.Context, string) error { return errors.ErrUnsupported }

func (*SimctlProvider) Resume(context.Context, string) error { return errors.ErrUnsupported }

func (*SimctlProvider) FocusNativeWindow(context.Context, string) error { return errors.ErrUnsupported }

func (r *SimctlProvider) VerifyRestoreBarrier(ctx context.Context, id string) (providers.BarrierReport, error) {
	var b providers.BarrierReport
	r.mu.Lock()
	device := r.devices[id]
	if device == nil {
		r.mu.Unlock()
		return b, errors.New("unknown simulator")
	}
	s, bootRequested := device.Simulator, device.bootRequested
	device.bootRequested = false
	r.mu.Unlock()
	bootCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	args := []string{"bootstatus", s.UDID}
	// Only a device-only barrier immediately following explicit boot can
	// just monitor. Otherwise request boot even for a powered-off clone.
	if !bootRequested || s.AppID != "" {
		args = append(args, "-b")
	}
	if _, err := r.Run.Simctl(bootCtx, args...); err != nil {
		return b, err
	}
	if err := s.WaitForWDA(ctx); err != nil {
		return b, err
	}
	// A cold boot of a disk clone creates new connections on the host clock.
	b.ChannelOK = true
	b.NetworkResetOK = true
	_, err := s.CaptureFrame(ctx, 0)
	b.GraphicsCanaryOK = err == nil
	return b, err
}

func (r *SimctlProvider) Reset(ctx context.Context, id string, scope p.ResetScope) error {
	s, err := r.Adapter(id)
	if err != nil {
		return err
	}
	if s.Injection != nil {
		s.Injection.Epoch++
	}
	switch scope {
	case p.ResetProcess, p.ResetAppData:
		if err = s.StopApp(ctx, s.AppID); err != nil {
			return err
		}
		if scope == p.ResetAppData {
			if err := clearAppData(ctx, s); err != nil {
				return err
			}
		}
		_, err = s.LaunchApp(ctx, s.AppID)
	case p.ResetDevice:
		if _, err = r.Run.Simctl(ctx, "shutdown", s.UDID); err != nil {
			return err
		}
		if _, err = r.Run.Simctl(ctx, "erase", s.UDID); err != nil {
			return err
		}
		return r.Start(ctx, id)
	default:
		return errors.ErrUnsupported
	}
	return err
}

func (r *SimctlProvider) Destroy(ctx context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.devices[id]
	if s == nil {
		return errors.New("unknown simulator")
	}
	// delete also works for clones that have never booted.
	if _, err := r.Run.Simctl(ctx, "delete", s.UDID); err != nil {
		return err
	}
	delete(r.devices, id)
	return nil
}

// Keep deletion confined to the reported data container, even if the app
// replaced a subdirectory with a symlink. Preserve the sandbox directories.
func clearAppData(ctx context.Context, s *apple.Simulator) error {
	roots, err := s.StateRoots(ctx, s.AppID)
	if err != nil {
		return err
	}
	path := filepath.Clean(roots[0].RealPath)
	if !filepath.IsAbs(path) || path == "/" {
		return errors.New("invalid simulator data container")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	// A symlink can also point at unrelated data *inside* the container.
	for _, dir := range []string{"Documents", "Library", "Library/Preferences"} {
		info, err := root.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("invalid simulator data directory %q", dir)
		}
	}
	for _, dir := range []string{"Documents", "Library/Preferences"} {
		entries, err := fs.ReadDir(root.FS(), dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := root.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
