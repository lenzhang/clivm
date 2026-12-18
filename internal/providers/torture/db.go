package torture

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const sqlite = "/usr/bin/sqlite3"

// Keep a connection alive between writes so SQLite's last-close checkpoint
// cannot silently turn the WAL test into a main-file-only test.
type database struct {
	path   string
	keeper *exec.Cmd
	input  io.WriteCloser
}

func (d *database) start(ctx context.Context, path string) error {
	d.path = path
	if err := d.write(ctx, "PRAGMA journal_mode=WAL; CREATE TABLE IF NOT EXISTS orders(id INTEGER PRIMARY KEY, action_id TEXT, status TEXT NOT NULL DEFAULT 'submitted')"); err != nil {
		return err
	}
	d.keeper = exec.Command(sqlite, "-init", os.DevNull, "-batch", "-bail", path)
	out, err := d.keeper.StdoutPipe()
	if err != nil {
		return err
	}
	d.input, err = d.keeper.StdinPipe()
	if err != nil {
		return err
	}
	if err = d.keeper.Start(); err != nil {
		return err
	}
	if _, err = io.WriteString(d.input, "SELECT count(*) FROM orders;\n"); err == nil {
		_, err = bufio.NewReader(out).ReadString('\n')
	}
	if err != nil {
		d.close()
	}
	return err
}

func (d *database) close() error { return errors.Join(d.input.Close(), d.keeper.Wait()) }

func (d *database) write(ctx context.Context, sql string) error {
	out, err := exec.CommandContext(ctx, sqlite, "-init", os.DevNull, "-batch", "-bail", d.path, sql).CombinedOutput()
	if err != nil {
		return fmt.Errorf("sqlite write: %w: %s", err, out)
	}
	return nil
}

func (a *Instance) QueryLiveSQL(ctx context.Context, db, sql string) ([]map[string]any, error) {
	return a.query(ctx, db, sql, false)
}

func (a *Instance) QuerySQLiteReadOnly(ctx context.Context, root, db, sql string) ([]map[string]any, error) {
	if root != "" && root != "@sandbox" {
		return nil, errors.New("unknown state root")
	}
	return a.query(ctx, db, sql, true)
}

func (a *Instance) query(ctx context.Context, db, sql string, backup bool) ([]map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready() {
		return nil, errOffline
	}
	switch db {
	case "", "app", "app.db", "orders", "orders.db":
	default:
		return nil, errors.New("unknown database")
	}
	sql = strings.TrimSuffix(strings.TrimSpace(sql), ";")
	if !strings.HasPrefix(strings.ToLower(sql), "select ") || strings.Contains(sql, ";") {
		return nil, errors.New("expected a single SELECT")
	}
	path := a.db.path
	if backup {
		cmd := exec.CommandContext(ctx, sqlite, "-init", os.DevNull, "-readonly", "app.db", ".backup snapshot.db")
		cmd.Dir = a.dir
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		path = filepath.Join(a.dir, "snapshot.db")
		defer os.Remove(path)
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		path = (&url.URL{Scheme: "file", Path: abs, RawQuery: "immutable=1"}).String()
	}
	data, err := exec.CommandContext(ctx, sqlite, "-init", os.DevNull, "-safe", "-readonly", "-json", path, sql).Output()
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	if len(bytes.TrimSpace(data)) > 0 {
		err = json.Unmarshal(data, &rows)
	}
	return rows, err
}
