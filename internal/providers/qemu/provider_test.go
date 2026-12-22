package qemu

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/storage"
)

func TestWindowsLifecycle(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, tpm), 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{nvram, disk, tpm + "/tpm2-00.permall"} {
		write(filepath.Join(dir, file), "base")
	}
	img := filepath.Join(dir, "qemu-img")
	write(img, "#!/bin/sh\ncase $1 in\ncreate) cp \"$7\" \"$8\";;\nconvert) src=${5#*file.filename=}; cp \"${src%%,backing.*}\" \"$6\";;\n*)exit 1;;esac\n")
	p := NewWindowsHVFProvider(Config{QEMUImg: img, Firmware: "/UEFI.fd", VNCPort: 5905, ControlPort: 7788})
	s := providers.InstanceSpec{InstanceID: "win", TemplateDir: dir, WorkDir: dir, Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetWindows}}
	h, err := p.Create(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	i := p.instances["win"]
	chip, vm := p.commands(i, "none")
	if !strings.Contains(strings.Join(chip, " "), "--tpm2 --tpmstate dir=swtpm_state") {
		t.Fatal(chip)
	}
	for _, flag := range []string{"-accel hvf", "-display none", "-vnc 127.0.0.1:5", "-device ramfb", "if=pflash", "readonly=on,file.locking=off", "backing.file.locking=off", "file=uefi_nvram.fd", "format=qcow2", "-device virtio-blk-pci,drive=os,bootindex=0", "-qmp unix:", "hostfwd=tcp:127.0.0.1:7788-:7733", "tpm-tis-device,tpmdev=tpm0,ppi=off"} {
		if !strings.Contains(strings.Join(vm, " "), flag) {
			t.Errorf("missing %q in %v", flag, vm)
		}
	}
	if _, err = p.Create(ctx, s); err == nil {
		t.Fatal("duplicate instance")
	}
	dst := filepath.Join(dir, "save")
	if err = p.Checkpoint(ctx, "win", dst); err != nil {
		t.Fatal(err)
	}
	if err = VerifyCheckpoint(dst); err != nil {
		t.Fatal(err)
	}
	if err = p.Destroy(ctx, "win"); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(h.WorkDir); !os.IsNotExist(err) {
		t.Fatal("clone remains")
	}
	s.CheckpointPath = dst
	if _, err = p.Create(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err = p.Destroy(ctx, "win"); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{nvram, disk, tpm + "/tpm2-00.permall"} {
		write(filepath.Join(dst, file), "changed")
		if _, err = p.Create(ctx, s); err == nil {
			t.Fatal("accepted corrupted", file)
		}
		write(filepath.Join(dst, file), "base")
	}
}

func TestRestoreBarrier(t *testing.T) {
	for _, tc := range []struct {
		name           string
		skew           int64
		graphics, pass bool
	}{{"ok", 0, true, true}, {"clock", 60000, true, false}, {"frame", 0, false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := barrierProvider(t, func(context.Context, string) (int64, bool, error) {
				return time.Now().UnixMilli() + tc.skew, tc.graphics, nil
			})
			r, err := p.VerifyRestoreBarrier(t.Context(), "id")
			if (err == nil) != tc.pass || !r.ChannelOK || !r.NetworkResetOK || r.GraphicsCanaryOK != tc.pass {
				t.Fatal(r, err)
			}
			if tc.name == "frame" && !strings.Contains(err.Error(), "graphics_ok stayed false") {
				t.Fatal(err)
			}
		})
	}
}

// The barrier corrects a guest clock that is more than 100 ms off and
// measures it again. A helper without the clock method keeps its skew.
func TestRestoreBarrierClockSync(t *testing.T) {
	for _, tc := range []struct {
		name         string
		skew         int64
		syncErr      error
		syncs        int
		wantMin, max int64
	}{
		{"behind", -900, nil, 1, -50, 50},
		{"close", -60, nil, 0, -110, -10},
		{"old helper", -900, errors.New("Unknown method"), 1, -950, -850},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			skew := tc.skew
			p, _ := barrierProvider(t, func(context.Context, string) (int64, bool, error) {
				mu.Lock()
				defer mu.Unlock()
				return time.Now().UnixMilli() + skew, true, nil
			})
			syncs := 0
			p.cfg.SyncClock = func(_ context.Context, address string) (int64, error) {
				mu.Lock()
				defer mu.Unlock()
				syncs++
				if address != "127.0.0.1:7788" || tc.syncErr != nil {
					return 0, tc.syncErr
				}
				offset := -skew
				skew = 0
				return offset, nil
			}
			r, err := p.VerifyRestoreBarrier(t.Context(), "id")
			if err != nil || syncs != tc.syncs || r.ClockSkewMS < tc.wantMin || r.ClockSkewMS > tc.max || !r.GraphicsCanaryOK {
				t.Fatalf("%+v %v after %d syncs", r, err, syncs)
			}
		})
	}
}

// A helper that never answers must produce a report naming the stuck step,
// the QEMU state, a saved screen and a hint, not a bare deadline error.
func TestRestoreBarrierDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		hints []string
	}{
		{"refused", io.EOF, []string{"nothing listens on TCP 7733", "setup.ps1"}},
		{"silent", os.ErrDeadlineExceeded, []string{"UEFI Shell", "CLIVM_QEMU_DISK_BUS=nvme", "CLIVM_QEMU_BOOT_TIMEOUT", "template prepare again"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, diag := barrierProvider(t, func(ctx context.Context, _ string) (int64, bool, error) {
				return 0, false, tc.err
			})
			p.barrierWait = 300 * time.Millisecond
			r, err := p.VerifyRestoreBarrier(t.Context(), "id")
			if err == nil || r.ChannelOK || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(r, err)
			}
			msg := err.Error()
			screen := filepath.Join(diag, "qemu-test-barrier.png")
			for _, want := range append(tc.hints, "did not answer on 127.0.0.1:7788 (guest TCP 7733)", "QEMU: running", "screen: "+screen, "template boot entry: uefi_nvram.fd has no") {
				if !strings.Contains(msg, want) {
					t.Errorf("missing %q in %s", want, msg)
				}
			}
			if r.FailureReason != msg {
				t.Fatal(r.FailureReason)
			}
			data, err := os.ReadFile(screen)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = png.Decode(bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// barrierProvider returns a provider with one running instance "id" whose
// QMP socket answers any number of connections.
func barrierProvider(t *testing.T, probe GuestProbe) (*WindowsHVFProvider, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "qemu-test")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, nvram), make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	// Darwin limits socket paths to 104 bytes. t.TempDir is too long.
	sockets, err := os.MkdirTemp("", "qm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockets) })
	i := &instance{dir: dir, template: dir, socketDir: sockets, endpoint: "127.0.0.1:7788", vm: &process{done: make(chan struct{})}}
	serveQMP(t, i.socket())
	diag := filepath.Join(root, "diag")
	p := NewWindowsHVFProvider(Config{Probe: probe, DiagnosticsDir: diag})
	p.graphicsWait = 0
	p.instances["id"] = i
	return p, diag
}

// serveQMP answers every connection: query-status reports running and
// screendump writes a 2x1 PPM.
func serveQMP(t *testing.T, path string) {
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { l.Close(); wg.Wait() })
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				enc, dec := json.NewEncoder(c), json.NewDecoder(c)
				enc.Encode(map[string]any{"QMP": map[string]any{"version": map[string]any{}, "capabilities": []string{}}})
				for {
					var r request
					if dec.Decode(&r) != nil {
						return
					}
					var ret any = map[string]any{}
					switch r.Execute {
					case "query-status":
						ret = Status{Status: "running", Running: true}
					case "screendump":
						path, _ := r.Arguments["filename"].(string)
						os.WriteFile(path, []byte("P6\n2 1\n255\n\x00\x00\xff\xff\x00\x00"), 0600)
					}
					enc.Encode(map[string]any{"id": r.ID, "return": ret})
				}
			}()
		}
	}()
}

func TestDeviceOptions(t *testing.T) {
	i := &instance{dir: "/w", endpoint: "127.0.0.1:7788", vnc: 5901}
	p := NewWindowsHVFProvider(Config{Firmware: "/UEFI.fd", DiskBus: DiskBusNVMe, DisplayDevice: "virtio-gpu-pci", Resolution: "1920X1080",
		DisableTPM: true, ExtraArgs: []string{"-device", "usb-storage,drive=iso"}})
	if err := p.cfg.validate(); err != nil {
		t.Fatal(err)
	}
	_, vm := p.commands(i, "none")
	line := strings.Join(vm, " ")
	for _, want := range []string{"-device virtio-gpu-pci,xres=1920,yres=1080", "-device nvme,drive=os,serial=clivm-os,bootindex=0", "-device usb-storage,drive=iso",
		"-device usb-kbd,msos-desc=off", "-device usb-tablet,msos-desc=off"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %s", want, line)
		}
	}
	if strings.Contains(line, "virtio-blk") || strings.Contains(line, "ramfb") {
		t.Error(line)
	}
	// A template that CLIVM prepared has the driver for the faster display.
	p.cfg.DisplayDevice, p.cfg.Resolution, i.dir = "", "", t.TempDir()
	if err := p.cfg.validate(); err != nil || p.cfg.displayDevice(i.dir) != "ramfb" {
		t.Error("default display", p.cfg.displayDevice(i.dir), err)
	}
	seed := t.TempDir()
	for _, name := range []string{"guest.json", "ClivmWinHelper.exe"} {
		if err := os.WriteFile(filepath.Join(seed, name), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := writePrepared(seed, i.dir, &PrepareReport{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(i.dir, "uefi_nvram.fd"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	clone := t.TempDir()
	if err := p.copyPlatform(i.dir, clone); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{i.dir, clone} {
		if got := p.cfg.displayDevice(dir); got != "virtio-gpu-pci" {
			t.Error("prepared template got", got)
		}
	}
	for name, cfg := range map[string]Config{
		"bus":               {DiskBus: "ide"},
		"ramfb resolution":  {Resolution: "1920x1080"},
		"bad resolution":    {DisplayDevice: "virtio-gpu-pci", Resolution: "1920"},
		"double resolution": {DisplayDevice: "virtio-gpu-pci,xres=800", Resolution: "1920x1080"},
		"display":           {DisplayDevice: "-vga"},
		"window":            {ExtraArgs: []string{"-display", "cocoa"}},
		"monitor":           {ExtraArgs: []string{"--monitor=stdio"}},
		"qmp":               {ExtraArgs: []string{"-qmp", "tcp:0.0.0.0:4444"}},
	} {
		cfg.Firmware = "/UEFI.fd"
		if err := NewWindowsHVFProvider(cfg).cfg.validate(); err == nil {
			t.Errorf("%s: accepted %+v", name, cfg)
		}
	}
}

func TestTemplateNotes(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	qcow := func(size uint64) []byte {
		h := make([]byte, 32)
		copy(h, "QFI\xfb")
		binary.BigEndian.PutUint64(h[24:], size)
		return h
	}
	write(nvram, make([]byte, 1024))
	write(disk, qcow(20<<30))
	notes := TemplateNotes(dir)
	if !strings.Contains(notes["boot entry"], "Windows Boot Manager") || !strings.Contains(notes["disk size"], "disk.qcow2 is 20 GiB") {
		t.Fatal(notes)
	}
	entry := []byte("Boot0000")
	for _, r := range "Windows Boot Manager" {
		entry = append(entry, byte(r), 0)
	}
	write(nvram, entry)
	write(disk, qcow(64<<30))
	if notes := TemplateNotes(dir); len(notes) != 0 {
		t.Fatal(notes)
	}
}

// Startup failures carry the child's stderr and, with a TPM, the opt-out.
func TestStartupErrors(t *testing.T) {
	for _, tc := range []struct {
		name, swtpm, qemu string
		noTPM             bool
		want              []string
	}{
		{"swtpm", "echo 'swtpm: cannot open state' >&2; exit 1", "exit 0", false, []string{"start swtpm", "exited during startup", "swtpm: cannot open state", "CLIVM_QEMU_DISABLE_TPM=1"}},
		{"qemu", "", "echo 'qemu: hvf unavailable' >&2; exit 3", true, []string{"start QEMU", "exit status 3", "qemu: hvf unavailable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := func(name, body string) string {
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
				return path
			}
			tmpl := filepath.Join(dir, "template")
			if err := os.MkdirAll(filepath.Join(tmpl, tpm), 0700); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{nvram, disk} {
				if err := os.WriteFile(filepath.Join(tmpl, file), []byte("base"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			p := NewWindowsHVFProvider(Config{Firmware: "/UEFI.fd", DisableTPM: tc.noTPM,
				QEMUImg: script("qemu-img", `cp "$7" "$8"`), SWTPM: script("swtpm", tc.swtpm), QEMU: script("qemu", tc.qemu)})
			s := providers.InstanceSpec{InstanceID: "win", TemplateDir: tmpl, WorkDir: filepath.Join(dir, "work"), Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetWindows}}
			if _, err := p.Create(t.Context(), s); err != nil {
				t.Fatal(err)
			}
			defer p.Destroy(context.WithoutCancel(t.Context()), "win")
			err := p.Start(t.Context(), "win")
			if err == nil {
				t.Fatal("started")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q in %v", want, err)
				}
			}
			if tc.noTPM && strings.Contains(err.Error(), "DISABLE_TPM") {
				t.Error(err)
			}
		})
	}
}

func TestDirectKernel(t *testing.T) {
	img, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip(err)
	}
	for _, format := range []string{"raw", "qcow2"} {
		t.Run(format, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			dir := t.TempDir()
			base := filepath.Join(dir, "disk."+format)
			if out, err := exec.CommandContext(ctx, img, "create", "-f", format, base, "16M").CombinedOutput(); err != nil {
				t.Fatal(err, string(out))
			}
			if err := os.Chmod(base, 0400); err != nil {
				t.Fatal(err)
			}
			hash, err := digest(base)
			if err != nil {
				t.Fatal(err)
			}
			// Minimal ARM64 infinite branch for opt-in, headless HVF smoke tests.
			kernel := filepath.Join(dir, "Image")
			initrd := filepath.Join(dir, "initrd")
			for _, path := range []string{kernel, initrd} {
				if err := os.WriteFile(path, []byte{0, 0, 0, 0x14}, 0400); err != nil {
					t.Fatal(err)
				}
			}
			cfg := Config{Target: "linux", DisableTPM: true, KernelPath: kernel, InitrdPath: initrd, KernelAppend: "console=ttyAMA0", GuestPort: 8042, DisplayDevice: "virtio-gpu-pci", CPUs: 1, MemoryMiB: 256, ExtraArgs: []string{"-no-reboot"}}
			p := NewWindowsHVFProvider(cfg)
			if p.Name() != "qemu-hvf-linux" || !slices.Equal(p.SupportedTargets(), []protocol.TargetOS{"linux"}) {
				t.Fatal(p.Name(), p.SupportedTargets())
			}
			s := providers.InstanceSpec{InstanceID: "test", TemplateDir: dir, WorkDir: filepath.Join(t.TempDir(), strings.Repeat("w", 100)), Recipe: protocol.EnvironmentRecipe{Target: "linux"}}
			h, err := p.Create(ctx, s)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if p.instances[s.InstanceID] != nil {
					_ = p.Destroy(ctx, s.InstanceID)
				}
			}()
			if h.Metadata["backing_format"] != format || len(h.Metadata["qmp"]) >= 104 {
				t.Fatal(h.Metadata)
			}
			chip, vm := p.commands(p.instances[s.InstanceID], "none")
			args := strings.Join(vm, " ")
			if chip != nil || strings.Contains(args, "tpm") || strings.Contains(args, "pflash") {
				t.Fatal(chip, vm)
			}
			for _, flag := range []string{"-kernel " + kernel, "-initrd " + initrd, "-append " + cfg.KernelAppend, "-:8042", "-device virtio-gpu-pci", "backing.read-only=on,backing.file.locking=off", "-no-reboot"} {
				if !strings.Contains(args, flag) {
					t.Fatal(flag, args)
				}
			}
			if err := p.Checkpoint(ctx, s.InstanceID, filepath.Join(dir, "checkpoint")); !errors.Is(err, errors.ErrUnsupported) {
				t.Fatal(err)
			}
			if os.Getenv("CLIVM_TEST_HVF") == "1" {
				if err := p.Start(ctx, s.InstanceID); err != nil {
					log, _ := os.ReadFile(filepath.Join(h.WorkDir, "runtime.log"))
					t.Fatalf("start: %v: %s", err, log)
				}
				data, w, height, err := p.CaptureFrame(ctx, s.InstanceID)
				if err != nil {
					t.Fatal(err)
				}
				frame, err := png.DecodeConfig(bytes.NewReader(data))
				if err != nil || frame.Width != w || frame.Height != height {
					t.Fatal(frame, err)
				}
				t.Logf("HVF %s backing, QMP frame %dx%d", format, w, height)
			}
			if err := p.Destroy(ctx, s.InstanceID); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{h.WorkDir, filepath.Dir(h.Metadata["qmp"])} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal(path, err)
				}
			}
			if got, err := digest(base); err != nil || got != hash {
				t.Fatal("base changed", err)
			}
		})
	}
}

func TestWindowsSnapshot(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip(err)
	}
	for _, direct := range []bool{false, true} {
		ctx := t.Context()
		src := t.TempDir()
		cfg := Config{Firmware: "uefi"}
		if direct {
			cfg.KernelPath = "kernel"
			cfg.DisableTPM = true
		}
		if err := os.Mkdir(filepath.Join(src, tpm), 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"disk.img", nvram, tpm + "/chip"} {
			if err := os.WriteFile(filepath.Join(src, name), make([]byte, 4096), 0600); err != nil {
				t.Fatal(err)
			}
		}
		p := NewWindowsHVFProvider(cfg)
		s := providers.InstanceSpec{InstanceID: "a", TemplateDir: src, WorkDir: t.TempDir(), Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetWindows}}
		if _, err := p.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
		defer p.Destroy(ctx, "a")
		s.CheckpointPath = t.TempDir()
		if _, err := p.SaveSnapshot(ctx, "a", s.CheckpointPath, providers.SnapshotSaveOptions{}); err != nil {
			t.Fatal(err)
		}
		if !direct {
			if err := VerifyCheckpoint(s.CheckpointPath); err != nil {
				t.Fatal(err)
			}
		}
		s.InstanceID = "b"
		h, err := p.Create(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Destroy(ctx, "b")
		backing, err := storage.QCOW2Backing(filepath.Join(h.WorkDir, disk))
		if err != nil || backing != filepath.Join(s.CheckpointPath, disk) {
			t.Fatal(backing, err)
		}
		if !direct {
			if err = VerifyCheckpoint(s.CheckpointPath); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestLiveSnapshotResumesOnFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		p := NewWindowsHVFProvider(Config{KernelPath: "kernel", DisableTPM: true})
		sock := mockQMP(t, []string{"query-status", "stop", "cont"})
		dir := filepath.Dir(sock)
		if err := os.Rename(sock, filepath.Join(dir, "qmp.sock")); err != nil {
			t.Fatal(err)
		}
		p.instances["running"] = &instance{dir: dir, vm: &process{}}
		if !fail {
			if err := os.WriteFile(filepath.Join(dir, disk), []byte("state"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := p.SaveSnapshot(t.Context(), "running", t.TempDir(), providers.SnapshotSaveOptions{})
		if (err != nil) != fail {
			t.Fatal(fail, err)
		}
	}
}

func TestClockSkewError(t *testing.T) {
	for skew, want := range map[int64]string{
		-28_801_000: "guest clock is 8h0m1s behind the host, more than the 5s limit. That is a time zone offset",
		12_000:      "guest clock is 12s ahead of the host, more than the 5s limit",
		-19_800_000: "5h30m0s behind the host, more than the 5s limit. That is a time zone offset",
	} {
		if got := clockSkewError(skew).Error(); !strings.Contains(got, want) {
			t.Errorf("%d: %s", skew, got)
		}
	}
	if got := clockSkewError(12_000).Error(); strings.Contains(got, "RealTimeIsUniversal") {
		t.Error(got)
	}
}
