package torture

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
)

func (*Instance) Name() string { return "torture" }

func (a *Instance) Available(ctx context.Context) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return ctx.Err() == nil && a.ready()
}

func (*Instance) Capabilities(context.Context) map[string]p.CapabilityDescriptor {
	caps := make(map[string]p.CapabilityDescriptor)
	for _, key := range []string{"ui.tree", "ui.interact", "capture.screenshot", "net.app_trace", "state.sql", "state.kv", "fixture", "clock.application", "proc.group"} {
		caps[key] = p.CapabilityDescriptor{Status: p.CapAvailable, Source: "torture"}
	}
	return caps
}

func (a *Instance) DeployApp(ctx context.Context, artifact string, mode p.DeployMode) (adapters.DeployReport, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return adapters.DeployReport{}, errOffline
	}
	if mode == p.DeployClean || mode == p.DeployReinstall {
		if err := a.db.write(ctx, "DELETE FROM orders"); err != nil {
			return adapters.DeployReport{}, err
		}
		a.orders = 0
		a.initialize()
	}
	if artifact != "" {
		a.build = artifact
	}
	a.running = true
	return adapters.DeployReport{AppID: a.app, BuildID: a.build, PID: a.pid(), Replaced: true}, nil
}

func (a *Instance) pid() int { return 1000 + int(a.epoch)*2 }

func (a *Instance) LaunchApp(context.Context, string) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return 0, errOffline
	}
	a.running = true
	return a.pid(), nil
}

func (a *Instance) StopApp(context.Context, string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.running = false
	return nil
}

func (a *Instance) ProcessGroup(context.Context, string) (*p.ProcessGroupStatus, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	main := p.ProcessMember{Role: "main", Name: "main", PID: a.pid(), Running: a.running && !a.closed}
	renderer := p.ProcessMember{Role: "renderer", Name: "renderer-1", PID: a.pid() + 1, Running: main.Running && !a.crashed}
	if a.crashed {
		renderer.ExitClass = p.ExitChildProcessExit
		renderer.ExitCode = 1
	}
	if a.faults.Hang {
		main.ExitClass = p.ExitHang
	}
	return &p.ProcessGroupStatus{AppID: a.app, BuildID: a.build, Members: []p.ProcessMember{main, renderer}}, nil
}

func (a *Instance) StateRoots(context.Context, string) ([]adapters.StateRootInfo, error) {
	return []adapters.StateRootInfo{{Alias: "@sandbox", Access: "ro", Status: p.CapAvailable, RealPath: a.dir}}, nil
}

func (a *Instance) now() time.Time {
	if !a.frozen.IsZero() {
		return a.frozen
	}
	return time.Now()
}

func (a *Instance) subscription() string {
	if !a.now().Before(a.expires) {
		return "subscribed_expired"
	}
	return "subscribed_active"
}

func (a *Instance) FreezeClock(ctx context.Context, at time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready() {
		return errOffline
	}
	if at.IsZero() {
		return errors.New("missing freeze time")
	}
	remaining := a.expires.Sub(a.now())
	a.frozen = at
	a.expires = at.Add(remaining)
	return nil
}

func (a *Instance) AdvanceClock(ctx context.Context, delta time.Duration) (time.Time, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready() {
		return time.Time{}, errOffline
	}
	if a.frozen.IsZero() {
		return time.Time{}, errors.New("freeze clock before advancing")
	}
	a.frozen = a.frozen.Add(delta)
	a.rev++
	a.record("state", a.subscription(), "", nil)
	return a.frozen, nil
}

func (a *Instance) GetRuntimeKV(ctx context.Context, namespace, key string) (any, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready() {
		return nil, false, errOffline
	}
	switch key {
	case "subscription", "fixture":
		return a.subscription(), true, nil
	case "order_count":
		return a.orders, true, nil
	case "status":
		return a.status, true, nil
	case "websocket":
		return !a.faults.Offline, true, nil
	}
	return nil, false, nil
}

func (a *Instance) ApplyFixture(ctx context.Context, name string, params map[string]any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready() {
		return errOffline
	}
	return a.fixture(name)
}

func (a *Instance) fixture(name string) error {
	switch name {
	case "subscribed_active":
		a.expires = a.now().Add(30 * time.Second)
	case "subscribed_expired":
		a.expires = a.now()
	case "permission_modal", "camera_permission":
		a.modal = true
		a.modalRev = a.rev + 1
	case "recycle_list":
		a.recycle()
	case "crash_renderer":
		a.crash("")
	case "delayed_failure":
		a.faults.DelayedFailure = true
	case "disconnect_after_submit":
		a.faults.DisconnectAfterSubmit = true
	case "hang":
		a.faults.Hang = true
	case "offline":
		a.faults.Offline = true
	case "online":
		a.faults.Offline = false
	case "out_of_order":
		a.record("log", "newer", "", nil)
		a.record("log", "late", "", nil)
		a.events[len(a.events)-1].Timestamp = time.Now().Add(-time.Second)
	default:
		return fmt.Errorf("unknown fixture %q", name)
	}
	a.rev++
	a.record("state", name, "", nil)
	return nil
}

func (a *Instance) VerifyFixture(ctx context.Context, name string) (bool, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready() {
		return false, "", errOffline
	}
	switch name {
	case "subscribed_active", "subscribed_expired":
		return name == a.subscription(), a.subscription(), nil
	case "permission_modal", "camera_permission":
		return a.modal, "Allow Camera?", nil
	case "recycle_list":
		return a.recycled, a.item, nil
	case "crash_renderer":
		return a.crashed, "renderer-1", nil
	case "offline":
		return a.faults.Offline, name, nil
	case "online":
		return !a.faults.Offline, name, nil
	case "delayed_failure":
		return a.faults.DelayedFailure, name, nil
	case "disconnect_after_submit":
		return a.faults.DisconnectAfterSubmit, name, nil
	case "hang":
		return a.faults.Hang, name, nil
	}
	return false, "", fmt.Errorf("unknown fixture %q", name)
}

func (a *Instance) record(category, summary, id string, fields map[string]string) {
	a.seq++
	e := p.ObservedEvent{Seq: a.seq, Epoch: a.epoch, ActionID: id, Timestamp: time.Now(), Category: category, Summary: summary, Attribution: p.AttrDirect, Fields: fields}
	if id == "" {
		e.Attribution = p.AttrBackground
	}
	if len(a.events) == 2048 {
		a.events = a.events[1024:]
	}
	a.events = append(a.events, e)
}

func (a *Instance) poll() {
	if !a.faults.Offline {
		a.record("network", "GET /sync -> 500", "", map[string]string{"method": "GET", "path": "/sync", "status": "500"})
	}
}

func (a *Instance) crash(id string) {
	a.crashed = true
	a.record("proc", "renderer-1 exited", id, map[string]string{"name": "renderer-1", "exit_class": string(p.ExitChildProcessExit)})
}

func (a *Instance) drain(epoch, since uint64, osOnly bool) ([]p.ObservedEvent, uint64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready() {
		return nil, since, errOffline
	}
	if epoch != a.epoch {
		return nil, since, errors.New("stale epoch")
	}
	var events []p.ObservedEvent
	for _, e := range a.events {
		if e.Seq > since && (e.Category == "proc" || e.Category == "ui") == osOnly {
			e.Fields = maps.Clone(e.Fields)
			events = append(events, e)
		}
	}
	return events, a.seq, nil
}

func (a *Instance) DrainAppEvents(ctx context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	return a.drain(epoch, since, false)
}

func (a *Instance) DrainOSEvents(ctx context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	return a.drain(epoch, since, true)
}
