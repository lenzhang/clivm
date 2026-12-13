package qemu

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
	chip, vm := p.commands(i)
	if !strings.Contains(strings.Join(chip, " "), "--tpm2 --tpmstate dir=swtpm_state") {
		t.Fatal(chip)
	}
	for _, flag := range []string{"-accel hvf", "-display none", "-vnc 127.0.0.1:5", "if=pflash", "readonly=on,file.locking=off", "backing.file.locking=off", "file=uefi_nvram.fd", "format=qcow2", "-qmp unix:", "hostfwd=tcp:127.0.0.1:7788-:7733", "tpm-tis-device"} {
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
			p := NewWindowsHVFProvider(Config{Probe: func(context.Context, string) (int64, bool, error) {
				return time.Now().UnixMilli() + tc.skew, tc.graphics, nil
			}})
			path := mockQMP(t, []string{"query-status", "set_link", "set_link"})
			if err := os.Rename(path, filepath.Join(filepath.Dir(path), "qmp.sock")); err != nil {
				t.Fatal(err)
			}
			p.instances["id"] = &instance{dir: filepath.Dir(path), vm: &process{}}
			r, err := p.VerifyRestoreBarrier(t.Context(), "id")
			if (err == nil) != tc.pass || !r.ChannelOK || !r.NetworkResetOK || r.GraphicsCanaryOK != tc.pass {
				t.Fatal(r, err)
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
			chip, vm := p.commands(p.instances[s.InstanceID])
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
