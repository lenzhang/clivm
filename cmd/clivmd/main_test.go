package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"clivm/internal/daemon"
	"clivm/internal/protocol"
)

func TestListeners(t *testing.T) {
	dir, err := os.MkdirTemp(".", "socket-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "test.sock")
	unix, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, daemon.Registry{}, []net.Listener{unix, tcp}) }()
	for _, l := range []net.Listener{unix, tcp} {
		tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, l.Addr().Network(), l.Addr().String())
		}}
		client := http.Client{Timeout: 2 * time.Second, Transport: tr}
		resp, err := client.Get("http://localhost" + protocol.RouteHealth)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]string
		err = json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		tr.CloseIdleConnections()
		if err != nil || result["status"] != "ok" {
			t.Fatal(result, err)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("socket still present: %v", err)
	}
	if err := run(t.Context(), path, "0.0.0.0:7331", daemon.Registry{}); err == nil {
		t.Fatal("exposed control API")
	}
}

func TestControlSocketPreservesExistingPaths(t *testing.T) {
	t.Chdir(t.TempDir())
	const path = "control.sock"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, path, "", daemon.Registry{}); err == nil {
		t.Fatal("removed a regular file")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := run(ctx, path, "", daemon.Registry{}); err == nil {
		t.Fatal("replaced a live listener")
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
	if err := run(ctx, path, "", daemon.Registry{}); err != nil {
		t.Fatalf("stale socket: %v", err)
	}
}
