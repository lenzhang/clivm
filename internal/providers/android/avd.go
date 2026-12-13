// Package android owns one headless AVD process per configured console port.
package android

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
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
	if !avdName.MatchString(name) || port < 5554 || port > 5682 || port%2 != 0 {
		return nil, errors.New("expected AVD name and even console port 5554..5682")
	}
	args := []string{"-avd", name, "-no-window", "-no-audio"}
	if readOnly {
		args = append(args, "-read-only")
	}
	if snapshot == "" {
		args = append(args, "-no-snapshot")
	} else {
		if !avdName.MatchString(snapshot) {
			return nil, errors.New("invalid snapshot name")
		}
		args = append(args, "-snapshot", snapshot, "-no-snapshot-save")
	}
	return append(args, "-gpu", "swiftshader_indirect", "-no-boot-anim", "-port", strconv.Itoa(port)), nil
}

type Provider struct {
	Snapshot string
	warmBoot bool
	readOnly bool
	mu       sync.Mutex
	name     string
	port     int
	id       string
	adapter  *device.Adapter
	cmd      *exec.Cmd
	done     chan struct{}
}

var _ providers.RuntimeProvider = (*Provider)(nil)

func NewProvider(name string, port int) *Provider {
	return &Provider{name: name, port: port, Snapshot: os.Getenv("CLIVM_ANDROID_SNAPSHOT")}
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
	if _, err := EmulatorArgsWithSnapshot(r.name, r.port, r.Snapshot); err != nil {
		return nil, err
	}
	serial := fmt.Sprintf("emulator-%d", r.port)
	a, err := device.NewAdapter(serial, s.Recipe.AppID)
	if err != nil {
		return nil, err
	}
	if s.CheckpointPath != "" {
		tag, err := r.restoreSnapshot(ctx, s.CheckpointPath)
		if err != nil {
			return nil, err
		}
		r.Snapshot, r.readOnly = tag, true
	}
	r.id = s.InstanceID
	a.AutoInject = s.Recipe.AutoInject
	r.adapter = a
	return &providers.InstanceHandle{InstanceID: r.id, Target: p.TargetAndroid, ProviderName: r.Name(), Execution: r.ExecutionKind(), ControlEndpoint: serial, WorkDir: s.WorkDir}, nil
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
	if r.cmd != nil {
		select {
		case <-r.done:
			r.cmd = nil
		default:
			return errors.New("AVD already started")
		}
	}
	args, err := EmulatorArgsForInstance(r.name, r.port, r.Snapshot, r.readOnly)
	if err != nil {
		return err
	}
	bin, err := device.LookupSDKTool("emulator", "emulator")
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, args...)
	if err = cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	r.cmd, r.done = cmd, done
	r.warmBoot = r.Snapshot != ""
	go func() { cmd.Wait(); close(done) }()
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
	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	r.mu.Lock()
	done, warm := r.done, r.warmBoot
	r.mu.Unlock()
	if done == nil {
		return b, errors.New("AVD not started")
	}
	for {
		select {
		case <-done:
			return b, errors.New("emulator exited")
		default:
		}
		ready, err := a.BootStatus(ctx)
		if err == nil && ready {
			ready, err = a.PackageReady(ctx)
		}
		if errors.Is(err, ErrNonEmulatorSerialRefused) {
			return b, err
		}
		if ready && err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return b, ctx.Err()
		case <-done:
			return b, errors.New("emulator exited")
		case <-time.After(250 * time.Millisecond):
		}
	}
	b.ChannelOK = true
	b.ClockSkewMS, err = a.ClockSkew(ctx)
	if err != nil {
		return b, err
	}
	// Discard any restored app sockets before the daemon launches the target.
	if warm && a.Package != "" {
		if err := a.StopApp(ctx, a.Package); err != nil {
			return b, err
		}
	}
	r.mu.Lock()
	if r.done == done {
		r.warmBoot = false
	}
	r.mu.Unlock()
	b.NetworkResetOK = true
	_, err = a.CaptureFrame(ctx, 0)
	b.GraphicsCanaryOK = err == nil
	return b, err
}

func (*Provider) FocusNativeWindow(context.Context, string) error { return errors.ErrUnsupported }

// Give the emulator time to release its AVD locks before forcing exit.
func (r *Provider) shutdown(ctx context.Context) error {
	select {
	case <-r.done:
		return nil
	default:
	}
	grace, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if r.adapter.Shutdown(grace) == nil {
		select {
		case <-r.done:
			return nil
		case <-grace.Done():
		}
	}
	if err := r.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	<-r.done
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
	if r.cmd != nil {
		if err := r.shutdown(ctx); err != nil {
			return err
		}
	}
	if r.readOnly {
		r.Snapshot = os.Getenv("CLIVM_ANDROID_SNAPSHOT")
		r.readOnly = false
	}
	r.id = ""
	r.cmd = nil
	r.adapter = nil
	r.done = nil
	return nil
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
