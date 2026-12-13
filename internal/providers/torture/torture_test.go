package torture

import (
	"bytes"
	"context"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T, r *Provider, id string) *Instance {
	t.Helper()
	_, err := r.Create(t.Context(), providers.InstanceSpec{InstanceID: id, WorkDir: t.TempDir()})
	check(t, err)
	t.Cleanup(func() { check(t, r.Destroy(context.Background(), id)) })
	check(t, r.Start(t.Context(), id))
	a, err := r.Instance(id)
	check(t, err)
	return a
}

func action(t *testing.T, a *Instance, ref string, want p.ExecutionStatus) {
	t.Helper()
	report, err := a.PerformAction(t.Context(), a.Epoch(), p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Ref: ref}, ActionID: "same-id"})
	check(t, err)
	if report.Status != want {
		t.Fatalf("%s: %+v", ref, report)
	}
}

func find(t *testing.T, a *Instance, ref string) p.UINode {
	t.Helper()
	s, err := a.InspectUI(t.Context(), a.Epoch(), p.UIQuery{})
	check(t, err)
	for _, n := range s.Nodes {
		if n.Ref == ref {
			return n
		}
	}
	t.Fatalf("missing %s", ref)
	return p.UINode{}
}

func count(t *testing.T, a *Instance, want int) {
	t.Helper()
	for _, backup := range []bool{true, false} {
		rows, err := a.query(t.Context(), "app.db", "SELECT count(*) AS n FROM orders", backup)
		check(t, err)
		if len(rows) != 1 || rows[0]["n"] != float64(want) {
			t.Fatalf("expected %d, got %v", want, rows)
		}
	}
}

func TestGroundTruth(t *testing.T) {
	r := NewProvider()
	a := setup(t, r, "one")
	b := setup(t, r, "two")
	ctx := t.Context()
	before := find(t, a, "@e_submit")
	timer := find(t, a, "@e_countdown")
	deadline := time.Now().Add(time.Second)
	for find(t, a, "@e_countdown").Value == timer.Value {
		if time.Now().After(deadline) {
			t.Fatal("timer stalled")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if before.SubtreeRevision != find(t, a, "@e_submit").SubtreeRevision {
		t.Fatal("timer invalidated form")
	}
	action(t, a, "@e_submit", p.ExecApplied)
	action(t, a, "@e_submit", p.ExecApplied)
	count(t, a, 2)
	count(t, b, 0)
	raw, err := os.ReadFile(a.db.path)
	check(t, err)
	path := filepath.Join(a.dir, "stale.db")
	check(t, os.WriteFile(path, raw, 0600))
	result, err := exec.Command(sqlite, "-init", os.DevNull, path, "select count(*) from orders").Output()
	check(t, err)
	if string(result) != "0\n" {
		t.Fatal("WAL trap inactive")
	}
	events, cursor, err := a.DrainAppEvents(ctx, 1, 0)
	check(t, err)
	var direct, noise, ws int
	for _, e := range events {
		if e.Fields["status"] == "201" && e.Attribution == p.AttrDirect && e.ActionID == "same-id" {
			direct++
		}
		if e.Fields["status"] == "500" && e.Attribution == p.AttrBackground && e.ActionID == "" {
			noise++
		}
		if e.Fields["protocol"] == "websocket" {
			ws++
		}
	}
	if direct != 2 || noise < 2 || ws == 0 || cursor == 0 {
		t.Fatal(events)
	}
	for _, sql := range []string{"DELETE FROM orders", "SELECT 1; DROP TABLE orders", ".shell false", "SELECT readfile('app.db')"} {
		if _, err := a.QueryLiveSQL(ctx, "", sql); err == nil {
			t.Fatal(sql)
		}
	}
}

func TestRecycleAndOverlay(t *testing.T) {
	a := setup(t, NewProvider(), "list")
	ctx := t.Context()
	old := find(t, a, "@e_del_1")
	_, err := a.PerformAction(ctx, 1, p.ActionRequest{Kind: p.ActionScroll})
	check(t, err)
	next := find(t, a, old.Ref)
	if next.Bounds != old.Bounds || old.Name != "删除" || old.ParentItem != "order-1001" || next.ParentItem != "order-1002" {
		t.Fatal(next)
	}
	action(t, a, old.Ref, p.ExecStaleRef)
	req := p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Ref: old.Ref, Fingerprint: &p.NodeFingerprint{Role: old.Role, Label: old.Name, ParentItem: old.ParentItem}}}
	report, err := a.PerformAction(ctx, 1, req)
	check(t, err)
	if report.Status != p.ExecStaleRef || find(t, a, old.Ref).ParentItem != next.ParentItem {
		t.Fatal(report)
	}
	action(t, a, "@e_camera", p.ExecApplied)
	s, err := a.InspectUI(ctx, 1, p.UIQuery{})
	check(t, err)
	if s.SystemModal.Status != p.OverlayBlockingInteractable || s.SystemModal.Title != "Allow Camera?" {
		t.Fatal(s)
	}
	action(t, a, "@e_submit", p.ExecBlocked)
	count(t, a, 0)
	action(t, a, "@sys_allow", p.ExecApplied)
	check(t, a.InjectRemoteInput(ctx, p.RemoteInputEvent{Kind: "tap", X: 35, Y: 130}))
	count(t, a, 1)
	check(t, a.ApplyFixture(ctx, "crash_renderer", nil))
	procs, err := a.ProcessGroup(ctx, "")
	check(t, err)
	if !procs.Members[0].Running || procs.Members[1].Running || procs.Members[1].ExitClass != p.ExitChildProcessExit {
		t.Fatal(procs)
	}
}

func TestBarrierClockReset(t *testing.T) {
	r := NewProvider()
	a := setup(t, r, "clock")
	ctx := t.Context()
	a.SetFaults(Faults{ClockSkew: time.Hour, BrokenGraphics: true})
	b, err := r.VerifyRestoreBarrier(ctx, a.id)
	check(t, err)
	if b.GraphicsCanaryOK || b.ClockSkewMS != 3600000 {
		t.Fatal(b)
	}
	a.SetFaults(Faults{})
	b, err = r.VerifyRestoreBarrier(ctx, a.id)
	check(t, err)
	if !b.GraphicsCanaryOK || !b.ChannelOK || !b.NetworkResetOK {
		t.Fatal(b)
	}
	f, err := a.CaptureFrame(ctx, 1)
	check(t, err)
	_, err = png.Decode(bytes.NewReader(f.Data))
	check(t, err)
	check(t, a.FreezeClock(ctx, time.Date(2030, 12, 31, 23, 59, 40, 0, time.UTC)))
	check(t, a.ApplyFixture(ctx, "subscribed_active", nil))
	now, err := a.AdvanceClock(ctx, 30*time.Second)
	check(t, err)
	ok, _, err := a.VerifyFixture(ctx, "subscribed_expired")
	check(t, err)
	if !ok || now.Year() != 2031 {
		t.Fatal(now)
	}
	action(t, a, "@e_submit", p.ExecApplied)
	for _, scope := range []p.ResetScope{p.ResetProcess, p.ResetAppData, p.ResetDevice, p.ResetScenario} {
		epoch := a.Epoch()
		check(t, r.Reset(ctx, a.id, scope))
		if a.Epoch() != epoch+1 {
			t.Fatal(scope)
		}
		report, err := a.PerformAction(ctx, epoch, p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Ref: "@e_submit"}})
		check(t, err)
		if report.Status != p.ExecStaleRef {
			t.Fatal(report)
		}
		if scope == p.ResetProcess {
			count(t, a, 1)
		} else {
			count(t, a, 0)
		}
	}
}

func TestOutcomeUnknownAndLateEvents(t *testing.T) {
	ctx := t.Context()
	r := NewProvider()
	a := setup(t, r, "outcome")
	a.SetFaults(Faults{DisconnectAfterSubmit: true})
	report, err := a.PerformAction(ctx, 1, p.ActionRequest{Kind: p.ActionTap, ActionID: "lost", Target: p.Selector{Ref: "@e_submit"}})
	if err == nil || report.Status != p.ExecOutcomeUnknown || a.Available(ctx) {
		t.Fatal(report, err)
	}
	check(t, r.Resume(ctx, a.id))
	count(t, a, 1)
	check(t, r.Reset(ctx, a.id, p.ResetScenario))
	check(t, a.ApplyFixture(ctx, "delayed_failure", nil))
	action(t, a, "@e_submit", p.ExecApplied)
	deadline := time.Now().Add(time.Second)
	for {
		events, _, err := a.DrainAppEvents(ctx, 2, 0)
		check(t, err)
		failed := false
		for _, e := range events {
			if e.ActionID == "same-id" && e.Fields["status"] == "503" {
				failed = true
			}
		}
		if failed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("delayed failure missing")
		}
		time.Sleep(10 * time.Millisecond)
	}
	count(t, a, 0)
	action(t, a, "@e_submit", p.ExecApplied)
	check(t, r.Reset(ctx, a.id, p.ResetScenario))
	time.Sleep(200 * time.Millisecond)
	if n := find(t, a, "@e_status"); n.Name != "Ready (0)" {
		t.Fatal("old callback contaminated reset", n)
	}
}

func TestStreaming(t *testing.T) {
	ctx := t.Context()
	r := NewProvider()
	a := setup(t, r, "stream")
	a.BindSession("session")
	check(t, a.InjectRemoteInput(ctx, p.RemoteInputEvent{Kind: "text", Text: "<test>"}))
	f, err := a.CaptureSVG(ctx, 1)
	check(t, err)
	if !bytes.Contains(f.Data, []byte("&lt;test&gt;")) || f.SessionID != "session" {
		t.Fatal("bad SVG or session")
	}
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 4; i++ {
			f, err := a.CaptureFrame(ctx, 1)
			if err != nil {
				done <- err
				return
			}
			if _, err = png.Decode(bytes.NewReader(f.Data)); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for i := 0; i < 4; i++ {
		action(t, a, "@e_submit", p.ExecApplied)
	}
	check(t, <-done)
	count(t, a, 4)
}

func TestSnapshotAllTargets(t *testing.T) {
	r := NewProvider()
	ctx := t.Context()
	for _, target := range r.SupportedTargets() {
		t.Run(string(target), func(t *testing.T) {
			s := providers.InstanceSpec{InstanceID: "original", WorkDir: t.TempDir(), Recipe: p.EnvironmentRecipe{Target: target, AppID: "demo"}}
			_, err := r.Create(ctx, s)
			check(t, err)
			defer r.Destroy(ctx, "original")
			check(t, r.Start(ctx, "original"))
			a, err := r.Instance("original")
			check(t, err)
			_, err = a.DeployApp(ctx, "v1", p.DeployUpgrade)
			check(t, err)
			action(t, a, "@e_submit", p.ExecApplied)
			s.CheckpointPath = t.TempDir()
			artifact, err := r.SaveSnapshot(ctx, "original", s.CheckpointPath, providers.SnapshotSaveOptions{})
			check(t, err)
			if artifact.Target != target {
				t.Fatal(artifact)
			}
			check(t, r.Reset(ctx, "original", p.ResetAppData))
			s.InstanceID = "copy"
			_, err = r.Create(ctx, s)
			check(t, err)
			defer r.Destroy(ctx, "copy")
			check(t, r.Start(ctx, "copy"))
			fork, err := r.Instance("copy")
			check(t, err)
			rows, err := fork.QueryLiveSQL(ctx, "app", "SELECT COUNT(*) AS n FROM orders")
			check(t, err)
			fork.mu.Lock()
			defer fork.mu.Unlock()
			if len(rows) != 1 || rows[0]["n"] != float64(1) || fork.orders != 1 || fork.build != "v1" || fork.status != "Submitted" {
				t.Fatal(rows, fork.orders, fork.build, fork.status)
			}
		})
	}
}
