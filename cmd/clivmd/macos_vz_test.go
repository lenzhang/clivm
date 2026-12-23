package main

import (
	"bytes"
	"context"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"clivm/internal/client"
	p "clivm/internal/protocol"
)

// TestLocalMacOSVZSession runs a macOS guest from a template that clivm
// template prepare --target macos wrote, through the daemon. It deploys the
// Verify Lab app, drives it, reads its database, records it, resets it, and
// saves a snapshot that it restores twice, one session at a time. Set
// CLIVM_TEST_MACOS_VZ_TEMPLATE to the template,
// CLIVM_TEST_MACOS_APP to CLIVMVerifyLabMac.app and CLIVM_VZ_RUNNER to a
// signed clivm-vz-runner. The VM has no window.
func TestLocalMacOSVZSession(t *testing.T) {
	template, app := os.Getenv("CLIVM_TEST_MACOS_VZ_TEMPLATE"), os.Getenv("CLIVM_TEST_MACOS_APP")
	if template == "" || app == "" || os.Getenv("CLIVM_VZ_RUNNER") == "" {
		t.Skip("set CLIVM_TEST_MACOS_VZ_TEMPLATE, CLIVM_TEST_MACOS_APP and CLIVM_VZ_RUNNER for a local headless macOS VM")
	}
	root := t.TempDir()
	work := filepath.Join(root, "instances")
	t.Setenv("CLIVM_EPHEMERAL_DIR", work)
	t.Setenv("CLIVM_SNAPSHOT_DIR", filepath.Join(root, "snapshots"))
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(root, "host.json"))
	t.Setenv("CLIVM_MACOS_TEMPLATE_DIR", template)
	t.Setenv("CLIVM_UNIXNU_TEMPLATE_DIR", "")
	t.Setenv(p.EnvSessionID, "")
	t.Setenv(p.EnvDaemonURL, "")
	t.Setenv(p.EnvSocketPath, filepath.Join(root, "s"))
	ln, err := net.Listen("unix", os.Getenv(p.EnvSocketPath))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	done := make(chan error, 1)
	go func() { done <- serve(ctx, buildDefaultRegistry(nil), []net.Listener{ln}) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if entries, _ := os.ReadDir(work); len(entries) > 0 {
			t.Errorf("leaked instance files: %v", entries)
		}
	}()
	c := client.New()
	const appID = "com.clivm.verifylab.mac"
	start := time.Now()
	s, err := c.Up(ctx, p.UpRequest{Target: p.TargetMacOS, AppID: appID, ArtifactPath: app})
	if err != nil {
		t.Fatal(err)
	}
	sid := s.Identity.SessionID
	defer c.Down(context.WithoutCancel(ctx), sid)
	if s.Provider != "apple-vz" || s.Phase != p.PhaseLeased || s.ClockSkewMS < -1000 || s.ClockSkewMS > 1000 {
		t.Fatalf("unexpected session %+v", s)
	}
	t.Logf("cold boot and deploy took %s, clock skew %d ms", time.Since(start).Round(time.Second), s.ClockSkewMS)

	find := func(id string) p.UINode {
		t.Helper()
		ui, err := c.UI(ctx, sid, p.UIQuery{})
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range ui.Nodes {
			if n.TestID == id {
				return n
			}
		}
		t.Fatalf("no %s in %d nodes", id, len(ui.Nodes))
		return p.UINode{}
	}
	act := func(r p.ActionRequest) {
		t.Helper()
		r.Wait = p.WaitSpec{Mode: p.WaitAck}
		res, err := c.Act(ctx, sid, r)
		if err != nil || res.Execution.Status != p.ExecApplied {
			t.Fatalf("%s: %+v %v", r.Kind, res.Execution, err)
		}
	}
	act(p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "btn_inc5"}})
	act(p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "btn_inc1"}})
	waitFor(t, func() bool { n := find("tv_counter"); return strings.Contains(n.Name+n.Value, "6") })
	act(p.ActionRequest{Kind: p.ActionType, Target: p.Selector{TestID: "input_task"}, Text: "Real guest task"})
	act(p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "btn_submit"}})
	sql := func() string {
		t.Helper()
		res, err := c.StateSQL(ctx, sid, p.SQLQueryRequest{RootAlias: "@sandbox", DBPath: "verifylab.sqlite", Query: "SELECT title FROM tasks"})
		if err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, row := range res.Rows {
			titles = append(titles, row["title"].(string))
		}
		return strings.Join(titles, ",")
	}
	waitFor(t, func() bool { return sql() == "Real guest task" })

	shot, err := c.Screenshot(ctx, sid, false)
	if err != nil {
		t.Fatal(err)
	}
	if img, err := png.DecodeConfig(bytes.NewReader(shot.Data)); err != nil || img.Width < 800 {
		t.Fatalf("screenshot %dx%d: %v", img.Width, img.Height, err)
	}

	// The helper streams the screen, so a recording keeps its rate.
	if _, err := c.RecordStart(ctx, sid, p.RecordStartRequest{FPS: 30}); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		act(p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "btn_inc1"}})
		time.Sleep(400 * time.Millisecond)
	}
	rec, err := c.RecordStop(ctx, sid, p.RecordStopRequest{MP4Path: filepath.Join(root, "demo.mp4"), StripPath: filepath.Join(root, "strip.png")})
	if err != nil {
		t.Fatal(err)
	}
	if fps := float64(rec.Frames) * 1000 / float64(max(rec.DurationMS, 1)); rec.UniqueFrames < 4 || fps < 25 {
		t.Fatalf("recording %+v: %.1f fps", rec, fps)
	}
	t.Logf("recorded %d frames, %d unique, in %d ms", rec.Frames, rec.UniqueFrames, rec.DurationMS)

	if _, err := c.Reset(ctx, sid, p.ResetRequest{Scope: p.ResetProcess}); err != nil {
		t.Fatal(err)
	}
	if got := sql(); got != "Real guest task" {
		t.Fatalf("a process reset lost data: %q", got)
	}
	if _, err := c.Reset(ctx, sid, p.ResetRequest{Scope: p.ResetAppData}); err != nil {
		t.Fatal(err)
	}
	find("btn_submit")
	if got := sql(); got != "" {
		t.Fatalf("an app-data reset kept %q", got)
	}

	act(p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "btn_inc1"}})
	if _, err := c.SaveSnapshot(ctx, sid, p.SnapshotSaveRequest{Name: "macos-warm"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Down(ctx, sid); err != nil {
		t.Fatal(err)
	}
	// Time passes between save and restore; the barrier sets the clock.
	time.Sleep(5 * time.Second)
	counter := func() string { n := find("tv_counter"); return n.Name + n.Value }
	restore := func() string {
		t.Helper()
		start := time.Now()
		s, err := c.Up(ctx, p.UpRequest{Target: p.TargetMacOS, Snapshot: "macos-warm"})
		if err != nil {
			t.Fatal(err)
		}
		if s.Provider != "apple-vz" || s.Start != p.StartContinued || s.ClockSkewMS < -1000 || s.ClockSkewMS > 1000 {
			t.Fatalf("unexpected restored session %+v", s)
		}
		t.Logf("restore took %s, clock skew %d ms", time.Since(start).Round(time.Second), s.ClockSkewMS)
		return s.Identity.SessionID
	}
	sid = restore()
	defer c.Down(context.WithoutCancel(ctx), sid)
	waitFor(t, func() bool { return strings.Contains(counter(), "1") })
	act(p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: "btn_inc5"}})
	waitFor(t, func() bool { return strings.Contains(counter(), "6") })
	// The restored VM keeps the saved identity, so a second session from
	// the snapshot waits for this one and is refused at once.
	start = time.Now()
	if _, err := c.Up(ctx, p.UpRequest{Target: p.TargetMacOS, Snapshot: "macos-warm"}); err == nil ||
		!strings.Contains(err.Error(), "already running in another session") || time.Since(start) > 10*time.Second {
		t.Fatalf("a second restore of a running snapshot: %v after %s", err, time.Since(start))
	}
	if _, err := c.Down(ctx, sid); err != nil {
		t.Fatal(err)
	}
	// The snapshot restores again, unchanged by the first session.
	sid = restore()
	defer c.Down(context.WithoutCancel(ctx), sid)
	if got := counter(); !strings.Contains(got, "1") || strings.Contains(got, "6") {
		t.Fatalf("the second restore kept the first session's state: %q", got)
	}
	if s, err := c.Reset(ctx, sid, p.ResetRequest{Scope: p.ResetDevice}); err != nil || s.Start != p.StartContinued {
		t.Fatal(s.Start, err)
	}
	find("btn_submit")
	if _, err := c.Up(ctx, p.UpRequest{Target: p.TargetMacOS, Snapshot: "macos-warm", Cold: true}); err == nil || !strings.Contains(err.Error(), "--cold") {
		t.Fatal("booted a saved VM", err)
	}
	if _, err := c.Down(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteSnapshot(ctx, "macos-warm"); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(300 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in 15 s")
		}
	}
}
