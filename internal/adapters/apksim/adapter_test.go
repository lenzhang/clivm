package apksim

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	p "clivm/internal/protocol"
)

type fakeApp struct {
	state State
	tree  string
	sent  []string
}

func (f *fakeApp) Launch(context.Context, string) error { return nil }
func (f *fakeApp) Stop(context.Context) error           { return nil }
func (f *fakeApp) Clear(context.Context) error          { return nil }
func (f *fakeApp) State() State                         { return f.state }
func (f *fakeApp) Dir() string                          { return "" }
func (f *fakeApp) Command(_ context.Context, cmd string) (string, error) {
	if cmd == "nodes tree" {
		return f.tree, nil
	}
	f.sent = append(f.sent, cmd)
	return "ok", nil
}

// The records are those of apksim 0.103.0: a View screen with a Compose part.
var tree = strings.Join([]string{
	"0\tandroid.widget.FrameLayout\t\tv\t0,0,822,1782\t\t\t",
	"1\tandroid.widget.EditText\tcom.example:id/user\tclefv\t32,100,790,200\t\t\tUser <name>",
	"1\tandroid.widget.EditText\tcom.example:id/secret\tclefpv\t32,220,790,320\thunter2\t\tPassword",
	"1\tandroidx.compose.ui.platform.ComposeView\t\tv\t0,400,822,1782\t\t\t",
	"2\tandroid.view.View\t\tcfv\t32,800,790,944\t\t\t",
	"3\tandroid.widget.TextView\t\tv\t168,828,264,876\tItem \"1\" & more\t\t",
	"3\tandroid.widget.CheckBox\t\tckKfv\t598,832,678,912\t\tSave Item 1\t",
	"2\tandroid.widget.TextView\t\t\t0,1800,100,1900\tbelow the screen\t\t",
	"1\tandroid.widget.Button\t\tcdfv\t100,1600,300,1700\tSend\t\t",
	"1\tandroid.widget.Button\t\tcfv\t400,1600,600,1700\tSame\t\t",
	"1\tandroid.widget.Button\t\tcfv\t600,1600,800,1700\tSame\t\t",
}, "\x1e") + "\x1e"

func TestInspectAndAct(t *testing.T) {
	app := &fakeApp{state: State{Launches: 1, Running: true, Package: "com.example"}, tree: tree}
	a := &Adapter{App: app, Package: "com.example"}
	ctx := t.Context()
	ui, err := a.InspectUI(ctx, 3, p.UIQuery{})
	if err != nil {
		t.Fatal(err)
	}
	find := func(name string) p.UINode {
		t.Helper()
		for _, n := range ui.Nodes {
			if n.Name == name {
				return n
			}
		}
		t.Fatalf("no %q in %+v", name, ui.Nodes)
		return p.UINode{}
	}
	if n := find("User <name>"); n.Role != "textbox" || n.TestID != "com.example:id/user" || n.Bounds != (p.Rect{X: 32, Y: 100, W: 758, H: 100}) {
		t.Fatal(n)
	}
	if n := find(`Item "1" & more`); n.Role != "text" || n.WindowID != "com.example" {
		t.Fatal(n)
	}
	if n := find("Save Item 1"); n.Role != "checkbox" || n.Value != "on" {
		t.Fatal(n)
	}
	for _, n := range ui.Nodes {
		if strings.Contains(n.Name+n.Value, "hunter2") || strings.Contains(n.Name, "below") {
			t.Fatal("must not show", n)
		}
	}
	for _, c := range []struct {
		req    p.ActionRequest
		status p.ExecutionStatus
		sent   []string
	}{
		{p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Name: "Save Item 1"}}, p.ExecApplied, []string{"tap 638 872"}},
		{p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Name: "Send"}}, p.ExecBlocked, nil},
		{p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Name: "Same"}}, p.ExecAmbiguousTarget, nil},
		{p.ActionRequest{Kind: p.ActionTap, Target: p.Selector{Name: "None"}}, p.ExecStaleRef, nil},
		{p.ActionRequest{Kind: p.ActionTap, Epoch: 2, From: &p.Rect{X: 1, Y: 1}}, p.ExecStaleRef, nil},
		{p.ActionRequest{Kind: p.ActionType, Target: p.Selector{TestID: "user"}, Text: "a  b é"}, p.ExecApplied, []string{"tap 411 150", "type a  b é"}},
		{p.ActionRequest{Kind: p.ActionKey, Key: "enter"}, p.ExecApplied, []string{"key ENTER"}},
		{p.ActionRequest{Kind: p.ActionKey, Key: "KEYCODE_BACK"}, p.ExecApplied, []string{"back"}},
		{p.ActionRequest{Kind: p.ActionKey, Key: "Backspace"}, p.ExecApplied, []string{"key DEL"}},
		{p.ActionRequest{Kind: p.ActionKey, Key: "A 9 ctrl"}, p.ExecFailed, nil},
		{p.ActionRequest{Kind: p.ActionSwipe, From: &p.Rect{X: 1, Y: 2}, To: &p.Rect{X: 3, Y: 4}}, p.ExecApplied, []string{"swipe 1 2 3 4 350"}},
	} {
		app.sent = nil
		rep, err := a.PerformAction(ctx, 3, c.req)
		if rep.Status != c.status || !slices.Equal(app.sent, c.sent) || (err != nil) != (c.status == p.ExecFailed) {
			t.Errorf("%+v: %+v %q %v", c.req, rep, app.sent, err)
		}
	}
	// A viewer's press and release far apart are one swipe.
	app.sent = nil
	for _, ev := range []p.RemoteInputEvent{{Kind: "pointer_down", X: 10, Y: 500}, {Kind: "pointer_move", X: 10, Y: 300}, {Kind: "pointer_up", X: 10, Y: 100}} {
		if err := a.InjectRemoteInput(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(app.sent, []string{"swipe 10 500 10 100 350"}) {
		t.Fatal(app.sent)
	}
	for _, bad := range []string{"nonsense", "0\ta\tb\tv\t1,2\t\t\t", "2\ta\tb\tv\t1,2,3,4\t\t\t"} {
		if _, err := hierarchy(bad, ""); err == nil {
			t.Error(bad)
		}
	}
}

func TestSQLite(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip(err)
	}
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "databases"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, db := range []string{filepath.Join(dir, "databases", "app.db"), filepath.Join(outside, "other.db")} {
		if out, err := exec.Command("sqlite3", db, "pragma journal_mode=wal; create table orders(id, state); insert into orders values(7, 'paid')").CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
	if err := os.Symlink(filepath.Join(outside, "other.db"), filepath.Join(dir, "databases", "link.db")); err != nil {
		t.Skip(err)
	}
	a := &Adapter{App: &fakeApp{}}
	if _, err := a.QuerySQLiteReadOnly(t.Context(), "@sandbox", "app.db", "select 1"); err == nil {
		t.Fatal("no app has data yet")
	}
	a.App = &fakeApp{state: State{DataDir: dir}}
	for _, db := range []string{"app.db", "databases/app.db"} {
		rows, err := a.QuerySQLiteReadOnly(t.Context(), "@sandbox", db, "SELECT * FROM orders;")
		if err != nil || len(rows) != 1 || rows[0]["state"] != "paid" {
			t.Fatal(rows, err)
		}
	}
	for db, sql := range map[string]string{
		"link.db": "select * from orders", "../" + filepath.Base(outside) + "/other.db": "select * from orders", "none.db": "select 1",
		"app.db": "select 1; drop table orders", "databases/app.db": "delete from orders",
	} {
		if rows, err := a.QuerySQLiteReadOnly(t.Context(), "@sandbox", db, sql); err == nil {
			t.Error(db, sql, rows)
		}
	}
	roots, err := a.StateRoots(t.Context(), "")
	if err != nil || len(roots) != 1 || roots[0].RealPath != dir {
		t.Fatal(roots, err)
	}
}

func TestSendRefusesLines(t *testing.T) {
	for _, cmd := range []string{"type a\nquit", "type a\rb", "type a\x00"} {
		if _, err := Send(t.Context(), 1, "t", cmd); err == nil || errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "dial") {
			t.Errorf("%q: %v", cmd, err)
		}
	}
}
