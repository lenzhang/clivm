package adapters

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuerySQLite(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip(err)
	}
	db := filepath.Join(t.TempDir(), "main.db")
	if out, err := exec.Command(sqlite, db, "CREATE TABLE items(id); INSERT INTO items VALUES (7);").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	rows, err := QuerySQLite(t.Context(), db, "SELECT id FROM items")
	if err != nil || len(rows) != 1 || rows[0]["id"] != 7.0 {
		t.Fatal(rows, err)
	}
	if rows, err = QuerySQLite(t.Context(), db, "SELECT id FROM items WHERE id = 1"); err != nil || rows == nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if _, err = QuerySQLite(t.Context(), db, "SELECT id FROM item"); err == nil || !strings.Contains(err.Error(), "no such table: item") {
		t.Fatal(err)
	}
}
