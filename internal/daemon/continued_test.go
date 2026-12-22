package daemon

import (
	"context"
	"fmt"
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
		continued, running bool
		want               string
	}{{true, true, "[stop app launch app]"}, {true, false, "[launch app]"}, {false, true, "[launch app]"}} {
		rt := &runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true, Continued: tc.continued}}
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
