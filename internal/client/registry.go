package client

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	p "clivm/internal/protocol"
)

type DaemonRecord struct {
	PID          int       `json:"pid"`
	Socket       string    `json:"socket"`
	WorkspaceDir string    `json:"workspace_dir,omitempty"`
	StartedAt    time.Time `json:"started_at"`
}

type WorkspaceSession struct {
	Socket          string        `json:"socket"`
	DaemonWorkspace string        `json:"daemon_workspace"`
	Session         p.SessionInfo `json:"session"`
}

func DaemonRegistryDir() string {
	if dir := os.Getenv("CLIVM_DAEMON_REGISTRY_DIR"); dir != "" {
		return dir
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".clivm", "daemons")
	}
	return ""
}

func recordName(socket string) string {
	hash := sha256.Sum256([]byte(socket))
	return fmt.Sprintf("%x.json", hash[:8])
}

func RegisterDaemon(r DaemonRecord) error {
	dir := DaemonRegistryDir()
	if dir == "" || r.Socket == "" {
		return errors.New("missing daemon registry directory or socket")
	}
	socket, err := filepath.Abs(r.Socket)
	if err != nil {
		return err
	}
	r.Socket = socket
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".daemon-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(json.NewEncoder(f).Encode(r), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, recordName(socket)))
}

func UnregisterDaemon(socket string) error {
	dir := DaemonRegistryDir()
	if dir == "" || socket == "" {
		return errors.New("missing daemon registry directory or socket")
	}
	abs, err := filepath.Abs(socket)
	if err != nil {
		return err
	}
	err = os.Remove(filepath.Join(dir, recordName(abs)))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// DiscoverDaemons only probes existing local sockets. Include sockets from
// older daemons that don't yet publish registry entries.
func DiscoverDaemons(ctx context.Context) ([]DaemonRecord, error) {
	candidates := make(map[string]DaemonRecord)
	current, fallback := localSockets()
	for _, path := range []string{current, fallback} {
		if path == "" {
			continue
		}
		if socket, err := filepath.Abs(path); err == nil {
			candidates[socket] = DaemonRecord{Socket: socket}
		}
	}
	registered := make(map[string]os.FileInfo)
	dir := DaemonRegistryDir()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, entry := range entries {
		if len(entry.Name()) != 16+len(".json") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		var rec DaemonRecord
		if err != nil || json.Unmarshal(data, &rec) != nil || !filepath.IsAbs(rec.Socket) || recordName(rec.Socket) != entry.Name() {
			continue
		}
		candidates[rec.Socket] = rec
		registered[rec.Socket] = info
	}
	var live []DaemonRecord
	for _, socket := range slices.Sorted(maps.Keys(candidates)) {
		probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		_, err := NewForSocket(socket).Health(probe)
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			live = append(live, candidates[socket])
		} else if original := registered[socket]; original != nil && missingSocket(err) {
			// Keep a slow or busy daemon registered. Only prune a confirmed
			// missing/refused socket, and never remove a replacement record.
			path := filepath.Join(dir, recordName(socket))
			if current, err := os.Lstat(path); err == nil && os.SameFile(original, current) {
				_ = os.Remove(path)
			}
		}
	}
	return live, nil
}

func AllSessions(ctx context.Context) ([]WorkspaceSession, error) {
	daemons, err := DiscoverDaemons(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]WorkspaceSession, 0)
	for _, d := range daemons {
		query, cancel := context.WithTimeout(ctx, 3*time.Second)
		sessions, err := NewForSocket(d.Socket).Sessions(query)
		cancel()
		if missingSocket(err) {
			continue // The daemon stopped between the probe and this request.
		}
		if err != nil {
			return nil, fmt.Errorf("list sessions on %s: %w", d.Socket, err)
		}
		for _, s := range sessions {
			out = append(out, WorkspaceSession{Socket: d.Socket, DaemonWorkspace: d.WorkspaceDir, Session: s})
		}
	}
	return out, nil
}
