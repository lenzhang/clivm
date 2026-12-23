package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

type continuedDev struct {
	*devStub
	running bool
	calls   []string
}

func (dev *continuedDev) ProcessGroup(context.Context, string) (*p.ProcessGroupStatus, error) {
	return &p.ProcessGroupStatus{Members: []p.ProcessMember{{Role: "main", PID: 42, Running: dev.running}}}, nil
}
func (dev *continuedDev) StopApp(_ context.Context, id string) error {
	dev.running, dev.calls = false, append(dev.calls, "stop "+id)
	return nil
}
func (dev *continuedDev) LaunchApp(_ context.Context, id string) (int, error) {
	dev.running, dev.calls = true, append(dev.calls, "launch "+id)
	return 42, nil
}

// A guest that continues still has the app from the time of the snapshot,
// which must not run beside the new one.
func TestContinuedAppStartsAnew(t *testing.T) {
	for _, tc := range []struct {
		continued, keep, running bool
		want                     string
	}{{true, false, true, "[stop app launch app]"}, {true, false, false, "[launch app]"}, {true, true, true, "[launch app]"}, {false, false, true, "[launch app]"}} {
		rt := &runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true, Continued: tc.continued, KeepApp: tc.keep}}
		dev := &continuedDev{devStub: &devStub{}, running: tc.running}
		reg := Registry{Share: &shareStub{}}
		reg.Register(func() providers.RuntimeProvider { return rt }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) { return dev, nil }, nil)
		d := New(reg)
		if _, err := d.Up(t.Context(), p.UpRequest{Target: p.TargetIOS, AppID: "app"}); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(dev.calls); got != tc.want {
			t.Errorf("%+v: %s", tc, got)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// The session tells how its guest came up, which only a reset of the device
// changes.
func TestStartMode(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLIVM_SNAPSHOT_DIR", root)
	rt := &runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true, Continued: true}}
	reg := Registry{Share: &shareStub{}}
	reg.Register(func() providers.RuntimeProvider { return rt }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
		return &continuedDev{devStub: &devStub{}}, nil
	}, nil)
	d := New(reg)
	defer d.Close()
	_, err := d.snapshots.Create(t.Context(), p.SnapshotInfo{Name: "warm", Target: p.TargetIOS, Provider: rt.Name()}, "", func(dir string) (providers.SnapshotArtifact, error) {
		return providers.SnapshotArtifact{Metadata: map[string]string{"memory": "saved"}}, os.WriteFile(filepath.Join(dir, "disk"), []byte("disk"), 0600)
	})
	if err != nil {
		t.Fatal(err)
	}
	up := func(req p.UpRequest) p.SessionInfo {
		t.Helper()
		s, err := d.Up(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := up(p.UpRequest{Snapshot: "warm", AppID: "app"})
	if s.Start != p.StartContinued || s.StartNote != "" {
		t.Fatal(s.Start, s.StartNote)
	}
	rt.report.Continued = false
	for _, step := range []struct {
		scope p.ResetScope
		want  p.StartMode
	}{{p.ResetProcess, p.StartContinued}, {p.ResetDevice, p.StartBooted}, {p.ResetAppData, p.StartBooted}} {
		live := d.lookup(s.Identity.SessionID)
		live.mu.Lock()
		s, err = live.reset(t.Context(), p.ResetRequest{Scope: step.scope})
		live.mu.Unlock()
		if err != nil || s.Start != step.want || s.StartNote != "" {
			t.Fatal(step.scope, s.Start, s.StartNote, err)
		}
	}

	// The memory was there, but the guest booted.
	if s = up(p.UpRequest{Snapshot: "warm"}); s.Start != p.StartBooted || !strings.Contains(s.StartNote, "snapshot warm did not fit") || strings.Contains(s.StartNote, "--fast-start") {
		t.Fatal(s.Start, s.StartNote)
	}
	rt.report.StartNote = "Quick Boot failed"
	if s = up(p.UpRequest{Snapshot: "warm"}); s.StartNote != "Quick Boot failed" {
		t.Fatal(s.StartNote)
	}
	rt.report.StartNote = ""
	if s = up(p.UpRequest{Snapshot: "warm", Cold: true}); s.Start != p.StartBooted || s.StartNote != "" {
		t.Fatal("asked for the boot", s.Start, s.StartNote)
	}
}
