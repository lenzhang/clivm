package apple

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSimulatorState(t *testing.T) {
	dir := t.TempDir()
	path := dir
	s := Simulator{UDID: "7ED94CCC-0000-0000-0000-000000000001", AppID: "app", Run: func(context.Context, string, ...string) ([]byte, error) { return []byte(path + "\n"), nil }}
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip(err)
	}
	if out, err := exec.Command("sqlite3", filepath.Join(dir, "app.db"), "CREATE TABLE tasks(title); INSERT INTO tasks VALUES('milk')").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(dir, "link.db")); err != nil {
		t.Fatal(err)
	}
	rows, err := s.QuerySQLiteReadOnly(t.Context(), "@sandbox", "app.db", "SELECT title FROM tasks;")
	if err != nil || len(rows) != 1 || rows[0]["title"] != "milk" {
		t.Fatal(rows, err)
	}
	for _, tc := range [][3]string{{"@prefs", "app.db", "SELECT 1"}, {"", "app.db", "DELETE FROM tasks"}, {"", "app.db", "SELECT 1; DELETE FROM tasks"},
		{"", "app.db", "WITH q AS (SELECT 1) DELETE FROM tasks"}, {"", "../app.db", "SELECT 1"}, {"", "link.db", "SELECT 1"}, {"", "none.db", "SELECT 1"}} {
		if rows, err := s.QuerySQLiteReadOnly(t.Context(), tc[0], tc[1], tc[2]); err == nil {
			t.Fatal(tc, rows)
		}
	}
	// The app of a clone can still be registered in the simulator it came from.
	path = "/tmp/CoreSimulator/Devices/018C53E9-0000-0000-0000-000000000002/data/Containers/Data/Application/A"
	if roots, err := s.StateRoots(t.Context(), "app"); err == nil || !strings.Contains(err.Error(), "018C53E9") {
		t.Fatal(roots, err)
	}
	path = strings.Replace(path, "018C53E9-0000-0000-0000-000000000002", s.UDID, 1)
	if _, err := s.StateRoots(t.Context(), "app"); err != nil {
		t.Fatal(err)
	}
}
