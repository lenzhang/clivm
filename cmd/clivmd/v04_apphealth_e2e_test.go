package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/client"
	"clivm/internal/daemon"
	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/providers/torture"
)

func isolateDaemon(t *testing.T, root string) {
	t.Helper()
	t.Setenv("CLIVM_DAEMON_REGISTRY_DIR", filepath.Join(root, "registry"))
	t.Setenv("CLIVM_SNAPSHOT_DIR", filepath.Join(root, "snapshots"))
	t.Setenv(p.EnvSocketPath, filepath.Join(root, "s"))
	t.Setenv(p.EnvSessionID, "")
}

func buildCommand(t *testing.T, dir, name string) string {
	t.Helper()
	bin := filepath.Join(dir, name)
	if out, err := exec.Command("go", "build", "-o", bin, "clivm/cmd/"+name).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	return bin
}

func workspaceCLI(t *testing.T, bin, dir, socket string, code int, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), bin, args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), p.EnvSocketPath+"="+socket)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code || stderr.Len() != 0 {
		t.Fatalf("%v expected exit %d, got %v: %s %s", args, code, err, &stdout, &stderr)
	}
	return stdout.String()
}

type crashDevice struct{ adapters.DeviceAdapter }

func (crashDevice) LaunchApp(context.Context, string) (int, error) { return 42001, nil }
func (crashDevice) DeployApp(context.Context, string, p.DeployMode) (adapters.DeployReport, error) {
	return adapters.DeployReport{AppID: "example.app", PID: 42001}, nil
}
func (crashDevice) ProcessGroup(context.Context, string) (*p.ProcessGroupStatus, error) {
	return &p.ProcessGroupStatus{AppID: "example.app", Members: []p.ProcessMember{{Role: "main", PID: 42001, ExitClass: p.ExitCrash}}}, nil
}
func (crashDevice) DrainOSEvents(_ context.Context, epoch, since uint64) ([]p.ObservedEvent, uint64, error) {
	return []p.ObservedEvent{{Epoch: epoch, Category: "crash", Summary: "keychain write failed"}}, since + 1, nil
}

func TestLaunchCLI(t *testing.T) {
	root := t.TempDir()
	bin := buildCommand(t, root, "clivm")
	isolateDaemon(t, root)
	t.Setenv("TMPDIR", root)
	socket := os.Getenv(p.EnvSocketPath)
	rt := torture.NewProvider()
	var reg daemon.Registry
	reg.Register(func() providers.RuntimeProvider { return rt }, func(_ context.Context, h *providers.InstanceHandle) (adapters.DeviceAdapter, error) {
		dev, err := rt.Instance(h.InstanceID)
		return crashDevice{dev}, err
	}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, socket, "", reg) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	waitForDaemon(t, socket)
	cli := func(code int, args ...string) string {
		t.Helper()
		return workspaceCLI(t, bin, root, socket, code, args...)
	}
	out := cli(2, "up", "--target", "ios", "--provider", "torture", "--app-id", "example.app", "--wait-stable", "200ms")
	b, err := os.ReadFile(filepath.Join(root, ".clivm", "current_session"))
	if err != nil || len(bytes.TrimSpace(b)) == 0 {
		t.Fatal(err)
	}
	for _, part := range []string{strings.TrimSpace(string(b)), "LEASED", "APP_STATUS=crashed_on_launch", "STAGE=stability", "CRASH=keychain write failed", "SCREENSHOT="} {
		if !strings.Contains(out, part) {
			t.Fatalf("missing %q in %s", part, out)
		}
	}
	var sessions []p.SessionInfo
	decodeCLI(t, cli(0, "ps", "--json"), &sessions)
	if len(sessions) != 1 || sessions[0].AppCheck == nil || sessions[0].AppCheck.Alive || !strings.Contains(out, sessions[0].AppCheck.LastScreenshotPath) {
		t.Fatal(sessions)
	}
	var r p.DeployResponse
	decodeCLI(t, cli(2, "deploy", "another.app", "--artifact-source", "signed", "--wait-stable", "200ms", "--json"), &r)
	if r.Session.Phase != p.PhaseLeased || r.AppStatus != p.AppStatusCrashedOnLaunch || r.ArtifactSource != "signed" || r.AppCheck == nil || r.AppCheck.Stage != "stability" || r.AppCheck.Alive || !strings.Contains(r.AppCheck.CrashSummary, "keychain write failed") {
		t.Fatal(r)
	}
	if out := cli(0, "proc", "--json"); !strings.Contains(out, "42001") {
		t.Fatal(out)
	}
	cli(0, "screenshot", "screen.png")
	for _, file := range []string{sessions[0].AppCheck.LastScreenshotPath, r.AppCheck.LastScreenshotPath, filepath.Join(root, "screen.png")} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := png.Decode(bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	cli(0, "down")
}

func waitForDaemon(t *testing.T, socket string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		if _, err := client.NewForSocket(socket).Health(ctx); err == nil {
			return
		} else if ctx.Err() != nil {
			t.Fatalf("waiting for %s: %v", socket, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWorkspacePS(t *testing.T) {
	root := t.TempDir()
	bin := buildCommand(t, root, "clivm")
	server := buildCommand(t, root, "clivmd")
	isolateDaemon(t, root)
	t.Setenv("HOME", root)
	t.Setenv("CLIVM_EPHEMERAL_DIR", filepath.Join(root, "instances"))
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(root, "host.json"))
	t.Setenv("CLIVM_NO_AUTOSTART", "1")
	t.Setenv("TMPDIR", root)

	type workspace struct {
		dir, socket string
		session     p.SessionInfo
		stop        func()
	}
	start := func(target string) workspace {
		t.Helper()
		dir := filepath.Join(root, target)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		socket := filepath.Join(dir, "s")
		cmd := exec.Command(server, "--socket", socket, "--share-listen=")
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), p.EnvSocketPath+"="+socket)
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stop := sync.OnceFunc(func() {
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Error(err)
			}
			timer := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
			defer timer.Stop()
			if err := cmd.Wait(); err != nil {
				t.Error(err)
			}
		})
		t.Cleanup(stop)
		waitForDaemon(t, socket)
		content := []byte(target + " build")
		if err := os.WriteFile(filepath.Join(dir, "demo.apk"), content, 0600); err != nil {
			t.Fatal(err)
		}
		var s p.SessionInfo
		out := workspaceCLI(t, bin, dir, socket, 0, "up", "--target", target, "--provider", "torture",
			"--app-id", "example.app", "--artifact", "demo.apk", "--artifact-source", target+"-build",
			"--wait-stable", "0", "--wait-foreground", "main", "--wait-visible", "Submit", "--json")
		decodeCLI(t, out, &s)
		if s.ArtifactSHA256 != fmt.Sprintf("%x", sha256.Sum256(content)) || s.WorkspaceDir != dir ||
			s.Target != p.TargetOS(target) || s.AppStatus != p.AppStatusRunning || s.AppCheck == nil ||
			s.AppCheck.VisibleText != "Submit" || s.AppCheck.ForegroundApp != "main" || s.ExpiresAt.IsZero() {
			t.Fatalf("unexpected session %+v", s)
		}
		return workspace{dir, socket, s, stop}
	}
	a, b := start("ios"), start("android")
	ps := func(args ...string) string {
		t.Helper()
		return workspaceCLI(t, bin, a.dir, a.socket, 0, append([]string{"ps"}, args...)...)
	}
	if out := ps(); !strings.Contains(out, a.session.Identity.SessionID) || strings.Contains(out, b.session.Identity.SessionID) || !strings.Contains(out, "APP_CHECK STAGE=ready") {
		t.Fatal(out)
	}
	table := ps("--all")
	var rows []client.WorkspaceSession
	decodeCLI(t, ps("--all", "--json"), &rows)
	if len(rows) != 2 {
		t.Fatal(rows)
	}
	for _, w := range []workspace{a, b} {
		s := w.session
		i := slices.IndexFunc(rows, func(r client.WorkspaceSession) bool { return r.Socket == w.socket })
		if i < 0 || rows[i].DaemonWorkspace != w.dir || !reflect.DeepEqual(rows[i].Session, s) {
			t.Fatalf("missing workspace %s: %+v", w.dir, rows)
		}
		for _, part := range []string{s.Identity.SessionID, string(s.Target), s.Provider, string(s.Phase), "running", "example.app", s.ArtifactSHA256[:12], s.ArtifactSource, w.dir, s.ExpiresAt.Format(time.RFC3339)} {
			if !strings.Contains(table, part) {
				t.Fatalf("missing %q in %s", part, table)
			}
		}
	}
	countRecords := func(want int) {
		t.Helper()
		entries, err := os.ReadDir(client.DaemonRegistryDir())
		if err != nil || len(entries) != want {
			t.Fatalf("want %d entries, got %v %v", want, entries, err)
		}
	}
	b.stop()
	countRecords(1)
	// Simulate a stale entry left by an unclean shutdown.
	if err := client.RegisterDaemon(client.DaemonRecord{Socket: b.socket, WorkspaceDir: b.dir}); err != nil {
		t.Fatal(err)
	}
	countRecords(2)
	decodeCLI(t, ps("-all", "--json"), &rows)
	if len(rows) != 1 || rows[0].Socket != a.socket {
		t.Fatal(rows)
	}
	countRecords(1)
	a.stop()
	countRecords(0)
	if out := strings.TrimSpace(ps("--all", "--json")); out != "[]" {
		t.Fatal(out)
	}
}
