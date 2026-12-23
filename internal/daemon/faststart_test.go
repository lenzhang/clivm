package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

type templateRuntime struct {
	*runtimeStub
	template, checkpoint string
	cold                 bool
}

func (rt *templateRuntime) TemplateDir() string { return rt.template }
func (rt *templateRuntime) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	rt.checkpoint, rt.cold = s.CheckpointPath, s.Cold
	return rt.runtimeStub.Create(ctx, s)
}

// Without a snapshot in the request, a session starts from the target's fast
// start snapshot as long as that fits the provider and its template.
func TestFastStart(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	t.Setenv("CLIVM_SNAPSHOT_DIR", root)
	rt := &templateRuntime{template: t.TempDir(), runtimeStub: &runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true}}}
	base := filepath.Join(rt.template, "disk.raw")
	if err := os.WriteFile(base, make([]byte, 1<<20), 0600); err != nil {
		t.Fatal(err)
	}
	var fast string
	reg := Registry{Share: &shareStub{}, FastStart: func(target p.TargetOS) string {
		if target != p.TargetIOS {
			t.Error(target)
		}
		return fast
	}}
	reg.Register(func() providers.RuntimeProvider { return rt }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
		return &devStub{}, nil
	}, nil)
	d := New(reg)
	defer d.Close()
	for name, provider := range map[string]string{"ready": rt.Name(), "foreign": "other", "named": rt.Name()} {
		_, err := d.snapshots.Create(t.Context(), p.SnapshotInfo{Name: name, Target: p.TargetIOS, Provider: provider}, rt.template, func(dir string) (providers.SnapshotArtifact, error) {
			return providers.SnapshotArtifact{}, exec.Command("qemu-img", "create", "-q", "-f", "qcow2", "-F", "raw", "-b", base, filepath.Join(dir, "disk.qcow2")).Run()
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The guest continues unless told otherwise. note is part of what the
	// session says about a start that is slower than it could be.
	note := ""
	check := func(label string, req p.UpRequest, want string) {
		t.Helper()
		rt.report.Continued = want != "" && !req.Cold
		s, err := d.Up(t.Context(), req)
		if err != nil {
			t.Fatal(label, err)
		}
		path := ""
		if want != "" {
			path = filepath.Join(root, want)
		}
		if s.Snapshot != want || rt.checkpoint != path {
			t.Errorf("%s: snapshot %q from %q, want %q", label, s.Snapshot, rt.checkpoint, want)
		}
		if start := map[bool]p.StartMode{true: p.StartContinued, false: p.StartBooted}[rt.report.Continued]; s.Start != start || rt.cold != req.Cold {
			t.Errorf("%s: start %q, cold %t", label, s.Start, rt.cold)
		}
		if (s.StartNote != "") != (note != "") || !strings.Contains(s.StartNote, note) {
			t.Errorf("%s: note %q, want %q", label, s.StartNote, note)
		}
		if want != "" {
			if err := d.DeleteSnapshot(want); err == nil {
				t.Errorf("%s: deleted a snapshot in use", label)
			}
		}
		if err := d.Down(s.Identity.SessionID); err != nil {
			t.Fatal(err)
		}
	}
	check("off", p.UpRequest{Target: p.TargetIOS}, "")
	fast = "ready"
	check("on", p.UpRequest{Target: p.TargetIOS}, "ready")
	check("no target", p.UpRequest{}, "ready")
	check("cold", p.UpRequest{Target: p.TargetIOS, Cold: true}, "")
	check("snapshot", p.UpRequest{Snapshot: "named"}, "named")
	check("cold snapshot", p.UpRequest{Snapshot: "named", Cold: true}, "named")
	fast = "foreign"
	check("other provider", p.UpRequest{Target: p.TargetIOS}, "")
	fast, note = "deleted", "clivm setup --target ios --fast-start"
	check("deleted", p.UpRequest{Target: p.TargetIOS}, "")
	fast, note = "ready", "the template has changed since"
	if err := os.Chtimes(base, time.Time{}, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	check("changed template", p.UpRequest{Target: p.TargetIOS}, "")
}

// fittingRuntime has no template directory and compares snapshots itself.
type fittingRuntime struct {
	*templateRuntime
	fits error
}

func (r *fittingRuntime) TemplateDir() string       { return "" }
func (r *fittingRuntime) SnapshotFits(string) error { return r.fits }

// A provider's own check decides, and a guest that booted all the same does
// not count as one from the snapshot.
func TestFastStartFitter(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLIVM_SNAPSHOT_DIR", root)
	rt := &fittingRuntime{templateRuntime: &templateRuntime{runtimeStub: &runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true, Continued: true}}}}
	reg := Registry{Share: &shareStub{}, FastStart: func(p.TargetOS) string { return "ready" }}
	reg.Register(func() providers.RuntimeProvider { return rt }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
		return &devStub{}, nil
	}, nil)
	d := New(reg)
	defer d.Close()
	if _, err := d.snapshots.Create(t.Context(), p.SnapshotInfo{Name: "ready", Target: p.TargetIOS, Provider: rt.Name()}, "", func(dir string) (providers.SnapshotArtifact, error) {
		return providers.SnapshotArtifact{Metadata: map[string]string{"memory": "saved"}}, os.WriteFile(filepath.Join(dir, "ram.bin"), []byte("ram"), 0600)
	}); err != nil {
		t.Fatal(err)
	}
	up := func() p.SessionInfo {
		t.Helper()
		s, err := d.Up(t.Context(), p.UpRequest{Target: p.TargetIOS})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Down(s.Identity.SessionID); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := up(); s.Snapshot != "ready" || s.Start != p.StartContinued || s.StartNote != "" {
		t.Fatal(s)
	}
	rt.report.Continued, rt.report.StartNote = false, "another renderer"
	if s := up(); s.Snapshot != "" || s.Start != p.StartBooted || !strings.HasPrefix(s.StartNote, "another renderer. clivm setup --target ios --fast-start") {
		t.Fatal(s)
	}
	rt.report.StartNote, rt.fits = "", errors.New("the AVD has changed")
	if s := up(); s.Snapshot != "" || rt.checkpoint != "" || !strings.Contains(s.StartNote, "the AVD has changed") {
		t.Fatal(s, rt.checkpoint)
	}
}

type optInRuntime struct{ *templateRuntime }

func (*optInRuntime) OptIn() bool { return true }

type wrapped struct{ providers.RuntimeProvider }

func (w wrapped) Unwrap() providers.RuntimeProvider { return w.RuntimeProvider }

// Only a request that names such a provider gets it, also when no other one
// serves the target.
func TestOptIn(t *testing.T) {
	rt := &optInRuntime{&templateRuntime{runtimeStub: &runtimeStub{report: providers.BarrierReport{ChannelOK: true, NetworkResetOK: true, GraphicsCanaryOK: true}}}}
	reg := Registry{Share: &shareStub{}}
	reg.Register(func() providers.RuntimeProvider { return wrapped{rt} }, func(context.Context, *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
		return &devStub{}, nil
	}, nil)
	d := New(reg)
	defer d.Close()
	for _, req := range []p.UpRequest{{Target: p.TargetIOS}, {}} {
		if s, err := d.Up(t.Context(), req); err == nil || !strings.Contains(err.Error(), "clivm setup") {
			t.Fatal(s, err)
		}
	}
	if _, err := d.Up(t.Context(), p.UpRequest{Target: p.TargetIOS, Provider: "other"}); err == nil || !strings.Contains(err.Error(), "other") || !strings.Contains(err.Error(), rt.Name()) {
		t.Fatal(err)
	}
	if s, err := d.Up(t.Context(), p.UpRequest{Target: p.TargetIOS, Provider: rt.Name()}); err != nil || s.Provider != rt.Name() {
		t.Fatal(s, err)
	}
}
