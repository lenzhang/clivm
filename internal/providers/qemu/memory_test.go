package qemu

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/providers"
)

// TestFakeQEMU is the process that memoryProvider starts as QEMU. It saves
// "memory" as the guest's state and loads nothing else.
func TestFakeQEMU(t *testing.T) {
	if os.Getenv("CLIVM_FAKE_QEMU") != "1" {
		return
	}
	var socket string
	incoming := false
	for n, arg := range os.Args {
		switch arg {
		case "-qmp":
			socket = strings.Split(strings.TrimPrefix(os.Args[n+1], "unix:"), ",")[0]
		case "-incoming":
			incoming = true
		}
	}
	log, err := os.Create("monitor")
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(time.Minute, func() { os.Exit(1) })
	running, status := !incoming, "none"
	for {
		c, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		enc, dec := json.NewEncoder(c), json.NewDecoder(c)
		enc.Encode(map[string]any{"QMP": map[string]any{"version": map[string]any{}, "capabilities": []string{}}})
		for {
			var r request
			if dec.Decode(&r) != nil {
				break
			}
			if !slices.Contains([]string{"qmp_capabilities", "query-status", "query-migrate"}, r.Execute) {
				log.WriteString(r.Execute + "\n")
			}
			var ret any = map[string]any{}
			file := func() string {
				uri, _ := r.Arguments["uri"].(string)
				return strings.TrimPrefix(uri, "file:")
			}
			switch r.Execute {
			case "query-status":
				ret = Status{Status: map[bool]string{true: "running", false: "paused"}[running], Running: running}
			case "query-migrate":
				ret = map[string]any{"status": status, "error-desc": "bad state"}
			case "stop", "cont":
				running = r.Execute == "cont"
			case "migrate":
				status = "failed"
				if !running && os.WriteFile(file(), []byte("memory"), 0600) == nil {
					status = "completed"
				}
			case "migrate-incoming":
				status = "failed"
				if b, err := os.ReadFile(file()); err == nil && string(b) == "memory" {
					status = "completed"
				}
				// Whatever ran before the failure wrote to the disk.
				os.WriteFile(disk, []byte("dirty"), 0600)
			}
			enc.Encode(map[string]any{"id": r.ID, "return": ret})
			if r.Execute == "quit" {
				os.Exit(0)
			}
		}
		c.Close()
	}
}

func memoryProvider(t *testing.T, probe GuestProbe) (*WindowsHVFProvider, providers.InstanceSpec) {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{
		"qemu": `#!/bin/sh
[ "$1" = --version ] && { echo "QEMU emulator version 11.1.4"; exit; }
[ "$1 $2" = "-display help" ] && { echo none; exit; }
export CLIVM_FAKE_QEMU=1
exec "` + bin + `" -test.run='^TestFakeQEMU$' -- "$@"
`,
		"qemu-img": "#!/bin/sh\n[ \"$1\" = create ] && cp \"$7\" \"$8\"\n",
		"kernel":   "kernel", disk: "base",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	p := NewWindowsHVFProvider(Config{QEMU: filepath.Join(dir, "qemu"), QEMUImg: filepath.Join(dir, "qemu-img"), KernelPath: filepath.Join(dir, "kernel"), DisableTPM: true, MemoryMiB: 1, Probe: probe})
	return p, providers.InstanceSpec{TemplateDir: dir, WorkDir: filepath.Join(dir, "work"), Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetWindows}}
}

// startMemory starts a guest from checkpoint, or the template if it is "".
func startMemory(t *testing.T, p *WindowsHVFProvider, s providers.InstanceSpec, id, checkpoint string) *instance {
	t.Helper()
	s.InstanceID, s.CheckpointPath = id, checkpoint
	if _, err := p.Create(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Destroy(context.Background(), id) })
	if err := p.Start(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	return p.instances[id]
}

func readFile(t *testing.T, path ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(path...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMemorySnapshot(t *testing.T) {
	p, s := memoryProvider(t, nil)
	i := startMemory(t, p, s, "one", "")
	if i.continued {
		t.Fatal("continued a cold start")
	}
	small := t.TempDir()
	a, err := p.SaveSnapshot(t.Context(), "one", small, providers.SnapshotSaveOptions{DiskOnly: true})
	if err != nil || a.Metadata["memory"] != "" {
		t.Fatal(a, err)
	}
	if _, err := os.Stat(filepath.Join(small, MemoryDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	snap := t.TempDir()
	a, err = p.SaveSnapshot(t.Context(), "one", snap, providers.SnapshotSaveOptions{})
	if err != nil || a.Metadata["memory"] != "saved" || readFile(t, snap, MemoryDir, memoryState) != "memory" {
		t.Fatal(a, err)
	}
	if got := readFile(t, i.dir, "monitor"); got != "stop\ncont\nstop\nmigrate-set-capabilities\nmigrate-set-parameters\nmigrate\ncont\n" {
		t.Fatal(got)
	}

	// Another instance has its own directory, socket and ports.
	i = startMemory(t, p, s, "two", snap)
	if got := readFile(t, i.dir, "monitor"); !i.continued || got != "migrate-set-capabilities\nmigrate-set-parameters\nmigrate-incoming\ncont\n" {
		t.Fatal(i.continued, got)
	}
	if i = startMemory(t, p, s, "three", small); i.continued {
		t.Fatal("continued without a saved memory")
	}
	s.Cold = true
	if i = startMemory(t, p, s, "cold", snap); i.continued || readFile(t, i.dir, disk) != "base" {
		t.Fatal("continued a guest that was to boot")
	}
	s.Cold = false
	p.cfg.CPUs++
	if i = startMemory(t, p, s, "four", snap); i.continued {
		t.Fatal("loaded the memory of another machine")
	}
	p.cfg.CPUs--

	// A state that does not load leads to a boot from the snapshot's disk.
	if err := os.WriteFile(filepath.Join(snap, MemoryDir, memoryState), []byte("torn"), 0600); err != nil {
		t.Fatal(err)
	}
	if i = startMemory(t, p, s, "five", snap); i.continued || readFile(t, i.dir, disk) != "base" {
		t.Fatal(i.continued, readFile(t, i.dir, disk))
	}
}

// A guest whose helper cannot set the clock forward, or does not answer,
// boots instead of failing the start.
func TestContinuedGuestBootsAgain(t *testing.T) {
	for _, silent := range []bool{false, true} {
		var i *instance
		p, s := memoryProvider(t, func(context.Context, string) (int64, bool, error) {
			if i.continued && silent {
				return 0, false, errors.New("no answer")
			}
			now := time.Now()
			if i.continued {
				now = now.Add(-time.Hour)
			}
			return now.UnixMilli(), true, nil
		})
		p.continuedWait = 200 * time.Millisecond
		p.cfg.SyncClock = func(context.Context, string) (int64, error) { return 0, errors.New("offset too large") }
		startMemory(t, p, s, "one", "")
		snap := t.TempDir()
		if _, err := p.SaveSnapshot(t.Context(), "one", snap, providers.SnapshotSaveOptions{}); err != nil {
			t.Fatal(err)
		}
		i = startMemory(t, p, s, "two", snap)
		if !i.continued {
			t.Fatal("not continued")
		}
		r, err := p.VerifyRestoreBarrier(t.Context(), "two")
		if err != nil || !r.GraphicsCanaryOK || r.FailureReason != "" || i.continued || readFile(t, i.dir, disk) != "base" {
			t.Fatal(silent, r, err)
		}
	}
}

// Once a session runs, its disk has its own work. A reset that takes long, or
// fails, must not replace it.
func TestContinuedGuestKeepsItsDisk(t *testing.T) {
	var broken bool
	p, s := memoryProvider(t, func(context.Context, string) (int64, bool, error) {
		if broken {
			return 0, false, errors.New("no answer")
		}
		return time.Now().UnixMilli(), true, nil
	})
	startMemory(t, p, s, "one", "")
	snap := t.TempDir()
	if _, err := p.SaveSnapshot(t.Context(), "one", snap, providers.SnapshotSaveOptions{}); err != nil {
		t.Fatal(err)
	}
	i := startMemory(t, p, s, "two", snap)
	if r, err := p.VerifyRestoreBarrier(t.Context(), "two"); err != nil || !r.Continued {
		t.Fatal(r, err)
	}
	if err := os.WriteFile(filepath.Join(i.dir, disk), []byte("work"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.Reset(t.Context(), "two", protocol.ResetDevice); err != nil {
		t.Fatal(err)
	}
	broken, p.barrierWait = true, 200*time.Millisecond
	if r, err := p.VerifyRestoreBarrier(t.Context(), "two"); err == nil || r.Continued || readFile(t, i.dir, disk) != "work" {
		t.Fatal(r, err, readFile(t, i.dir, disk))
	}
	broken, p.barrierWait = false, time.Minute
	if r, err := p.VerifyRestoreBarrier(t.Context(), "two"); err != nil || r.Continued {
		t.Fatal(r, err)
	}
}

// QEMU's user network drops a connection that comes before the guest's
// network is up, so one attempt must not hold up the others.
func TestReach(t *testing.T) {
	p, _ := barrierProvider(t, func(context.Context, string) (int64, bool, error) {
		return time.Now().UnixMilli(), true, nil
	})
	var attempts, open atomic.Int32
	p.cfg.Reach = func(ctx context.Context, address string) error {
		open.Add(1)
		defer open.Add(-1)
		switch attempts.Add(1) {
		case 1:
			return errors.New("refused")
		case 2, 3:
			<-ctx.Done()
			return ctx.Err()
		}
		if address != "127.0.0.1:7788" {
			t.Error(address)
		}
		return nil
	}
	start := time.Now()
	r, err := p.VerifyRestoreBarrier(t.Context(), "id")
	if err != nil || !r.GraphicsCanaryOK || attempts.Load() != 4 || time.Since(start) > reachFor/2 {
		t.Fatal(r, err, attempts.Load(), time.Since(start))
	}
	for deadline := time.Now().Add(5 * time.Second); open.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("attempts left open")
		}
	}

	// The report names what the last attempt met.
	p.cfg.Reach = func(context.Context, string) error { return errors.New("connection reset") }
	p.cfg.Probe = func(ctx context.Context, _ string) (int64, bool, error) { return 0, false, ctx.Err() }
	p.barrierWait = 300 * time.Millisecond
	if _, err = p.VerifyRestoreBarrier(t.Context(), "id"); err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatal(err)
	}
}
