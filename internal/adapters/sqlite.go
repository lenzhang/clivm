package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
)

// QuerySQLite runs one query on a database file of the host, given as a path
// or a file: URI. It disables startup scripts and CLI extensions, and the SQL
// never reaches a shell.
func QuerySQLite(ctx context.Context, db, query string) ([]map[string]any, error) {
	out, err := exec.CommandContext(ctx, "sqlite3", "-init", os.DevNull, "-safe", "-readonly", "-json", db, query).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && ctx.Err() == nil {
			if msg := bytes.TrimSpace(exit.Stderr); len(msg) > 0 {
				err = fmt.Errorf("sqlite3: %.300s", msg)
			}
		}
		return nil, err
	}
	rows := []map[string]any{}
	if out = bytes.TrimSpace(out); len(out) > 0 {
		err = json.Unmarshal(out, &rows)
	}
	return rows, err
}
