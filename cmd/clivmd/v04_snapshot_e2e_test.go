package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	p "clivm/internal/protocol"
	"clivm/internal/snapshot"
)

func TestSnapshotForkCLI(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "clivm")
	if out, err := exec.Command("go", "build", "-o", bin, "clivm/cmd/clivm").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(root, "host.json"))
	t.Setenv("CLIVM_EPHEMERAL_DIR", filepath.Join(root, "instances"))
	t.Setenv("CLIVM_SNAPSHOT_DIR", filepath.Join(root, "snapshots"))
	t.Setenv(p.EnvSessionID, "")
	t.Setenv(p.EnvSocketPath, filepath.Join(root, "s"))
	ln, err := net.Listen("unix", os.Getenv(p.EnvSocketPath))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	reg := buildDefaultRegistry(nil)
	go func() { done <- serve(ctx, reg, []net.Listener{ln}) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, bin, append([]string{"--json"}, args...)...)
		cmd.Dir = root
		return cmd
	}
	cli := func(args ...string) string {
		t.Helper()
		out, err := command(args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
		return string(out)
	}
	fails := func(code string, args ...string) {
		t.Helper()
		out, err := command(args...).CombinedOutput()
		var e p.APIError
		if err == nil || json.Unmarshal(out, &e) != nil || e.Code != code {
			t.Fatalf("%v: expected %s got %s", args, code, out)
		}
	}
	session := func(out string, snap string) string {
		t.Helper()
		var s p.SessionInfo
		if err := json.Unmarshal([]byte(out), &s); err != nil || s.Identity.Epoch != 1 || s.Phase != p.PhaseLeased || s.Target != p.TargetHarmonyOS || s.Provider != "torture" || s.AppID != "com.example.app" || s.Snapshot != snap || snap != "" && s.AppBuildID != "v1" {
			t.Fatalf("session %s: %v", out, err)
		}
		return s.Identity.SessionID
	}
	orders := func(id string, n int) {
		t.Helper()
		out := cli("state", "sql", id, "--db", "app.db", "SELECT COUNT(*) AS cnt FROM orders")
		if !strings.Contains(out, fmt.Sprintf(`"cnt":%d`, n)) {
			t.Fatalf("want %d orders, got %s", n, out)
		}
	}
	initial := session(cli("up", "--target", "harmonyos", "--provider", "torture", "--app-id", "com.example.app"), "")
	cli("deploy", "v1")
	cli("ui")
	cli("act", "tap", "@e_submit", "--action-id", "one", "--wait", "ack")
	orders(initial, 1)
	cli("control", "human")
	fails("paused_by_human", "snapshot", "save", "blocked")
	cli("control", "agent")
	cli("snapshot", "save", "snap-v1", "--description", "preinstalled v1")
	fails("snapshot_exists", "snapshot", "save", "snap-v1")
	orders(initial, 1)
	cli("down", initial)
	if out := cli("snapshot", "clone", "snap-v1", "snap-v1-copy"); !strings.Contains(out, `"parent_snapshot":"snap-v1"`) {
		t.Fatal(out)
	}
	if out := cli("snapshot", "inspect", "snap-v1-copy"); !strings.Contains(out, "preinstalled v1") {
		t.Fatal(out)
	}
	if out := cli("snapshot", "list", "--target", "ios"); strings.TrimSpace(out) != "[]" {
		t.Fatal(out)
	}
	fails("snapshot_not_found", "up", "--snapshot", "missing")
	fails("invalid_request", "up", "--snapshot", "snap-v1", "--target", "ios")
	fails("invalid_request", "up", "--snapshot", "snap-v1", "--provider", "android-avd")
	type response struct {
		out []byte
		err error
	}
	results := make(chan response, 2)
	for range 2 {
		go func() {
			out, err := command("up", "--snapshot", "snap-v1").CombinedOutput()
			results <- response{out, err}
		}()
	}
	var ids []string
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err, string(result.out))
		}
		ids = append(ids, session(string(result.out), "snap-v1"))
	}
	a, b := ids[0], ids[1]
	if a == b {
		t.Fatal("duplicate leases")
	}
	orders(a, 1)
	orders(b, 1)
	cli("ui", a)
	cli("act", a, "tap", "@e_submit", "--action-id", "two", "--wait", "ack")
	orders(a, 2)
	orders(b, 1)
	fails("snapshot_in_use", "snapshot", "delete", "snap-v1")
	cli("down", a)
	fails("snapshot_in_use", "snapshot", "delete", "snap-v1")
	cli("down", b)
	if err := snapshot.Verify(filepath.Join(snapshot.ResolveRoot(), "snap-v1")); err != nil {
		t.Fatal(err)
	}
	cli("snapshot", "delete", "snap-v1")
	clone := session(cli("up", "--snapshot", "snap-v1-copy"), "snap-v1-copy")
	orders(clone, 1)
	cli("down", clone)
	cli("snapshot", "export", "snap-v1-copy", "snap.tar.gz")
	cli("snapshot", "import", "snap.tar.gz", "--name", "snap-imported")
	if err := os.WriteFile(filepath.Join(root, "clivm.yaml"), []byte("snapshot: snap-imported\n"), 0600); err != nil {
		t.Fatal(err)
	}
	restored := session(cli("up"), "snap-imported")
	orders(restored, 1)
	cli("down", restored)
}
