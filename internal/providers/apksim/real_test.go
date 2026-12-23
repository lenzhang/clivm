package apksim

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

// TestRealApksim drives a release of apksim with the Compose test app that
// belongs to it:
//
//	CLIVM_TEST_APKSIM=/path/apksim CLIVM_TEST_APKSIM_APK=/path/apksim-testapp.apk \
//	    CLIVM_TEST_APKSIM_STATE=/path/state go test -count=1 -v -run TestReal ./internal/providers/apksim
//
// The state folder keeps apksim's caches between runs.
func TestRealApksim(t *testing.T) {
	binary, apk, state := os.Getenv("CLIVM_TEST_APKSIM"), os.Getenv("CLIVM_TEST_APKSIM_APK"), os.Getenv("CLIVM_TEST_APKSIM_STATE")
	if binary == "" || apk == "" || state == "" {
		t.Skip("set CLIVM_TEST_APKSIM, CLIVM_TEST_APKSIM_APK and CLIVM_TEST_APKSIM_STATE")
	}
	ctx := t.Context()
	r := New(binary, state)
	if err := r.Available(); err != nil {
		t.Skip(err)
	}
	const id, pkg = "real", "dev.apksim.composeapp"
	h, err := r.Create(ctx, providers.InstanceSpec{InstanceID: id, WorkDir: t.TempDir(), Recipe: p.EnvironmentRecipe{AppID: pkg}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Destroy(ctx, id)
	if err := r.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	a, _ := r.Adapter(id)
	took := func(what string, f func() error) {
		t.Helper()
		start := time.Now()
		if err := f(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		t.Logf("%s in %d ms", what, time.Since(start).Milliseconds())
	}
	if f, err := a.CaptureFrame(ctx, 1); err != nil || f.Width == 0 {
		t.Fatal(f, err)
	}
	took("deploy", func() error { _, err := a.DeployApp(ctx, apk, p.DeployUpgrade); return err })
	s := a.App.State()
	t.Logf("%+v", s)
	if !s.Running || s.Package != pkg || !strings.HasPrefix(s.DataDir, state) {
		t.Fatal(s)
	}
	var ui *p.UISnapshot
	took("UI tree", func() (err error) { ui, err = a.InspectUI(ctx, 1, p.UIQuery{}); return })
	for _, n := range ui.Nodes[:min(12, len(ui.Nodes))] {
		t.Logf("%+v", n)
	}
	took("tap", func() error {
		rep, err := a.PerformAction(ctx, 1, p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Name: "Search places"}})
		if err == nil && rep.Status != p.ExecApplied {
			t.Fatal(rep)
		}
		return err
	})
	took("type", func() error {
		_, err := a.PerformAction(ctx, 1, p.ActionRequest{Kind: p.ActionType, Text: "Kyoto é"})
		return err
	})
	time.Sleep(300 * time.Millisecond)
	if ui, err = a.InspectUI(ctx, 1, p.UIQuery{FindText: "Kyoto é"}); err != nil || len(ui.Nodes) == 0 {
		t.Fatal("the text did not reach the field", ui, err)
	}
	took("swipe", func() error {
		_, err := a.PerformAction(ctx, 1, p.ActionRequest{Kind: p.ActionSwipe, From: &p.Rect{X: 400, Y: 1300}, To: &p.Rect{X: 400, Y: 600}})
		return err
	})
	took("screenshot", func() error { f, err := a.CaptureFrame(ctx, 1); t.Log(f.Width, f.Height, len(f.Data)); return err })
	for _, scope := range r.ResetScopes() {
		took("reset "+string(scope), func() error { return r.Reset(ctx, id, scope) })
		if g, err := a.ProcessGroup(ctx, pkg); err != nil || g.Members[0].Running || g.Members[0].ExitClass != p.ExitNormal {
			t.Fatal(g, err)
		}
		took("launch", func() error { _, err := a.LaunchApp(ctx, pkg); return err })
	}
	data := a.App.State().DataDir
	took("destroy", func() error { return r.Destroy(ctx, id) })
	if left, _ := filepath.Glob(filepath.Dir(data) + "/" + strings.TrimSuffix(filepath.Base(data), "-0") + "*"); len(left) > 0 {
		t.Fatal("data left behind", left)
	}
	if _, err := os.Stat(h.WorkDir); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
