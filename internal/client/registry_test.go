package client

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	p "clivm/internal/protocol"
)

func registryEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CLIVM_DAEMON_REGISTRY_DIR", filepath.Join(dir, "registry"))
	t.Setenv(p.EnvSocketPath, filepath.Join(dir, "s"))
	t.Setenv("CLIVM_SNAPSHOT_DIR", filepath.Join(dir, "snapshots"))
	t.Setenv("CLIVM_NO_AUTOSTART", "")
	t.Setenv("CLIVM_AUTOSTART", "1")
	t.Setenv("PATH", dir)
	return dir
}

func serveSocket(t *testing.T, socket string) net.Listener {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(socket), 0700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+p.RouteHealth, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"status":"ok"}`) })
	mux.HandleFunc("GET "+p.RouteSessions, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[{"phase":"LEASED"}]`) })
	server := &http.Server{Handler: mux}
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })
	return ln
}

func TestRegistry(t *testing.T) {
	root := registryEnv(t)
	t.Chdir(root)
	socket := os.Getenv(p.EnvSocketPath)
	ln := serveSocket(t, socket)
	record := DaemonRecord{PID: os.Getpid(), Socket: "./s", WorkspaceDir: root, StartedAt: time.Now().UTC()}
	if err := RegisterDaemon(record); err != nil {
		t.Fatal(err)
	}
	record.Socket = socket
	sum := sha256.Sum256([]byte(socket))
	name := filepath.Join(DaemonRegistryDir(), fmt.Sprintf("%x.json", sum[:8]))
	st, err := os.Stat(name)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, err)
	}
	data, err := os.ReadFile(name)
	var saved DaemonRecord
	if err != nil || json.Unmarshal(data, &saved) != nil || saved != record {
		t.Fatal(saved, err)
	}
	got, err := DiscoverDaemons(t.Context())
	if err != nil || len(got) != 1 || got[0] != record {
		t.Fatal(got, err)
	}
	if err := UnregisterDaemon("s"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := RegisterDaemon(record); err != nil {
		t.Fatal(err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := DiscoverDaemons(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); err != nil {
		t.Fatal("canceled discovery deleted registry record", err)
	}
	got, err = DiscoverDaemons(t.Context())
	if err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatal("stale entry", err)
	}
	if _, err := NewForSocket(socket).Sessions(t.Context()); !missingSocket(err) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "clivmd.log")); !os.IsNotExist(err) {
		t.Fatal("unexpected autostart", err)
	}
}

func TestLocalSockets(t *testing.T) {
	root := registryEnv(t)
	t.Setenv("CLIVM_DAEMON_REGISTRY_DIR", "")
	if DaemonRegistryDir() != filepath.Join(root, ".clivm", "daemons") {
		t.Fatal(DaemonRegistryDir())
	}
	serveSocket(t, filepath.Join(root, ".clivm", "clivmd.sock"))
	serveSocket(t, os.Getenv(p.EnvSocketPath))
	got, err := AllSessions(t.Context())
	if err != nil || len(got) != 2 || got[0].Socket == got[1].Socket || got[1].Session.Phase != p.PhaseLeased {
		t.Fatal(got, err)
	}
}
