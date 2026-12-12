// Package android owns one headless AVD process per configured console port.
package android

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"time"

	device "clivm/internal/adapters/android"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

var ErrNonEmulatorSerialRefused = device.ErrNonEmulatorSerialRefused

func ValidateEmulatorSerial(serial string) error { return device.ValidateEmulatorSerial(serial) }

var avdName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func EmulatorArgs(name string, port int) ([]string, error) {
	return EmulatorArgsWithSnapshot(name, port, "")
}

func EmulatorArgsWithSnapshot(name string, port int, snapshot string) ([]string, error) {
	if !avdName.MatchString(name) || port < 5554 || port > 5682 || port%2 != 0 {
		return nil, errors.New("expected AVD name and even console port 5554..5682")
	}
	args := []string{"-avd", name, "-no-window", "-no-audio"}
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
	args, err := EmulatorArgsWithSnapshot(r.name, r.port, r.Snapshot)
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
	r.id = ""
	r.cmd = nil
	r.adapter = nil
	r.done = nil
	return nil
}
