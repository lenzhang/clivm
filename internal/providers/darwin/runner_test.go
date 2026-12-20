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
	"image/color"
	"image/png"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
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
	fs.Parse(args[1:])
	if mode == "fail" {
		fmt.Fprintln(os.Stderr, `{"error":"Machine identifier already in use"}`)
		os.Exit(1)
	}
	var mu sync.Mutex
	canary := color.RGBA{}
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
	mux.HandleFunc("POST /barrier", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			HostUnixMS int64  `json:"host_unix_ms"`
			Canary     string `json:"canary"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.HostUnixMS == 0 || body.Canary != "host" {
			http.Error(w, `{"error":"expected host time and host canary"}`, 400)
			return
		}
		fmt.Fprint(w, `{"channel_ok":true,"clock_skew_ms":5,"network_reset_ok":true,"graphics_canary_ok":true,"protocol":2}`)
	})
	mux.HandleFunc("GET /clock", func(w http.ResponseWriter, r *http.Request) {
		skew := int64(0)
		if mode == "skewed" {
			skew = 4000
		}
		fmt.Fprintf(w, `{"unix_ms":%d}`, time.Now().UnixMilli()+skew)
	})
	mux.HandleFunc("POST /canary", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Color string }
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		switch {
		case mode == "blank":
		case body.Color == "ff00ff":
			canary = color.RGBA{255, 0, 255, 255}
		case body.Color == "00ffff":
			canary = color.RGBA{0, 255, 255, 255}
		default:
			canary = color.RGBA{}
		}
		mu.Unlock()
		fmt.Fprint(w, `{"x":16,"y":100,"w":64,"h":64,"scale":1}`)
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
		case "screenshot":
			img := image.NewRGBA(image.Rect(0, 0, 320, 240))
			mu.Lock()
			for y := 100; y < 164; y++ {
				for x := 16; x < 80; x++ {
					img.Set(x, y, canary)
				}
			}
			mu.Unlock()
			var b bytes.Buffer
			png.Encode(&b, img)
			os.WriteFile(req.Path, b.Bytes(), 0600)
			reply["width"], reply["height"] = 320, 240
		case "save-state":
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

func TestProcessRunnerBarrier(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		canary  bool
		failure string
	}{
		{"ok", true, ""},
		{"blank", false, "graphics canary never appeared"},
		{"skewed", true, "more than a second off"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			runner := fakeProcessRunner(t, tc.mode)
			vz := NewVZProvider(runner)
			template := fakeBundle(t)
			vz.Template = template
			vz.DiagnosticsDir = t.TempDir()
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
			report, err := vz.VerifyRestoreBarrier(ctx, "s1")
			if tc.failure == "" {
				if err != nil || !report.GraphicsCanaryOK || report.ClockSkewMS < -50 || report.ClockSkewMS > 50 {
					t.Fatal(report, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.failure) || !strings.Contains(err.Error(), "screen: ") {
				t.Fatal(report, err)
			}
			if report.GraphicsCanaryOK != tc.canary && tc.failure != "more than a second off" {
				t.Fatal(report)
			}
			data, w, h2, err := vz.CaptureFrame(ctx, "s1")
			if err != nil || w != 320 || h2 != 240 || len(data) == 0 {
				t.Fatal(w, h2, err)
			}
		})
	}
}

func TestProcessRunnerSnapshot(t *testing.T) {
	runner := fakeProcessRunner(t, "ok")
	vz := NewVZProvider(runner)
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
	vz := NewVZProvider(runner)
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
