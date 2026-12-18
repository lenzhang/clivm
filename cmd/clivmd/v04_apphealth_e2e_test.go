package main

import (
	"bytes"
	"context"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	t.Setenv("CLIVM_NO_AUTOSTART", "1")
	waitForDaemon(t, socket)
	cli := func(code int, args ...string) string {
		t.Helper()
		return workspaceCLI(t, bin, root, socket, code, args...)
	}
	out := cli(2, "up", "--target", "ios", "--app-id", "example.app", "--wait-stable", "200ms")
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
		if _, err := client.New().Health(ctx); err == nil {
			return
		} else if ctx.Err() != nil {
			t.Fatalf("waiting for %s: %v", socket, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
