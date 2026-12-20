package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"clivm/internal/bootstrap"
	"clivm/internal/daemon"
	p "clivm/internal/protocol"
	harmonyprov "clivm/internal/providers/harmony"
)

func TestOpenHarmonyRegistry(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(root, "host.json"))
	t.Setenv("CLIVM_HARMONY_EMULATOR", "optional")
	t.Setenv("CLIVM_TEMPLATE_DIR", "")
	t.Setenv("CLIVM_OPENHARMONY_DIR", "")
	t.Setenv("CLIVM_HDC_PATH", "")
	saved, override := filepath.Join(root, "saved"), filepath.Join(root, "override")
	for _, dir := range []string{saved, override} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "bzImage"), []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := bootstrap.SaveHostConfig(bootstrap.HostConfig{OpenHarmonyDir: saved}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{saved, override} {
		if dir == override {
			t.Setenv("CLIVM_OPENHARMONY_DIR", override)
		}
		d := daemon.New(buildDefaultRegistry(nil))
		defer d.Close()
		for _, provider := range []string{"", "openharmony-qemu", "deveco-emu"} {
			_, err := d.Up(t.Context(), p.UpRequest{Target: p.TargetHarmonyOS, Provider: provider})
			want := filepath.Join(dir, "ramdisk.img")
			if provider == "deveco-emu" {
				want = "missing HarmonyOS template"
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%q expected %q, got %v", provider, want, err)
			}
		}
	}
}

func TestOpenHarmonyConfigFromEnv(t *testing.T) {
	set := func(resolution, cpus, memory, timeout string) {
		t.Setenv("CLIVM_OPENHARMONY_RESOLUTION", resolution)
		t.Setenv("CLIVM_OPENHARMONY_CPUS", cpus)
		t.Setenv("CLIVM_OPENHARMONY_MEMORY_MIB", memory)
		t.Setenv("CLIVM_OPENHARMONY_BOOT_TIMEOUT", timeout)
	}
	unset := func(c harmonyprov.OpenHarmonyQEMUConfig) bool {
		return c.Width == 0 && c.Height == 0 && c.CPUs == 0 && c.MemoryMiB == 0 && c.BootTimeout == 0
	}
	set("", "", "", "")
	if c := openHarmonyConfigFromEnv("/bin/hdc"); !unset(c) || c.HDCPath != "/bin/hdc" {
		t.Fatalf("defaults changed: %+v", c)
	}
	set(" 720X1280 ", "4", "8192", "10m")
	c := openHarmonyConfigFromEnv("")
	if c.Width != 720 || c.Height != 1280 || c.CPUs != 4 || c.MemoryMiB != 8192 || c.BootTimeout != 10*time.Minute {
		t.Fatalf("%+v", c)
	}
	t.Setenv("CLIVM_OPENHARMONY_BOOT_TIMEOUT", "600")
	if c := openHarmonyConfigFromEnv(""); c.BootTimeout != 10*time.Minute {
		t.Fatal(c.BootTimeout)
	}
	// Invalid values keep the provider defaults.
	for _, bad := range [][4]string{{"720", "0", "512", "5s"}, {"10x10", "-2", "8g", "soon"}, {"720x1280x2", "1000", "", "-1m"}} {
		set(bad[0], bad[1], bad[2], bad[3])
		if c := openHarmonyConfigFromEnv(""); !unset(c) {
			t.Fatalf("%q accepted: %+v", bad, c)
		}
	}
}

func TestLocalOpenHarmonySession(t *testing.T) {
	root := os.Getenv("CLIVM_TEST_OPENHARMONY_DIR")
	if root == "" {
		t.Skip("set CLIVM_TEST_OPENHARMONY_DIR for a local headless VM")
	}
	work := t.TempDir()
	t.Setenv("CLIVM_EPHEMERAL_DIR", work)
	t.Setenv("CLIVM_OPENHARMONY_DIR", root)
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(work, "host.json"))
	t.Setenv("CLIVM_HDC_PATH", filepath.Join(root, "toolchains/hdc"))
	d := daemon.New(buildDefaultRegistry(nil))
	defer d.Close()
	s, err := d.Up(t.Context(), p.UpRequest{Target: p.TargetHarmonyOS})
	if err != nil {
		t.Fatal(err)
	}
	if s.Phase != p.PhaseLeased || s.Provider != "openharmony-qemu" {
		t.Fatal(s)
	}
	if err := d.Down(s.Identity.SessionID); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(work); err != nil || len(entries) > 0 {
		t.Fatal("leaked guest", entries, err)
	}
}

func TestExplicitDevEcoSession(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("DevEco uses APFS clonefile")
	}
	root := t.TempDir()
	template := filepath.Join(root, "template")
	if err := os.Mkdir(template, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(root, "host.json"))
	t.Setenv("CLIVM_TEMPLATE_DIR", template)
	t.Setenv("CLIVM_EPHEMERAL_DIR", filepath.Join(root, "work"))
	t.Setenv("CLIVM_HARMONY_EMULATOR", "test")
	t.Setenv("CLIVM_OPENHARMONY_DIR", template)
	t.Setenv("DEVECO_HOME", root)
	t.Setenv("DEVECO_SDK_HOME", root)
	t.Setenv("FAKE_SDK", root)
	if err := os.WriteFile(filepath.Join(template, "Image"), []byte("kernel"), 0600); err != nil {
		t.Fatal(err)
	}
	for n, name := range []string{"first", "second"} {
		var buf bytes.Buffer
		img := image.NewRGBA(image.Rect(0, 0, 1, 1))
		img.SetRGBA(0, 0, color.RGBA{R: uint8(n), A: 255})
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, script := range map[string]string{
		"emulator/Emulator": `case "$*" in *-noWindow*) exec sleep 60 ;; *) exit 1 ;; esac`,
		"toolchains/hdc": `
case "$2" in 127.0.0.1:*) ;; *) exit 1 ;; esac
[ "$1" = tconn ] && exit 0
[ "$1" = -t ] || exit 1
shift 2
case "$*" in
  "shell param get bootevent.boot.completed") echo 1 ;;
  "shell date +%s") date +%s ;;
  "shell uitest screenCap "*|"shell rm -f "*) exit 0 ;;
  "file recv "*) if [ -f "$FAKE_SDK/first" ]; then mv "$FAKE_SDK/first" "$4"; else cp "$FAKE_SDK/second" "$4"; fi ;;
  "shell aa start -a EntryAbility -b org.example") exit 0 ;;
  "shell pidof org.example") echo 42 ;;
  *) exit 1 ;;
esac`,
	} {
		bin := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(bin), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	d := daemon.New(buildDefaultRegistry(nil))
	defer d.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	s, err := d.Up(ctx, p.UpRequest{Target: p.TargetHarmonyOS, Provider: "deveco-emu", AppID: "org.example"})
	if err != nil || s.Provider != "deveco-emu" || s.AppPID != 42 {
		t.Fatal(s, err)
	}
	if err := d.Down(s.Identity.SessionID); err != nil {
		t.Fatal(err)
	}
}
