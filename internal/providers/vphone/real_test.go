package vphone

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"clivm/internal/adapters/apple"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
)

const (
	lab   = "com.clivm.verifylab"
	labDB = "Documents/verifylab.sqlite"
)

// real returns a provider of the template in CLIVM_TEST_VPHONE_DIR, which
// clivm setup --target ios --vphone has made:
//
//	apps/verify-lab/ios/build.sh --device --out-dir /path
//	CLIVM_TEST_VPHONE=/path/vphone-cli CLIVM_TEST_VPHONE_DIR=~/.clivm/vphone \
//	    CLIVM_TEST_VPHONE_IPA=/path/CLIVMVerifyLab.ipa go test -count=1 -v -run TestReal ./internal/providers/vphone
//
// CLIVM_TEST_VPHONE_COUNT starts that many phones at once.
func real(t *testing.T, cfg Config) (*Provider, string) {
	t.Helper()
	cfg.Binary, cfg.Dir = os.Getenv("CLIVM_TEST_VPHONE"), os.Getenv("CLIVM_TEST_VPHONE_DIR")
	ipa := os.Getenv("CLIVM_TEST_VPHONE_IPA")
	if cfg.Binary == "" || cfg.Dir == "" || ipa == "" {
		t.Skip("set CLIVM_TEST_VPHONE, CLIVM_TEST_VPHONE_DIR and CLIVM_TEST_VPHONE_IPA")
	}
	r := New(cfg)
	if ids := r.Templates(); len(ids) > 0 {
		r.Template = ids[0]
	}
	if err := r.Available(); err != nil {
		t.Skip(err)
	}
	return r, ipa
}

func took(t *testing.T, what string, f func() error) {
	t.Helper()
	start := time.Now()
	if err := f(); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	t.Logf("%s in %d ms", what, time.Since(start).Milliseconds())
}

func up(t *testing.T, r *Provider, id, snapshot string) *apple.Phone {
	t.Helper()
	ctx := t.Context()
	took(t, id+": copy", func() error {
		_, err := r.Create(ctx, providers.InstanceSpec{InstanceID: id, CheckpointPath: snapshot, Recipe: p.EnvironmentRecipe{AppID: lab}})
		return err
	})
	t.Cleanup(func() {
		if err := r.Destroy(context.Background(), id); err != nil {
			t.Error(err)
		}
	})
	took(t, id+": boot", func() error { return r.Start(ctx, id) })
	took(t, id+": ready", func() error {
		b, err := r.VerifyRestoreBarrier(ctx, id)
		if b.ClockSkewMS > 2000 || b.ClockSkewMS < -2000 {
			t.Errorf("%s: clock is %d ms off", id, b.ClockSkewMS)
		}
		return err
	})
	a, err := r.Adapter(id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func tap(t *testing.T, a *apple.Phone, testID string) {
	t.Helper()
	rep, err := a.PerformAction(t.Context(), 1, p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{TestID: testID}})
	if err != nil || rep.Status != p.ExecApplied {
		t.Fatal(testID, rep, err)
	}
}

// text waits until the element shows want.
func text(t *testing.T, a *apple.Phone, testID, want string) {
	t.Helper()
	var got []p.UINode
	for range 20 {
		ui, err := a.InspectUI(t.Context(), 1, p.UIQuery{})
		if err != nil {
			t.Fatal(err)
		}
		got = ui.Nodes
		for _, n := range got {
			if n.TestID == testID && (strings.Contains(n.Name, want) || strings.Contains(n.Value, want)) {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, n := range got {
		t.Logf("%+v", n)
	}
	t.Fatalf("%s never showed %q", testID, want)
}

// enter writes a task in the test app and finds it in the app's database.
func enter(t *testing.T, a *apple.Phone, task string) {
	t.Helper()
	took(t, "type", func() error {
		rep, err := a.PerformAction(t.Context(), 1, p.ActionRequest{Kind: p.ActionType, Target: p.Selector{TestID: "input_task"}, Text: task})
		if rep.Status != p.ExecApplied {
			t.Error(rep)
		}
		return err
	})
	tap(t, a, "btn_submit")
	text(t, a, "tv_tasks_summary", "Tasks: 1")
	stored(t, a, task)
}

func stored(t *testing.T, a *apple.Phone, task string) {
	t.Helper()
	took(t, "SQL", func() error {
		rows, err := a.QuerySQLiteReadOnly(t.Context(), "@sandbox", labDB, "SELECT title FROM tasks")
		if err == nil && (len(rows) != 1 || rows[0]["title"] != task) {
			t.Error(rows)
		}
		return err
	})
}

func TestRealPhone(t *testing.T) {
	r, ipa := real(t, Config{})
	ctx := t.Context()
	a := up(t, r, "one", "")
	took(t, "deploy", func() error { _, err := a.DeployApp(ctx, ipa, p.DeployClean); return err })
	took(t, "first element", func() error { text(t, a, "btn_inc1", ""); return nil })
	took(t, "picture", func() error {
		f, err := a.CaptureFrame(ctx, 1)
		if err == nil && f.Width < 300 {
			t.Error(f.Width, f.Height)
		}
		return err
	})
	took(t, "tap", func() error { tap(t, a, "btn_inc1"); return nil })
	enter(t, a, "买牛奶 é🙂")
	dir := t.TempDir()
	took(t, "snapshot", func() error {
		art, err := r.SaveSnapshot(ctx, "one", dir, providers.SnapshotSaveOptions{})
		if err == nil && art.Metadata["memory"] != "saved" {
			r.ReleaseSnapshot(art.Metadata[SnapshotKey])
			err = errors.New("the memory was not saved")
		}
		return err
	})
	if !a.AppRunning(ctx) {
		t.Error("the app does not run after the snapshot")
	}
	took(t, "clear data", func() error { return r.Reset(ctx, "one", p.ResetAppData) })
	text(t, a, "tv_tasks_summary", "Tasks: 0")
	b := up(t, r, "two", dir)
	took(t, "launch", func() error { _, err := b.LaunchApp(ctx, lab); return err })
	stored(t, b, "买牛奶 é🙂")
	if err := r.Pause(ctx, "two"); err != nil {
		t.Error(err)
	}
	if err := r.Resume(ctx, "two"); err != nil {
		t.Error(err)
	}
	text(t, b, "tv_tasks_summary", "Tasks: 1")
}

// TestRealPhonesAtOnce starts equal phones together and gives each its own
// work.
func TestRealPhonesAtOnce(t *testing.T) {
	count, _ := strconv.Atoi(os.Getenv("CLIVM_TEST_VPHONE_COUNT"))
	if count == 0 {
		t.Skip("set CLIVM_TEST_VPHONE_COUNT")
	}
	r, ipa := real(t, Config{Max: count})
	start := time.Now()
	for n := range count {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			a := up(t, r, t.Name(), "")
			took(t, "deploy", func() error { _, err := a.DeployApp(ctx, ipa, p.DeployUpgrade); return err })
			enter(t, a, fmt.Sprint("phone ", n))
			t.Logf("worked after %.1f s", time.Since(start).Seconds())
		})
	}
}
