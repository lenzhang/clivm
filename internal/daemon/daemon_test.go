package daemon

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

type runtimeStub struct {
	providers.RuntimeProvider
	report                    providers.BarrierReport
	resets, checks, destroyed atomic.Int32
}

func (*runtimeStub) Name() string                   { return "test" }
func (*runtimeStub) SupportedTargets() []p.TargetOS { return []p.TargetOS{p.TargetIOS} }
func (*runtimeStub) LifecycleCapabilities() p.LifecycleCapabilities {
	return p.LifecycleCapabilities{ColdBoot: p.CapAvailable}
}
func (*runtimeStub) ExecutionKind() p.ExecutionKind { return p.ExecSimulator }
func (*runtimeStub) Create(_ context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	return &providers.InstanceHandle{InstanceID: s.InstanceID}, nil
}
func (*runtimeStub) Start(context.Context, string) error { return nil }
func (rt *runtimeStub) VerifyRestoreBarrier(context.Context, string) (providers.BarrierReport, error) {
	rt.checks.Add(1)
	return rt.report, nil
}
func (rt *runtimeStub) Reset(context.Context, string, p.ResetScope) error {
	rt.resets.Add(1)
	return nil
}
func (*runtimeStub) FocusNativeWindow(context.Context, string) error { return nil }
func (rt *runtimeStub) Destroy(ctx context.Context, _ string) error {
	rt.destroyed.Add(1)
	return ctx.Err()
}

type devStub struct {
	adapters.DeviceAdapter
	frames, reads, clicks atomic.Int32
	empty, failUI         bool
}

func (dev *devStub) CaptureFrame(_ context.Context, epoch uint64) (*p.FramePacket, error) {
	dev.frames.Add(1)
	if dev.empty {
		return &p.FramePacket{}, nil
	}
	return &p.FramePacket{Epoch: epoch, Data: []byte{1}}, nil
}
func (dev *devStub) InspectUI(_ context.Context, epoch uint64, _ p.UIQuery) (*p.UISnapshot, error) {
	dev.reads.Add(1)
	if dev.failUI {
		return nil, errors.New("offline")
	}
	return &p.UISnapshot{Epoch: epoch, Nodes: []p.UINode{{Ref: "@e1", Name: "OK"}}}, nil
}
func (dev *devStub) PerformAction(context.Context, uint64, p.ActionRequest) (p.ExecutionReport, error) {
	dev.clicks.Add(1)
	return p.ExecutionReport{Status: p.ExecApplied}, nil
}
func (*devStub) Capabilities(context.Context) map[string]p.CapabilityDescriptor {
	return map[string]p.CapabilityDescriptor{"ui": {Status: p.CapAvailable}}
}
func (*devStub) DrainOSEvents(context.Context, uint64, uint64) ([]p.ObservedEvent, uint64, error) {
	return nil, 0, nil
}
func (*devStub) DeployApp(context.Context, string, p.DeployMode) (adapters.DeployReport, error) {
	return adapters.DeployReport{AppID: "app", PID: 42, BuildID: "v1"}, nil
}
func (*devStub) LaunchApp(context.Context, string) (int, error) { return 42, nil }
func (*devStub) StateRoots(context.Context, string) ([]adapters.StateRootInfo, error) {
	return []adapters.StateRootInfo{{Alias: "@data"}}, nil
}
func (*devStub) ProcessGroup(context.Context, string) (*p.ProcessGroupStatus, error) {
	return &p.ProcessGroupStatus{AppID: "app", Members: []p.ProcessMember{{Role: "main", PID: 42, Running: true}}}, nil
}
func (*devStub) QuerySQLiteReadOnly(context.Context, string, string, string) ([]map[string]any, error) {
	return []map[string]any{{"id": 1}}, nil
}
func (*devStub) InjectRemoteInput(context.Context, p.RemoteInputEvent) error { return nil }

type shareStub struct {
	view    adapters.DeviceAdapter
	control func(p.ControlOwner) error
	stops   int
}

func (sp *shareStub) StartShare(_ context.Context, _ p.SessionInfo, v adapters.DeviceAdapter, cfg p.ShareConfig, control func(p.ControlOwner) error) (*p.ShareLease, error) {
	sp.view, sp.control = v, control
	return &p.ShareLease{LANURL: "local", SessionID: cfg.SessionID}, control(p.OwnerHumanControl)
}
func (sp *shareStub) StopShare(context.Context, string) error {
	sp.stops++
	if sp.control(p.OwnerHumanControl) == nil {
		return errors.New("expired control callback accepted")
	}
	return nil
}

func rig(t *testing.T) (*Daemon, *runtimeStub, *devStub) {
	t.Helper()
	rt := &runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true}}
	dev := &devStub{}
	reg := Registry{Share: &shareStub{}}
	reg.Register(func() providers.RuntimeProvider { return rt }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) { return dev, nil }, nil)
	d := New(reg)
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d, rt, dev
}

type blockingDev struct {
	*devStub
	entered     chan struct{}
	release     chan struct{}
	once        sync.Once
	releaseOnce sync.Once
}

func (d *blockingDev) InspectUI(ctx context.Context, epoch uint64, q p.UIQuery) (*p.UISnapshot, error) {
	d.once.Do(func() { close(d.entered) })
	<-d.release
	return d.devStub.InspectUI(ctx, epoch, q)
}

func (d *blockingDev) unblock() { d.releaseOnce.Do(func() { close(d.release) }) }

func rigBlocking(t *testing.T) (*Daemon, *blockingDev) {
	t.Helper()
	rt := &runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true}}
	dev := &blockingDev{devStub: &devStub{}, entered: make(chan struct{}), release: make(chan struct{})}
	reg := Registry{}
	reg.Register(func() providers.RuntimeProvider { return rt }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) { return dev, nil }, nil)
	d := New(reg)
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d, dev
}

func TestListDoesNotWaitForLongOperation(t *testing.T) {
	d, dev := rigBlocking(t)
	info, err := d.Up(t.Context(), p.UpRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer dev.unblock()
	h := d.Handler()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", p.RouteSessionByID+info.Identity.SessionID+"/"+p.SubUI, strings.NewReader(`{}`)))
		if w.Code != 200 {
			t.Errorf("ui -> %d %s", w.Code, w.Body)
		}
	}()
	<-dev.entered
	listed := make(chan []p.SessionInfo, 1)
	go func() { listed <- d.List() }()
	select {
	case sessions := <-listed:
		if len(sessions) != 1 || sessions[0].Identity.SessionID != info.Identity.SessionID {
			t.Fatal(sessions)
		}
	case <-time.After(time.Second):
		t.Fatal("List waited for the running operation")
	}
	dev.unblock()
	<-finished
}

func TestDownContextLeavesTeardownRunning(t *testing.T) {
	d, dev := rigBlocking(t)
	info, err := d.Up(t.Context(), p.UpRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer dev.unblock()
	sid := info.Identity.SessionID
	h := d.Handler()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", p.RouteSessionByID+sid+"/"+p.SubUI, strings.NewReader(`{}`)))
	}()
	<-dev.entered
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err = d.DownContext(ctx, sid)
	var api *apiError
	if !errors.As(err, &api) || api.status != 504 || api.code != "teardown_pending" {
		t.Fatal(err)
	}
	if d.lookup(sid) == nil {
		t.Fatal("session vanished while its operation was still running")
	}
	dev.unblock()
	<-finished
	deadline := time.Now().Add(5 * time.Second)
	for d.lookup(sid) != nil {
		if time.Now().After(deadline) {
			t.Fatal("teardown did not finish after the operation ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBarrierFailures(t *testing.T) {
	for _, fail := range []func(*runtimeStub, *devStub){
		func(rt *runtimeStub, _ *devStub) { rt.report.ChannelOK = false },
		func(rt *runtimeStub, _ *devStub) { rt.report.ClockSkewMS = -50000 },
		func(rt *runtimeStub, _ *devStub) { rt.report.NetworkResetOK = false },
		func(rt *runtimeStub, _ *devStub) { rt.report.GraphicsCanaryOK = false },
		func(_ *runtimeStub, dev *devStub) { dev.empty = true },
	} {
		d, rt, dev := rig(t)
		fail(rt, dev)
		if _, err := d.Up(t.Context(), p.UpRequest{}); err == nil || rt.destroyed.Load() != 1 || len(d.List()) != 0 {
			t.Fatal(err)
		}
	}
}

func rpc(t *testing.T, h http.Handler, method, path, body string, status int, v any) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	if w.Code != status {
		t.Fatalf("%s %s -> %d %s", method, path, w.Code, w.Body)
	}
	if v != nil {
		if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHTTP(t *testing.T) {
	d, rt, dev := rig(t)
	h := d.Handler()
	var info p.SessionInfo
	rpc(t, h, "GET", p.RouteHealth, "", 200, nil)
	rpc(t, h, "POST", p.RouteSessions, `{"target":"ios","app_id":"app","require_capabilities":["ui"]}`, 200, &info)
	if info.Phase != p.PhaseLeased || info.AppPID != 42 || info.Identity.Epoch != 1 {
		t.Fatal(info)
	}
	path := p.RouteSessionByID + info.Identity.SessionID + "/"
	post := func(route, body string, v any) { t.Helper(); rpc(t, h, "POST", path+route, body, 200, v) }
	rpc(t, h, "GET", p.RouteSessions, "", 200, nil)
	for _, route := range []string{p.SubCapabilities, p.SubProc, p.SubEvents + "?since=0", p.SubStateRoots} {
		rpc(t, h, "GET", path+route, "", 200, nil)
	}
	post(p.SubUI, "", nil)
	var result p.ActionResult
	post(p.SubControl, `{"target_owner":"HUMAN_CONTROL"}`, nil)
	post(p.SubAct, `{"kind":"tap","action_id":"a"}`, &result)
	if result.Execution.Status != p.ExecPausedByHuman || dev.reads.Load() != 1 {
		t.Fatal(result)
	}
	dev.failUI = true
	rpc(t, h, "POST", path+p.SubControl, `{"target_owner":"AGENT_CONTROL"}`, 500, nil)
	if d.List()[0].ControlOwner != p.OwnerResyncUI {
		t.Fatal("granted control after failed resync")
	}
	dev.failUI = false
	post(p.SubControl, `{"target_owner":"AGENT_CONTROL"}`, &info)
	if info.UIRevision < 2 || dev.reads.Load() != 3 {
		t.Fatal(info)
	}
	post(p.SubAct, `{"kind":"tap","target":{"ref":"@e1"}}`, &result)
	if result.Execution.Status != p.ExecStaleRef {
		t.Fatal(result)
	}
	post(p.SubUI, "{}", nil)
	const click = `{"action_id":"a","kind":"tap","target":{"ref":"@e1"}}`
	result = p.ActionResult{}
	post(p.SubAct, click, &result)
	result = p.ActionResult{}
	post(p.SubAct, click, &result)
	if dev.clicks.Load() != 1 || !result.Execution.Deduplicated {
		t.Fatal(result)
	}
	post(p.SubShare, `{"mode":"interactive"}`, nil)
	share := d.registry.Share.(*shareStub)
	if err := share.view.InjectRemoteInput(t.Context(), p.RemoteInputEvent{}); err != nil {
		t.Fatal(err)
	}
	post(p.SubReset, "{}", &info)
	if info.Identity.Epoch != 2 || dev.frames.Load() != 2 || rt.checks.Load() != 2 || rt.resets.Load() != 1 || info.Phase != p.PhaseLeased {
		t.Fatal(info)
	}
	if share.stops != 1 || share.control(p.OwnerHumanControl) == nil || share.view.InjectRemoteInput(t.Context(), p.RemoteInputEvent{}) == nil {
		t.Fatal("old share still active")
	}
	post(p.SubAct, `{"epoch":1,"kind":"tap","action_id":"a"}`, &result)
	if result.Execution.Status != p.ExecStaleRef {
		t.Fatal(result)
	}
	post(p.SubAct, `{"kind":"tap","target":{"ref":"@e1"}}`, &result)
	if result.Execution.Status != p.ExecStaleRef {
		t.Fatal(result)
	}
	post(p.SubUI, "{}", nil)
	result = p.ActionResult{}
	post(p.SubAct, click, &result)
	if result.Execution.Deduplicated || dev.clicks.Load() != 2 {
		t.Fatal(result)
	}
	var batch p.BatchResult
	post(p.SubDo, `{"fail_fast":true,"steps":[{"expect":{"kind":"visible","expr":"OK"}},{"expect":{"kind":"app_event","expr":"missing"}},{"action":{"kind":"tap"}}]}`, &batch)
	if batch.AbortedAt != 2 || batch.Completed != 2 || batch.StepResults[1].Assertion.Status != p.AssertInconclusive {
		t.Fatal(batch)
	}
	post(p.SubDeploy, `{"artifact_path":"demo"}`, nil)
	post(p.SubStateSQL, `{"query":"SELECT 1"}`, nil)
	post(p.SubPreviewFocus, "", nil)
	for _, route := range []string{p.SubFixture, p.SubClock} {
		rpc(t, h, "POST", path+route, "{}", 501, nil)
	}
	rpc(t, h, "DELETE", path+p.SubShare, "", 200, nil)
	post(p.SubDown, "", nil)
	if rt.destroyed.Load() != 1 || len(d.List()) != 0 {
		t.Fatal("leaked runtime")
	}
}

func TestExpiryDuringWait(t *testing.T) {
	d, rt, dev := rig(t)
	info, err := d.Up(t.Context(), p.UpRequest{LeaseTTLSeconds: 1})
	if err != nil {
		t.Fatal(err)
	}
	s := d.lookup(info.Identity.SessionID)
	h := d.Handler()
	w := httptest.NewRecorder()
	body := bytes.NewBufferString(`{"kind":"tap","wait":{"mode":"until","condition":{"kind":"visible","expr":"never","timeout_ms":10000}}}`)
	req := httptest.NewRequest("POST", p.RouteSessionByID+info.Identity.SessionID+"/act", body)
	done := make(chan struct{})
	go func() { h.ServeHTTP(w, req); close(done) }()
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		t.Fatal("expired runtime not destroyed")
	}
	<-done
	if rt.destroyed.Load() != 1 || dev.clicks.Load() != 1 || len(d.List()) != 0 {
		t.Fatal("expiry failed")
	}
}

func TestCloseAndFailedReset(t *testing.T) {
	d, rt, dev := rig(t)
	info, err := d.Up(t.Context(), p.UpRequest{})
	if err != nil {
		t.Fatal(err)
	}
	s := d.lookup(info.Identity.SessionID)
	dev.empty = true
	rpc(t, d.Handler(), "POST", p.RouteSessionByID+info.Identity.SessionID+"/reset", "{}", 500, nil)
	<-s.done
	dev.empty = false
	for range 4 {
		if _, err = d.Up(t.Context(), p.UpRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { d.List(); d.Close() })
	}
	wg.Wait()
	if rt.destroyed.Load() != 5 {
		t.Fatal(rt.destroyed.Load())
	}
}

type appStub struct{ adapters.AppAdapter }

func (*appStub) Available(context.Context) bool { return true }
func (*appStub) Capabilities(context.Context) map[string]p.CapabilityDescriptor {
	return map[string]p.CapabilityDescriptor{"sql": {Status: p.CapAvailable}}
}
func (*appStub) QueryLiveSQL(context.Context, string, string) ([]map[string]any, error) {
	return []map[string]any{{"ok": true}}, nil
}
func (*appStub) ApplyFixture(context.Context, string, map[string]any) error { return nil }
func (*appStub) VerifyFixture(context.Context, string) (bool, string, error) {
	return true, "verified", nil
}
func (*appStub) FreezeClock(context.Context, time.Time) error { return nil }
func (*appStub) AdvanceClock(_ context.Context, delta time.Duration) (time.Time, error) {
	return time.Unix(0, 0).Add(delta), nil
}

func TestAppBridge(t *testing.T) {
	d, _, _ := rig(t)
	d.registry.entries[0].app = func(context.Context, *providers.InstanceHandle) (adapters.AppAdapter, error) { return &appStub{}, nil }
	info, err := d.Up(t.Context(), p.UpRequest{Recipe: &p.EnvironmentRecipe{RequireCapabilities: []string{"sql"}, DefaultFixture: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	h := d.Handler()
	post := func(route, body string, v any) {
		t.Helper()
		rpc(t, h, "POST", p.RouteSessionByID+info.Identity.SessionID+"/"+route, body, 200, v)
	}
	var rows p.SQLQueryResponse
	post(p.SubStateSQL, `{"query":"SELECT 1"}`, &rows)
	if rows.Consistency != "in_process" {
		t.Fatal(rows)
	}
	post(p.SubStateSQL, `{"source":"sandbox","query":"SELECT 1"}`, &rows)
	if rows.Consistency != "online_backup" {
		t.Fatal(rows)
	}
	var f p.FixtureResponse
	post(p.SubFixture, `{"name":"demo","operation":"apply"}`, &f)
	if !f.Applied {
		t.Fatal(f)
	}
	post(p.SubFixture, `{"name":"demo","operation":"verify"}`, &f)
	if !f.Verified {
		t.Fatal(f)
	}
	var clock p.ClockResponse
	post(p.SubClock, `{"operation":"freeze","freeze_at":"2026-01-01T00:00:00Z"}`, &clock)
	if clock.CurrentTime.Year() != 2026 {
		t.Fatal(clock)
	}
	post(p.SubClock, `{"operation":"advance","advance_ms":2000}`, &clock)
	if clock.CurrentTime.Unix() != 2 {
		t.Fatal(clock)
	}
}

func TestResetWhileDecoding(t *testing.T) {
	d, _, dev := rig(t)
	info, err := d.Up(t.Context(), p.UpRequest{})
	if err != nil {
		t.Fatal(err)
	}
	h := d.Handler()
	path := p.RouteSessionByID + info.Identity.SessionID + "/"
	reader, writer := io.Pipe()
	defer reader.Close()
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", path+p.SubAct, reader)
	done := make(chan struct{})
	go func() { h.ServeHTTP(w, req); close(done) }()
	if _, err = io.WriteString(writer, `{"kind":`); err != nil {
		t.Fatal(err)
	}
	rpc(t, h, "POST", path+p.SubReset, "{}", 200, nil)
	if _, err = io.WriteString(writer, `"tap"}`); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	<-done
	if w.Code != 409 || dev.clicks.Load() != 0 {
		t.Fatal(w.Code, w.Body)
	}
}

func TestSnapshotBarrierAndLease(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLIVM_SNAPSHOT_DIR", root)
	d, rt, _ := rig(t)
	ctx := t.Context()
	_, err := d.snapshots.Create(ctx, p.SnapshotInfo{Name: "installed", AppID: "app", AppBuildID: "old", Target: p.TargetIOS, Provider: rt.Name()}, "", func(dir string) (providers.SnapshotArtifact, error) {
		return providers.SnapshotArtifact{}, os.WriteFile(filepath.Join(dir, "state"), []byte("saved"), 0600)
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := d.Handler()
	rt.report.GraphicsCanaryOK = false
	if _, err = d.Up(ctx, p.UpRequest{Snapshot: "installed"}); err == nil || rt.checks.Load() != 1 || rt.destroyed.Load() != 1 || len(d.List()) != 0 {
		t.Fatal("failed barrier published lease", err)
	}
	rt.report.GraphicsCanaryOK = true
	s, err := d.Up(ctx, p.UpRequest{Recipe: &p.EnvironmentRecipe{Snapshot: "installed", ArtifactPath: "new"}})
	if err != nil || s.AppBuildID != "v1" || s.Snapshot != "installed" || rt.checks.Load() != 2 {
		t.Fatal(s, err)
	}
	var api p.APIError
	rpc(t, handler, "DELETE", p.RouteSnapshotByName+"installed", "", 409, &api)
	if api.Code != "snapshot_in_use" {
		t.Fatal(api)
	}
	if err = d.Down(s.Identity.SessionID); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "installed", "state"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	rpc(t, handler, "POST", p.RouteSessions, `{"snapshot":"installed"}`, 400, &api)
	if api.Code != "invalid_request" || rt.checks.Load() != 2 {
		t.Fatal(api)
	}
	rpc(t, handler, "DELETE", p.RouteSnapshotByName+"installed", "", 200, nil)
	rpc(t, handler, "POST", p.RouteSessions, `{"snapshot":"installed"}`, 404, &api)
	if api.Code != "snapshot_not_found" {
		t.Fatal(api)
	}
}

type launchDevice struct {
	*devStub
	samples, liveSamples int
	exit                 p.ExitClassification
	probeErr             error
}

func (d *launchDevice) LaunchApp(context.Context, string) (int, error) {
	d.samples = 0
	return 42001, nil
}

func (*launchDevice) DeployApp(context.Context, string, p.DeployMode) (adapters.DeployReport, error) {
	return adapters.DeployReport{AppID: "app", BuildID: "fixture"}, nil
}

func (d *launchDevice) ProcessGroup(context.Context, string) (*p.ProcessGroupStatus, error) {
	d.samples++
	if d.probeErr != nil {
		return nil, d.probeErr
	}
	main := p.ProcessMember{Role: "main", PID: 42001, Running: d.samples <= d.liveSamples}
	if !main.Running {
		main.ExitClass, main.ExitCode = d.exit, 17
	}
	return &p.ProcessGroupStatus{
		Members:  []p.ProcessMember{main, {Role: "renderer", Running: true}},
		IPCNotes: []string{"secret=private " + strings.Repeat("界", 600)},
	}, nil
}

func (*launchDevice) DrainOSEvents(_ context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	return []p.ObservedEvent{{Epoch: epoch, Category: "crash", Summary: "keychain write failed\n\x1btoken=private Bearer private"}}, since + 1, nil
}

func (*launchDevice) CaptureFrame(_ context.Context, epoch uint64) (*p.FramePacket, error) {
	var buf bytes.Buffer
	err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	return &p.FramePacket{Epoch: epoch, Data: buf.Bytes()}, err
}

func (*launchDevice) InspectUI(_ context.Context, epoch uint64, _ p.UIQuery) (*p.UISnapshot, error) {
	return &p.UISnapshot{Epoch: epoch, FocusedWindow: "app/Main", Nodes: []p.UINode{{Children: []p.UINode{{Value: "Welcome back"}}}}}, nil
}

func launchRig(t *testing.T) (*Daemon, *launchDevice) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("CLIVM_SNAPSHOT_DIR", t.TempDir())
	d, _, dev := rig(t)
	adapter := &launchDevice{devStub: dev, exit: p.ExitCrash}
	d.registry.entries[0].device = func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
		return adapter, nil
	}
	return d, adapter
}

func TestLaunchExitPreservesLease(t *testing.T) {
	d, dev := launchRig(t)
	dev.liveSamples = 1
	s, err := d.Up(t.Context(), p.UpRequest{AppID: "app", WaitStableMS: 200})
	if err != nil {
		t.Fatal(err)
	}
	check := func(s p.SessionInfo) {
		t.Helper()
		c := s.AppCheck
		if s.Phase != p.PhaseLeased || s.AppPID != 0 || s.AppStatus != p.AppStatusCrashedOnLaunch || c == nil || c.Alive || c.Stage != "stability" || c.CheckedAt.IsZero() || !strings.Contains(c.FailureReason, "17") {
			t.Fatalf("session %+v check %+v", s, c)
		}
		if !strings.Contains(c.CrashSummary, "keychain write failed") || strings.ContainsAny(c.CrashSummary, "\n\x1b") || strings.Contains(c.CrashSummary, "private") || len([]rune(c.CrashSummary)) > 500 {
			t.Fatalf("unsafe summary %q", c.CrashSummary)
		}
		st, err := os.Stat(c.LastScreenshotPath)
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatal(st, err)
		}
		data, err := os.ReadFile(c.LastScreenshotPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := png.Decode(bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	check(s)
	path := p.RouteSessionByID + s.Identity.SessionID + "/"
	h := d.Handler()
	var deploy p.DeployResponse
	rpc(t, h, "POST", path+p.SubDeploy, `{"artifact_path":"test.app","wait_stable_ms":200}`, 200, &deploy)
	check(deploy.Session)
	if deploy.AppStatus != s.AppStatus || deploy.AppCheck == nil || *deploy.AppCheck != *deploy.Session.AppCheck || len(d.List()) != 1 {
		t.Fatal(deploy)
	}
	for _, sub := range []string{p.SubProc, p.SubScreenshot, p.SubEvents} {
		rpc(t, h, "GET", path+sub, "", 200, nil)
	}
	if err := d.Down(s.Identity.SessionID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*p.AppHealthReport{s.AppCheck, deploy.AppCheck} {
		if _, err := os.Stat(c.LastScreenshotPath); !os.IsNotExist(err) {
			t.Fatal("leaked diagnostic", err)
		}
	}
}

func TestStartupChecks(t *testing.T) {
	d, dev := launchRig(t)
	up := func(q p.UpRequest) p.SessionInfo {
		t.Helper()
		s, err := d.Up(t.Context(), q)
		if err != nil || s.Phase != p.PhaseLeased || s.AppCheck == nil {
			t.Fatal(s, err)
		}
		return s
	}
	if s := up(p.UpRequest{}); s.AppStatus != p.AppStatusNone || s.AppCheck.Stage != "none" || s.AppCheck.Alive || s.AppCheck.CheckedAt.IsZero() || dev.samples != 0 {
		t.Fatal(s)
	}
	dev.exit = p.ExitNormal
	if s := up(p.UpRequest{AppID: "app"}); s.AppStatus != p.AppStatusExited || dev.samples != 1 {
		t.Fatal(s)
	}
	dev.probeErr = errors.ErrUnsupported
	if s := up(p.UpRequest{AppID: "app"}); s.AppStatus != p.AppStatusUnknown || s.AppCheck.Alive || s.AppCheck.FailureReason != "" {
		t.Fatal(s)
	}
	dev.probeErr, dev.liveSamples = nil, 1000
	s := up(p.UpRequest{AppID: "app", WaitStableMS: 20, WaitVisible: "Welcome", WaitForeground: "app"})
	if c := s.AppCheck; s.AppStatus != p.AppStatusRunning || !c.Alive || c.Stage != "ready" || c.StableMS < 20 || c.VisibleText != "Welcome" || c.ForegroundApp != "app/Main" || dev.samples < 2 {
		t.Fatal(s, c)
	}
	s = up(p.UpRequest{AppID: "app", WaitVisible: "missing"})
	if c := s.AppCheck; s.AppStatus != p.AppStatusRunning || !c.Alive || c.Stage != "visible" || c.FailureReason == "" || c.LastScreenshotPath == "" {
		t.Fatal(s, c)
	}
}

func TestArtifactProvenance(t *testing.T) {
	d, _, _ := rig(t)
	dir := t.TempDir()
	artifact := filepath.Join(dir, "demo.apk")
	write := func(path, contents string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256([]byte(contents)))
	}
	first := write(artifact, "old")
	s, err := d.Up(t.Context(), p.UpRequest{ArtifactPath: artifact, WorkspaceDir: dir})
	if err != nil || s.ArtifactSHA256 != first || s.ArtifactSource != artifact || s.WorkspaceDir != dir {
		t.Fatal(s, err)
	}
	second := write(artifact, "new")
	var r p.DeployResponse
	body, _ := json.Marshal(p.DeployRequest{ArtifactPath: artifact, ArtifactSource: "current"})
	rpc(t, d.Handler(), "POST", p.RouteSessionByID+s.Identity.SessionID+"/"+p.SubDeploy, string(body), 200, &r)
	got := d.List()[0]
	if s.AppID != r.AppID || first == r.ArtifactSHA256 || r.ArtifactSHA256 != second || r.ArtifactSource != "current" || got.ArtifactSHA256 != second || got.ArtifactSource != "current" {
		t.Fatal(r, got)
	}
	bundle := filepath.Join(dir, "Demo.app")
	if err := os.Mkdir(bundle, 0700); err != nil {
		t.Fatal(err)
	}
	plist := write(filepath.Join(bundle, "Info.plist"), "metadata")
	if artifactDigest(bundle, "build") != plist || artifactDigest(bundle, first) != first {
		t.Fatal("missing bundle provenance")
	}
	binary := write(filepath.Join(bundle, "Demo"), "binary")
	if artifactDigest(bundle, "build") != binary || artifactDigest("synthetic", "fixture") != "fixture" {
		t.Fatal("missing executable or build fallback")
	}
}

func TestCrashWhileWaitingForForeground(t *testing.T) {
	d, dev := launchRig(t)
	dev.liveSamples = 1
	s, err := d.Up(t.Context(), p.UpRequest{AppID: "app", WaitForeground: "app.other"})
	if err != nil || s.Phase != p.PhaseLeased || s.AppStatus != p.AppStatusCrashedOnLaunch || s.AppCheck.Stage != "stability" || s.AppCheck.Alive {
		t.Fatal(s, s.AppCheck, err)
	}
}

func TestCanceledDeployDoesNotPassStability(t *testing.T) {
	d, dev := launchRig(t)
	dev.liveSamples = 1000
	info, err := d.Up(t.Context(), p.UpRequest{})
	if err != nil {
		t.Fatal(err)
	}
	s := d.lookup(info.Identity.SessionID)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = s.run(ctx, func(ctx context.Context) (any, error) {
		return s.deploy(ctx, p.DeployRequest{ArtifactPath: "test.app", WaitStableMS: 1000})
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	got := d.List()[0]
	if got.AppStatus != p.AppStatusUnknown || got.AppCheck == nil || got.AppCheck.Alive || got.AppCheck.FailureReason == "" {
		t.Fatal(got, got.AppCheck)
	}
}

type displayStub struct {
	*runtimeStub
	err    error
	latest *[]bool
}

func (d displayStub) CaptureFrame(ctx context.Context, id string) ([]byte, int, int, error) {
	if id != "vm" {
		return nil, 0, 0, errors.New("wrong instance")
	}
	if d.latest != nil {
		*d.latest = append(*d.latest, providers.LatestFrame(ctx))
	}
	return []byte("qmp"), 2, 1, d.err
}

// A recording may take the newest frame the display has. A screenshot,
// often taken right after input, waits for one that shows it.
func TestRecordingTakesLatestFrame(t *testing.T) {
	var latest []bool
	s := &session{provider: displayStub{runtimeStub: &runtimeStub{}, latest: &latest}, device: &devStub{}}
	s.info.Identity = p.IdentityTuple{InstanceID: "vm", Epoch: 3}
	if _, err := (recordingDevice{s}).CaptureFrame(t.Context(), 3); err != nil {
		t.Fatal(err)
	}
	if _, err := s.capture(t.Context(), 3); err != nil {
		t.Fatal(err)
	}
	if len(latest) != 2 || !latest[0] || latest[1] {
		t.Fatalf("latest-frame marks: %v", latest)
	}
}

// Recording prefers the hypervisor display and falls back to the device.
func TestRecordingDisplaySource(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider providers.RuntimeProvider
		want     string
	}{
		{"hypervisor", displayStub{runtimeStub: &runtimeStub{}}, "qmp"},
		{"unsupported", displayStub{runtimeStub: &runtimeStub{}, err: errors.ErrUnsupported}, "\x01"},
		{"device", &runtimeStub{}, "\x01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev := &devStub{}
			s := &session{provider: tc.provider, device: dev}
			s.info.Identity = p.IdentityTuple{InstanceID: "vm", Epoch: 3}
			frame, err := recordingDevice{s}.CaptureFrame(t.Context(), 3)
			if err != nil || string(frame.Data) != tc.want || frame.Epoch != 3 {
				t.Fatal(frame, err)
			}
			// Screenshots use the same source.
			frame, err = s.capture(t.Context(), 3)
			if err != nil || string(frame.Data) != tc.want {
				t.Fatal(frame, err)
			}
		})
	}
	s := &session{provider: displayStub{runtimeStub: &runtimeStub{}, err: errors.New("monitor busy")}, device: &devStub{}}
	s.info.Identity = p.IdentityTuple{InstanceID: "vm", Epoch: 3}
	if _, err := (recordingDevice{s}).CaptureFrame(t.Context(), 3); err == nil {
		t.Fatal("hid display error")
	}
}

type unavailableStub struct{ *runtimeStub }

func (unavailableStub) Name() string     { return "unavailable" }
func (unavailableStub) Available() error { return errors.New("no runner in this build") }

// An unavailable provider is skipped for the next one, and named when it is
// the only candidate.
func TestUnavailableProviderFallsThrough(t *testing.T) {
	ok := &runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true}}
	reg := Registry{}
	device := func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
		return &devStub{}, nil
	}
	reg.Register(func() providers.RuntimeProvider { return unavailableStub{&runtimeStub{}} }, device, nil)
	reg.Register(func() providers.RuntimeProvider { return ok }, device, nil)
	d := New(reg)
	defer d.Close()
	info, err := d.Up(t.Context(), p.UpRequest{Target: p.TargetIOS})
	if err != nil || info.Provider != "test" {
		t.Fatal(info, err)
	}
	_, err = d.Up(t.Context(), p.UpRequest{Target: p.TargetIOS, Provider: "unavailable"})
	if err == nil || !strings.Contains(err.Error(), "no runner in this build") {
		t.Fatal(err)
	}
}

// busyStub refuses to make an instance while another session holds what it
// needs, or starts one that it then cannot run.
type busyStub struct {
	*runtimeStub
	inCreate bool
}

func (b busyStub) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	if b.inCreate {
		return nil, providers.Busy("the snapshot runs in another session")
	}
	return b.runtimeStub.Create(ctx, s)
}

func (b busyStub) Start(context.Context, string) error {
	return providers.Busy("two VMs run already")
}

func (b busyStub) Destroy(ctx context.Context, id string) error {
	b.destroyed.Add(1)
	return errors.New("unknown instance")
}

// A start held up by other sessions is a conflict, and a refused Create
// leaves no cleanup error behind.
func TestUpBusy(t *testing.T) {
	for _, inCreate := range []bool{true, false} {
		rt := &runtimeStub{}
		reg := Registry{}
		reg.Register(func() providers.RuntimeProvider { return busyStub{rt, inCreate} }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
			return &devStub{}, nil
		}, nil)
		d := New(reg)
		_, err := d.Up(t.Context(), p.UpRequest{Target: p.TargetIOS})
		var api *apiError
		if !errors.As(err, &api) || api.status != 409 || api.code != "host_busy" {
			t.Fatal(inCreate, err)
		}
		if strings.Contains(err.Error(), "unknown instance") != !inCreate || rt.destroyed.Load() == 0 {
			t.Fatal(inCreate, err, rt.destroyed.Load())
		}
		d.Close()
	}
}

// appResetStub is a provider that resets only the whole device, like the
// QEMU and HarmonyOS providers.
type appResetStub struct{ *runtimeStub }

func (appResetStub) Reset(_ context.Context, _ string, scope p.ResetScope) error {
	if scope != p.ResetDevice {
		return errors.ErrUnsupported
	}
	return nil
}

type stoppingDev struct {
	*devStub
	stops atomic.Int32
}

func (dev *stoppingDev) StopApp(context.Context, string) error { dev.stops.Add(1); return nil }

type scopedStub struct{ appResetStub }

func (scopedStub) ResetScopes() []p.ResetScope { return []p.ResetScope{p.ResetDevice} }

// A process reset restarts the app through the adapter, and an unsupported
// scope is refused without ending the session. A provider that lists its
// scopes is not asked, and the refusal leaves the epoch alone.
func TestResetFallbacks(t *testing.T) {
	for _, listed := range []bool{false, true} {
		base := appResetStub{&runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true}}}
		var rt providers.RuntimeProvider = base
		if listed {
			rt = scopedStub{base}
		}
		dev := &stoppingDev{devStub: &devStub{}}
		reg := Registry{Share: &shareStub{}}
		reg.Register(func() providers.RuntimeProvider { return rt }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) { return dev, nil }, nil)
		d := New(reg)
		h := d.Handler()
		var info p.SessionInfo
		rpc(t, h, "POST", p.RouteSessions, `{"target":"ios","app_id":"app"}`, 200, &info)
		path := p.RouteSessionByID + info.Identity.SessionID + "/"
		rpc(t, h, "POST", path+p.SubReset, `{"scope":"process"}`, 200, &info)
		if dev.stops.Load() != 1 || info.AppPID != 42 || info.AppStatus != p.AppStatusRunning || info.Phase != p.PhaseLeased || info.Identity.Epoch != 2 {
			t.Fatal(listed, dev.stops.Load(), info)
		}
		rpc(t, h, "POST", path+p.SubReset, `{"scope":"app-data"}`, 501, nil)
		rpc(t, h, "GET", strings.TrimSuffix(path, "/"), "", 200, &info)
		if info.Phase != p.PhaseLeased || listed && (info.Identity.Epoch != 2 || info.AppPID != 42) {
			t.Fatal(listed, info)
		}
		if base.destroyed.Load() != 0 {
			t.Fatal("unsupported reset destroyed the session")
		}
		d.Close()
	}
}

// writeHap builds a HAP package: a zip whose root carries the manifest.
func writeHap(t *testing.T, dir, name string, entries map[string]string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for n, body := range entries {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err = zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

type hapRuntime struct{ *runtimeStub }

func (*hapRuntime) SupportedTargets() []p.TargetOS { return []p.TargetOS{p.TargetHarmonyOS} }

// hapDevice speaks for the guest: it installs, launches and reports the
// process, and answers a proc for a session that holds no app the way the
// real adapter does, naming the last install when there was one.
type hapDevice struct {
	*devStub
	report  adapters.DeployReport
	install error
	launch  error
	deploys int
}

func (d *hapDevice) DeployApp(context.Context, string, p.DeployMode) (adapters.DeployReport, error) {
	d.deploys++
	return d.report, d.install
}
func (d *hapDevice) LaunchApp(context.Context, string) (int, error) {
	if d.launch != nil {
		return 0, d.launch
	}
	return 42, nil
}
func (d *hapDevice) ProcessGroup(_ context.Context, id string) (*p.ProcessGroupStatus, error) {
	if id == "" {
		msg := "no app is deployed in this session"
		if d.install != nil {
			msg += "; last install: " + d.install.Error()
		}
		return nil, errors.New(msg)
	}
	return &p.ProcessGroupStatus{AppID: id, Members: []p.ProcessMember{{Role: "main", PID: 42, Running: true}}}, nil
}

func hapRig(t *testing.T) (*Daemon, *hapDevice) {
	t.Helper()
	rt := &hapRuntime{&runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true}}}
	// The install names no process, so the session has to launch the app
	// itself, as it does with a real guest.
	dev := &hapDevice{devStub: &devStub{}, report: adapters.DeployReport{AppID: hapBundle, BuildID: "v1"}}
	reg := Registry{Share: &shareStub{}}
	reg.Register(func() providers.RuntimeProvider { return rt }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) { return dev, nil }, nil)
	d := New(reg)
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d, dev
}

const hapBundle = "com.aliyun.tongyi4ohos"

func TestDeployHapBundle(t *testing.T) {
	dir := t.TempDir()
	const perm = "ohos.permission.READ_IMAGEVIDEO"
	rejected := "hdc install failed (code:9568289, permissions: " + perm + "): [Fail] failed to install."
	corrupt := filepath.Join(dir, "corrupt.hap")
	if err := os.WriteFile(corrupt, []byte("not a zip at all"), 0600); err != nil {
		t.Fatal(err)
	}
	hap := writeHap(t, dir, "app.hap", map[string]string{"module.json": `{"app":{"bundleName":"` + hapBundle + `"}}`})
	bare := writeHap(t, dir, "bare.hap", map[string]string{"README.md": "hi"})
	for _, tc := range []struct {
		name             string
		up               p.UpRequest
		deploy           p.DeployRequest
		install          error
		status           int
		code             string
		message, wantApp string
		deploys          int
		proc             string
	}{
		{
			name: "matching id", up: p.UpRequest{AppID: hapBundle},
			deploy: p.DeployRequest{ArtifactPath: hap}, status: 200, wantApp: hapBundle, deploys: 1,
		},
		{
			name:   "no caller id follows the hap",
			deploy: p.DeployRequest{ArtifactPath: hap}, status: 200, wantApp: hapBundle, deploys: 1,
		},
		{
			name:   "mismatched id fails before the install",
			deploy: p.DeployRequest{ArtifactPath: hap, AppID: "com.other.app"}, status: 400, code: "invalid_request",
			message: `app id "com.other.app" does not match the HAP bundle "` + hapBundle + `"`,
		},
		{
			name: "the session id takes part", up: p.UpRequest{AppID: "com.foo"}, wantApp: "com.foo",
			deploy: p.DeployRequest{ArtifactPath: hap}, status: 400, code: "invalid_request",
			message: `app id "com.foo" does not match the HAP bundle "` + hapBundle + `"`,
		},
		{
			name:   "no manifest leaves the caller alone",
			deploy: p.DeployRequest{ArtifactPath: bare, AppID: "com.other.app"}, status: 200, wantApp: hapBundle, deploys: 1,
		},
		{
			name:   "corrupt zip still installs",
			deploy: p.DeployRequest{ArtifactPath: corrupt, AppID: "com.other.app"}, status: 200, wantApp: hapBundle, deploys: 1,
		},
		{
			name:   "a rejected install is reported and remembered",
			deploy: p.DeployRequest{ArtifactPath: hap}, install: errors.New(rejected), status: 500, code: "operation_failed", message: rejected, deploys: 1,
			proc: "no app is deployed in this session; last install: " + rejected,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, dev := hapRig(t)
			h := d.Handler()
			s, err := d.Up(t.Context(), tc.up)
			if err != nil {
				t.Fatal(err)
			}
			dev.install = tc.install
			body, err := json.Marshal(tc.deploy)
			if err != nil {
				t.Fatal(err)
			}
			var out struct {
				p.DeployResponse
				Code, Message string
			}
			rpc(t, h, "POST", p.RouteSessionByID+s.Identity.SessionID+"/"+p.SubDeploy, string(body), tc.status, &out)
			if out.Code != tc.code || out.Message != tc.message || dev.deploys != tc.deploys {
				t.Fatalf("deploy %q %q, deploys %d", out.Code, out.Message, dev.deploys)
			}
			var info p.SessionInfo
			rpc(t, h, "GET", p.RouteSessionByID+s.Identity.SessionID, "", 200, &info)
			if info.AppID != tc.wantApp {
				t.Fatalf("session app id %q, want %q", info.AppID, tc.wantApp)
			}
			if tc.proc == "" {
				return
			}
			var api p.APIError
			rpc(t, h, "GET", p.RouteSessionByID+s.Identity.SessionID+"/"+p.SubProc, "", 500, &api)
			if api.Message != tc.proc {
				t.Fatalf("proc said %q", api.Message)
			}
		})
	}
}

// Up deploys the artifact it is given, so the session follows the bundle the
// HAP declares there just as it does on a later deploy.
func TestUpArtifactFollowsHap(t *testing.T) {
	dir := t.TempDir()
	hap := writeHap(t, dir, "app.hap", map[string]string{"module.json": `{"app":{"bundleName":"` + hapBundle + `"}}`})
	d, dev := hapRig(t)
	s, err := d.Up(t.Context(), p.UpRequest{ArtifactPath: hap})
	if err != nil {
		t.Fatal(err)
	}
	if s.AppID != hapBundle || dev.deploys != 1 || s.AppStatus != p.AppStatusRunning {
		t.Fatal(s, dev.deploys)
	}
	if _, err := d.Up(t.Context(), p.UpRequest{AppID: "com.other.app", ArtifactPath: hap}); err == nil || !strings.Contains(err.Error(), `app id "com.other.app" does not match the HAP bundle "`+hapBundle+`"`) {
		t.Fatal(err)
	}
}

// The install already happened when the launch fails. Both facts belong in
// the answer: the install result and the launch failure, separately.
func TestLaunchFailureAfterInstall(t *testing.T) {
	dir := t.TempDir()
	hap := writeHap(t, dir, "app.hap", map[string]string{"module.json": `{"app":{"bundleName":"` + hapBundle + `"}}`})
	d, dev := hapRig(t)
	dev.launch = errors.New("missing app PID")
	h := d.Handler()
	s, err := d.Up(t.Context(), p.UpRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		p.DeployResponse
		Code, Message string
	}
	rpc(t, h, "POST", p.RouteSessionByID+s.Identity.SessionID+"/"+p.SubDeploy, `{"artifact_path":"`+hap+`"}`, 500, &out)
	if out.Message != "install succeeded; launch failed: missing app PID" {
		t.Fatal(out.Message)
	}
	var info p.SessionInfo
	rpc(t, h, "GET", p.RouteSessionByID+s.Identity.SessionID, "", 200, &info)
	if info.AppID != hapBundle || info.AppPID != 0 || info.AppStatus != p.AppStatusUnknown {
		t.Fatal(info)
	}
	if info.AppCheck == nil || info.AppCheck.Stage != "launch" || info.AppCheck.FailureReason != "missing app PID" || info.AppCheck.Alive {
		t.Fatal(info.AppCheck)
	}
}
