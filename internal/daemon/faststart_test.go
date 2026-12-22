package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"clivm/internal/adapters"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

type templateRuntime struct {
	*runtimeStub
	template, checkpoint string
}

func (rt *templateRuntime) TemplateDir() string { return rt.template }
func (rt *templateRuntime) Create(ctx context.Context, s providers.InstanceSpec) (*providers.InstanceHandle, error) {
	rt.checkpoint = s.CheckpointPath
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
	check := func(label string, req p.UpRequest, want string) {
		t.Helper()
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
	fast = "foreign"
	check("other provider", p.UpRequest{Target: p.TargetIOS}, "")
	fast = "deleted"
	check("deleted", p.UpRequest{Target: p.TargetIOS}, "")
	fast = "ready"
	if err := os.Chtimes(base, time.Time{}, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	check("changed template", p.UpRequest{Target: p.TargetIOS}, "")
}
