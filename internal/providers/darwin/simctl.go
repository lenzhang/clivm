// Package darwin contains headless Apple runtime providers.
package darwin

import (
	"cmp"
	"context"
	"encoding/json"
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
	"clivm/internal/storage"
)

type SimctlProvider struct {
	TemplateUDID string
	WDAURL       string
	// Baguette is the command that reads and touches the screen when no
	// WebDriverAgent is configured. Empty means to look for it.
	Baguette string
	Run      apple.Runner
	mu       sync.Mutex
	devices  map[string]*simctlDevice
}

type simctlDevice struct {
	*apple.Simulator
	running       bool
	pending       *iosSnapshot
	bootRequested bool // protected by the provider mutex
	registered    bool // the apps run from this device, see registerApps
}

var _ providers.RuntimeProvider = (*SimctlProvider)(nil)

func NewSimctlProvider(templateUDID string) *SimctlProvider {
	return &SimctlProvider{TemplateUDID: templateUDID}
}

func (*SimctlProvider) Name() string { return "apple-simctl" }

func (*SimctlProvider) SupportedTargets() []p.TargetOS { return []p.TargetOS{p.TargetIOS} }

func (*SimctlProvider) ExecutionKind() p.ExecutionKind { return p.ExecSimulator }

func (*SimctlProvider) LifecycleCapabilities() p.LifecycleCapabilities {
	return p.LifecycleCapabilities{ColdBoot: p.CapAvailable, DiskClone: p.CapAvailable, PauseResume: p.CapUnsupported, SaveRestore: p.CapAvailable, ConcurrentMemoryFork: p.CapUnsupported}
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
		device.WDA = &apple.WDAClient{BaseURL: wdaURL, BundleID: device.AppID}
	}
	bin := cmp.Or(r.Baguette, apple.BaguettePath())
	if s.Recipe.ArtifactPath != "" {
		if _, err := device.ValidateBundle(ctx, s.Recipe.ArtifactPath); err != nil {
			return nil, err
		}
	}
	var udid string
	var err error
	var pending *iosSnapshot
	if s.CheckpointPath != "" {
		b, err := os.ReadFile(filepath.Join(s.CheckpointPath, "ios_snapshot.json"))
		if err != nil {
			return nil, err
		}
		var meta iosSnapshot
		if err = json.Unmarshal(b, &meta); err != nil {
			return nil, err
		}
		if device.AppID == "" {
			device.AppID = meta.AppID
		}
		if meta.SnapshotUDID != "" {
			udid, _ = r.clone(ctx, meta.SnapshotUDID, "clivm-"+s.InstanceID)
		}
		if udid == "" {
			if meta.AppBundleRel != "" && !filepath.IsLocal(meta.AppBundleRel) {
				return nil, errors.New("invalid app bundle path")
			}
			meta.dir = s.CheckpointPath
			pending = &meta
		}
	}
	if udid == "" {
		if udid, err = r.clone(ctx, r.TemplateUDID, "clivm-"+s.InstanceID); err != nil {
			return nil, err
		}
	}
	if r.devices == nil {
		r.devices = make(map[string]*simctlDevice)
	}
	device.UDID = udid
	if device.WDA == nil && bin != "" {
		device.Baguette = apple.NewBaguette(bin, udid)
	}
	r.devices[s.InstanceID] = &simctlDevice{Simulator: device, pending: pending}
	return &providers.InstanceHandle{InstanceID: s.InstanceID, ProviderName: r.Name(), Target: p.TargetIOS, Execution: r.ExecutionKind(), ControlEndpoint: udid, WorkDir: s.WorkDir}, nil
}

// clone copies a Simulator that is shut down. The copy needs registerApps
// before its apps run.
func (r *SimctlProvider) clone(ctx context.Context, src, name string) (string, error) {
	out, err := r.Run.Simctl(ctx, "clone", src, name)
	if err != nil {
		return "", err
	}
	udid := strings.TrimSpace(string(out))
	if udid == "" || strings.ContainsAny(udid, " \n\t") || udid == src || udid == r.TemplateUDID {
		return "", fmt.Errorf("invalid cloned UDID %q", udid)
	}
	return udid, nil
}

// registerApps makes a booted clone run its own apps.
//
// With Xcode 27.3 a clone has its apps registered at their paths in the
// source. It runs the source's app, which writes into the source's data, or
// does not start the app if the source is gone. Installing an app again from
// where it is in the clone corrects that and keeps its data. The first
// installation takes about 3 seconds, which a later one of the app under test
// then saves. Deleting the registration database works too, but the Simulator
// needs 10 seconds to build another.
func (r *SimctlProvider) registerApps(ctx context.Context, udid string) error {
	out, err := r.Run.Simctl(ctx, "list", "devices", "--json", udid)
	if err != nil {
		return err
	}
	var list struct {
		Devices map[string][]struct{ UDID, DataPath string }
	}
	if err = json.Unmarshal(out, &list); err != nil {
		return fmt.Errorf("simctl list: %w", err)
	}
	for _, devices := range list.Devices {
		for _, d := range devices {
			if d.UDID != udid || !filepath.IsAbs(d.DataPath) || filepath.Base(filepath.Dir(d.DataPath)) != udid {
				continue
			}
			apps, err := filepath.Glob(filepath.Join(d.DataPath, "Containers/Bundle/Application/*/*.app"))
			if err != nil {
				return err
			}
			for _, app := range apps {
				if _, err := r.Run.Simctl(ctx, "install", udid, app); err != nil {
					return fmt.Errorf("register %s in the cloned simulator: %w", filepath.Base(app), err)
				}
			}
			return nil
		}
	}
	return fmt.Errorf("simctl does not list the cloned simulator %s", udid)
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
		device.running = true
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
	pending, registered := device.pending, device.registered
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
	if !registered {
		if err := r.registerApps(ctx, s.UDID); err != nil {
			return b, err
		}
	}
	if pending != nil {
		if err := r.restoreContainers(ctx, s.UDID, pending); err != nil {
			return b, err
		}
	}
	r.mu.Lock()
	device.running = true
	device.registered = true
	device.pending = nil
	r.mu.Unlock()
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
		s.Baguette.Close()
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
	s.Baguette.Close()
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

type iosSnapshot struct {
	SnapshotUDID string `json:"snapshot_udid,omitempty"`
	AppID        string `json:"app_id,omitempty"`
	AppBundleRel string `json:"app_bundle_rel,omitempty"`
	dir          string
}

func (r *SimctlProvider) container(ctx context.Context, udid, app, kind string) (string, error) {
	b, err := r.Run.Simctl(ctx, "get_app_container", udid, app, kind)
	if err != nil {
		return "", err
	}
	path := filepath.Clean(strings.TrimSpace(string(b)))
	if !filepath.IsAbs(path) || path == "/" {
		return "", errors.New("invalid simulator container path")
	}
	if err := apple.OwnContainer(udid, path); err != nil {
		return "", err
	}
	if st, err := os.Lstat(path); err != nil || !st.IsDir() {
		return "", errors.New("missing simulator container")
	}
	return path, nil
}

func (r *SimctlProvider) SaveSnapshot(ctx context.Context, id, dir string, opts providers.SnapshotSaveOptions) (out providers.SnapshotArtifact, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.devices[id]
	if s == nil {
		return out, errors.New("unknown simulator")
	}
	s.Baguette.Close()
	// simctl only finds the app of a Simulator that runs.
	var app, data string
	if s.AppID != "" {
		app, _ = r.container(ctx, s.UDID, s.AppID, "app")
		data, _ = r.container(ctx, s.UDID, s.AppID, "data")
	}
	group, _ := s.ProcessGroup(ctx, s.AppID)
	if _, err = r.Run.Simctl(ctx, "shutdown", s.UDID); err != nil {
		return out, err
	}
	if s.running || s.bootRequested {
		defer func() {
			resume, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_, e := r.Run.Simctl(resume, "boot", s.UDID)
			if e == nil && group != nil && group.Members[0].Running {
				// The session goes on as it was, except that the app starts anew.
				if _, e = r.Run.Simctl(resume, "bootstatus", s.UDID); e == nil {
					_, e = s.LaunchApp(resume, s.AppID)
				}
			}
			err = errors.Join(err, e)
		}()
	}
	uid, err := r.clone(ctx, s.UDID, "clivm-snap-"+opts.Name+"-"+id)
	if err != nil {
		return out, err
	}
	meta := iosSnapshot{SnapshotUDID: uid, AppID: s.AppID}
	out = providers.SnapshotArtifact{Provider: r.Name(), Target: p.TargetIOS, Metadata: map[string]string{"snapshot_udid": uid}}
	driver := storage.NewDriver()
	if app != "" {
		rel := filepath.Join("ios_app", filepath.Base(app))
		if err = os.Mkdir(filepath.Join(dir, "ios_app"), 0700); err != nil {
			return out, err
		}
		if _, err = driver.CloneDir(ctx, app, filepath.Join(dir, rel)); err != nil {
			return out, err
		}
		meta.AppBundleRel = rel
	}
	if data != "" {
		if _, err = driver.CloneDir(ctx, data, filepath.Join(dir, "ios_data")); err != nil {
			return out, err
		}
		out.Portable = app != ""
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return out, err
	}
	return out, os.WriteFile(filepath.Join(dir, "ios_snapshot.json"), b, 0600)
}

func (r *SimctlProvider) restoreContainers(ctx context.Context, uid string, meta *iosSnapshot) error {
	if meta.AppBundleRel != "" {
		if _, err := r.Run.Simctl(ctx, "install", uid, filepath.Join(meta.dir, meta.AppBundleRel)); err != nil {
			return err
		}
	}
	src := filepath.Join(meta.dir, "ios_data")
	entries, err := os.ReadDir(src)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	dst, err := r.container(ctx, uid, meta.AppID, "data")
	if err != nil {
		return err
	}
	driver := storage.NewDriver()
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".com.apple.mobile_container_manager") {
			continue
		}
		path := filepath.Join(dst, name)
		if err = os.RemoveAll(path); err != nil {
			return err
		}
		clone := driver.CloneFile
		if entry.IsDir() {
			clone = driver.CloneDir
		}
		if _, err = clone(ctx, filepath.Join(src, name), path); err != nil {
			return err
		}
	}
	return nil
}

// ReleaseSnapshot only deletes a simulator still identified by simctl as a
// CLIVM snapshot. A stale reference after manual deletion needs no cleanup.
func (r *SimctlProvider) ReleaseSnapshot(uid string) error {
	if uid == "" || uid == r.TemplateUDID {
		return errors.New("invalid simulator snapshot ID")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b, err := r.Run.Simctl(ctx, "list", "devices", "--json")
	if err != nil {
		return err
	}
	var list struct {
		Devices map[string][]struct{ Name, UDID string }
	}
	if err = json.Unmarshal(b, &list); err != nil {
		return err
	}
	for _, devices := range list.Devices {
		for _, device := range devices {
			if device.UDID == uid && strings.HasPrefix(device.Name, "clivm-snap-") {
				_, err = r.Run.Simctl(ctx, "delete", uid)
				return err
			}
		}
	}
	return nil
}
