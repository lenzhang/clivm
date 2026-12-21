package darwin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/png"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/storage"
)

// TestMain lets the test binary act as clivm-vz-runner when
// CLIVM_FAKE_RUNNER is set.
func TestMain(m *testing.M) {
	if mode := os.Getenv("CLIVM_FAKE_RUNNER"); mode != "" {
		fakeRunnerMain(mode)
		return
	}
	os.Exit(m.Run())
}

// fakeRunnerMain imitates clivm-vz-runner: it serves the control socket and
// a guest helper on the guest socket, and draws the canary the helper shows
// into its screenshots.
func fakeRunnerMain(mode string) {
	args := os.Args[1:]
	switch args[0] {
	case "machine-id":
		fs := flag.NewFlagSet("machine-id", flag.ExitOnError)
		out := fs.String("out", "", "")
		fs.Parse(args[1:])
		os.WriteFile(*out, []byte(fmt.Sprint(time.Now().UnixNano())), 0600)
		return
	case "run":
	default:
		os.Exit(2)
	}
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	control := fs.String("control-sock", "", "")
	guest := fs.String("guest-sock", "", "")
	fs.String("bundle", "", "")
	fs.String("cpus", "", "")
	fs.String("memory-mib", "", "")
	fs.String("display", "", "")
	fs.String("guest-port", "", "")
	restore := fs.String("restore-state", "", "")
	mac := fs.String("mac", "", "")
	fs.Parse(args[1:])
	if mode == "fail" {
		fmt.Fprintln(os.Stderr, `{"error":"Machine identifier already in use"}`)
		os.Exit(1)
	}
	// Virtualization restores a saved state only into the same
	// configuration, network MAC included.
	if *restore != "" && *mac != "4e:1f:0:2a:b:c" {
		fmt.Fprintln(os.Stderr, `{"error":"The virtual machine failed to restore with error \"invalid argument\"."}`)
		os.Exit(1)
	}
	state := "running"
	if *restore != "" {
		state = "running"
	}
	cl, err := net.Listen("unix", *control)
	if err != nil {
		os.Exit(3)
	}
	gl, err := net.Listen("unix", *guest)
	if err != nil {
		os.Exit(3)
	}
	mux := http.NewServeMux()
	barriers := 0
	mux.HandleFunc("POST /barrier", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			HostUnixMS int64  `json:"host_unix_ms"`
			Canary     string `json:"canary"`
			Clock      string `json:"clock"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.HostUnixMS == 0 || body.Canary != "guest" || body.Clock != "host" {
			http.Error(w, `{"error":"expected host time, the guest canary and the host's clock"}`, 400)
			return
		}
		protocol := 3
		if mode == "skewed" {
			protocol = 2
		}
		barriers++
		switch {
		case mode == "noax":
			fmt.Fprintf(w, `{"channel_ok":true,"network_reset_ok":true,"graphics_canary_ok":true,"accessibility":false,"failure_reason":"Accessibility permission is missing","protocol":%d}`, protocol)
		case mode == "blank", mode == "login" && barriers < 3:
			// The login progress screen still covers the desktop.
			fmt.Fprintf(w, `{"channel_ok":true,"network_reset_ok":true,"graphics_canary_ok":false,"accessibility":true,"failure_reason":"the graphics canary never appeared in a guest screen capture","protocol":%d}`, protocol)
		default:
			fmt.Fprintf(w, `{"channel_ok":true,"clock_skew_ms":5,"network_reset_ok":true,"graphics_canary_ok":true,"accessibility":true,"protocol":%d}`, protocol)
		}
	})
	mux.HandleFunc("GET /frame", func(w http.ResponseWriter, r *http.Request) {
		img := image.NewRGBA(image.Rect(0, 0, 320, 240))
		var b bytes.Buffer
		png.Encode(&b, img)
		json.NewEncoder(w).Encode(map[string]any{"format": "png", "width": 320, "height": 240, "data": b.Bytes()})
	})
	// skewed: an old helper whose clock stays off. drifted: a current
	// helper whose clock the host steps.
	skew := int64(0)
	switch mode {
	case "skewed":
		skew = 4000
	case "drifted":
		skew = -1300
	}
	mux.HandleFunc("GET /clock", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"unix_ms":%d}`, time.Now().UnixMilli()+skew)
	})
	mux.HandleFunc("POST /clock", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			OffsetMS int64 `json:"offset_ms"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		skew += body.OffsetMS
		fmt.Fprint(w, `{}`)
	})
	go http.Serve(gl, mux)
	fmt.Println(`{"event":"running","mac":"4e:1f:0:2a:b:c"}`)
	for {
		conn, err := cl.Accept()
		if err != nil {
			return
		}
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			conn.Close()
			continue
		}
		var req struct{ Command, Path string }
		json.Unmarshal(line, &req)
		reply := map[string]any{"ok": true}
		switch req.Command {
		case "save-state":
			if mode == "savefail" {
				state = "paused"
				reply["ok"] = false
				reply["error"] = "save failed"
				break
			}
			os.WriteFile(req.Path, []byte("state"), 0600)
			state = "paused"
		case "resume":
			state = "running"
		case "stop":
			reply["state"] = "stopped"
			json.NewEncoder(conn).Encode(reply)
			conn.Close()
			os.Exit(0)
		}
		reply["state"] = state
		json.NewEncoder(conn).Encode(reply)
		conn.Close()
	}
}

func fakeBundle(t *testing.T) string {
	dir := t.TempDir()
	for _, name := range []string{BundleDisk, BundleAux, BundleModel, BundleIdentity} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func fakeProcessRunner(t *testing.T, mode string) *ProcessRunner {
	t.Setenv("CLIVM_FAKE_RUNNER", mode)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &ProcessRunner{Binary: self, CPUs: 2, MemoryMiB: 4096, FreshIdentity: true, StartTimeout: 10 * time.Second}
}

// fakeVZ clones bundles with the storage driver: CloneAPFS runs cp -c,
// which only macOS has.
func fakeVZ(runner *ProcessRunner) *VZProvider {
	vz := NewVZProvider(runner)
	vz.Clone = func(ctx context.Context, src, dst string) error {
		_, err := storage.NewDriver().CloneDir(ctx, src, dst)
		return err
	}
	return vz
}

func TestProcessRunnerBarrier(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		canary  bool
		failure string
	}{
		{"ok", true, ""},
		{"login", true, ""},
		{"blank", false, "graphics canary never appeared"},
		{"noax", true, "Accessibility permission is missing"},
		{"drifted", true, ""},
		{"skewed", true, "ms off the host's"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			runner := fakeProcessRunner(t, tc.mode)
			vz := fakeVZ(runner)
			template := fakeBundle(t)
			vz.Template = template
			vz.DiagnosticsDir = t.TempDir()
			vz.BarrierWait = 4 * time.Second
			ctx := t.Context()
			h, err := vz.Create(ctx, providers.InstanceSpec{InstanceID: "s1", TemplateDir: template, WorkDir: t.TempDir(), Recipe: p.EnvironmentRecipe{AppID: "dev.demo"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := vz.Start(ctx, "s1"); err != nil {
				t.Fatal(err)
			}
			defer vz.Destroy(context.WithoutCancel(ctx), "s1")
			id, _ := os.ReadFile(filepath.Join(h.WorkDir, "bundle", BundleIdentity))
			if string(id) == BundleIdentity {
				t.Fatal("the clone kept the template's machine identifier")
			}
			if runner.MAC("s1") != "4e:1f:0:2a:b:c" {
				t.Fatal(runner.MAC("s1"))
			}
			began := time.Now()
			report, err := vz.VerifyRestoreBarrier(ctx, "s1")
			// Only a covered desktop is worth waiting out.
			if waited := time.Since(began); (tc.mode == "blank") != (waited > 3*time.Second) {
				t.Fatalf("waited %s", waited)
			}
			if tc.failure == "" {
				if err != nil || !report.GraphicsCanaryOK || report.ClockSkewMS < -50 || report.ClockSkewMS > 50 {
					t.Fatal(report, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.failure) || !strings.Contains(err.Error(), "screen: ") {
				t.Fatal(report, err)
			}
			if report.GraphicsCanaryOK != tc.canary {
				t.Fatal(report)
			}
			if data, w, h2, err := vz.CaptureFrame(ctx, "s1"); err != nil || w != 320 || h2 != 240 || len(data) == 0 {
				t.Fatal(w, h2, err)
			}
		})
	}
}

func TestProcessRunnerSnapshot(t *testing.T) {
	runner := fakeProcessRunner(t, "ok")
	vz := fakeVZ(runner)
	template := fakeBundle(t)
	vz.Template = template
	ctx := t.Context()
	if _, err := vz.Create(ctx, providers.InstanceSpec{InstanceID: "s", TemplateDir: template, WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := vz.Start(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	defer vz.Destroy(context.WithoutCancel(ctx), "s")
	dir := t.TempDir()
	if _, err := vz.SaveSnapshot(ctx, "s", dir, providers.SnapshotSaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.vzvmsave")); err != nil {
		t.Fatal(err)
	}
	if !IsVZBundle(filepath.Join(dir, "bundle")) {
		t.Fatal("snapshot has no bundle")
	}
	status, err := runner.Status(ctx, "s")
	if err != nil || status.State != "running" {
		t.Fatal("the VM was not resumed after the snapshot", status, err)
	}
	// The restore runs with the MAC the saved VM had.
	if err := vz.Destroy(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if mac, err := os.ReadFile(filepath.Join(dir, "bundle", BundleMAC)); err != nil || strings.TrimSpace(string(mac)) != "4e:1f:0:2a:b:c" {
		t.Fatalf("snapshot MAC %q %v", mac, err)
	}
	if _, err := vz.Create(ctx, providers.InstanceSpec{InstanceID: "r", TemplateDir: filepath.Join(dir, "bundle"), WorkDir: t.TempDir(),
		CheckpointPath: filepath.Join(dir, "state.vzvmsave")}); err != nil {
		t.Fatal(err)
	}
	if err := vz.Start(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	defer vz.Destroy(context.WithoutCancel(ctx), "r")
	// A second restore of the snapshot, or of a clone of it, needs the same
	// identity and MAC as the first, so it is refused before anything is
	// cloned or started.
	clone := filepath.Join(t.TempDir(), "clone")
	if _, err := storage.NewDriver().CloneDir(ctx, dir, clone); err != nil {
		t.Fatal(err)
	}
	for _, saved := range []string{dir, clone} {
		_, err := vz.Create(ctx, providers.InstanceSpec{InstanceID: "r2", TemplateDir: filepath.Join(saved, "bundle"), WorkDir: t.TempDir(),
			CheckpointPath: filepath.Join(saved, "state.vzvmsave")})
		if !errors.Is(err, ErrVZSnapshotInUse) || !errors.Is(err, providers.ErrBusy) {
			t.Fatal(saved, err)
		}
	}
	// A restore that Virtualization refuses, as when another daemon runs
	// the snapshot, says why.
	if err := os.WriteFile(filepath.Join(dir, "bundle", BundleMAC), []byte("4e:1f:0:2a:b:d\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = runner.StartWithOptions(ctx, "r3", filepath.Join(dir, "bundle"), VZStartOptions{RestoreStatePath: filepath.Join(dir, "state.vzvmsave")})
	if err == nil || !strings.Contains(err.Error(), "invalid argument") || !strings.Contains(err.Error(), "one copy of it at a time") {
		t.Fatal(err)
	}
}

func TestProcessRunnerSnapshotSaveFailureResumes(t *testing.T) {
	runner := fakeProcessRunner(t, "savefail")
	vz := fakeVZ(runner)
	template := fakeBundle(t)
	ctx := t.Context()
	if _, err := vz.Create(ctx, providers.InstanceSpec{InstanceID: "s", TemplateDir: template, WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := vz.Start(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	defer vz.Destroy(context.WithoutCancel(ctx), "s")
	if _, err := vz.SaveSnapshot(ctx, "s", t.TempDir(), providers.SnapshotSaveOptions{}); err == nil || !strings.Contains(err.Error(), "save failed") {
		t.Fatal(err)
	}
	status, err := runner.Status(ctx, "s")
	if err != nil || status.State != "running" {
		t.Fatal("the VM stayed paused after a failed snapshot", status, err)
	}
}

func TestProcessRunnerStartFailure(t *testing.T) {
	runner := fakeProcessRunner(t, "fail")
	_, err := runner.Start(t.Context(), "x", fakeBundle(t))
	if err == nil || !strings.Contains(err.Error(), "Machine identifier already in use") {
		t.Fatal(err)
	}
	if _, err := runner.Start(t.Context(), "x", t.TempDir()); err == nil || !strings.Contains(err.Error(), "not a VZ macOS bundle") {
		t.Fatal(err)
	}
	if err := runner.Stop(t.Context(), "x"); err != nil {
		t.Fatal(err)
	}
}

func TestVZDeviceReset(t *testing.T) {
	runner := fakeProcessRunner(t, "ok")
	vz := fakeVZ(runner)
	template := fakeBundle(t)
	vz.Template = template
	ctx := t.Context()
	h, err := vz.Create(ctx, providers.InstanceSpec{InstanceID: "d", TemplateDir: template, WorkDir: t.TempDir(), Recipe: p.EnvironmentRecipe{AppID: "dev.demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := vz.Start(ctx, "d"); err != nil {
		t.Fatal(err)
	}
	defer vz.Destroy(context.WithoutCancel(ctx), "d")
	disk := filepath.Join(h.WorkDir, "bundle", BundleDisk)
	if err := os.WriteFile(disk, []byte("changed in the session"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := vz.Reset(ctx, "d", p.ResetDevice); err != nil {
			t.Fatal(err)
		}
	}
	if data, _ := os.ReadFile(disk); string(data) != BundleDisk {
		t.Fatalf("the disk was not cloned from the template again: %q", data)
	}
	if _, err := vz.VerifyRestoreBarrier(ctx, "d"); err != nil {
		t.Fatal(err)
	}
	if err := vz.Reset(ctx, "d", p.ResetScenario); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(template, BundleDisk)); string(data) != BundleDisk {
		t.Fatal("the template changed")
	}
}
