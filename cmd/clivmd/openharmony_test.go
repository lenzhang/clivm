package main

import (
	"bytes"
	harmonyadapter "clivm/internal/adapters/harmony"
	"context"
	"errors"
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
	t.Setenv("HOME", root)
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(root, "host.json"))
	t.Setenv("CLIVM_HARMONY_EMULATOR", "optional")
	// DevEco's tools are there, but no such device.
	t.Setenv("DEVECO_HOME", root)
	t.Setenv("DEVECO_SDK_HOME", root)
	for _, name := range []string{"emulator/Emulator", "toolchains/hdc"} {
		bin := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(bin), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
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
				want = `no DevEco device "optional" in ` + root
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
	for _, bad := range [][4]string{{"720", "0", "512", "5s"}, {"10x10", "-2", "8g", "soon"}, {"720x1280x2", "1000", "", "-1m"}, {"", "1", "", ""}} {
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
	for _, name := range []string{"Image", "config.ini"} {
		if err := os.WriteFile(filepath.Join(template, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// The display never changes, like an idle home screen.
	if err := os.WriteFile(filepath.Join(root, "frame"), testPNG(t, false), 0600); err != nil {
		t.Fatal(err)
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
  "file recv "*) cp "$FAKE_SDK/frame" "$4" ;;
  "shell bm dump -n org.example") echo '{"mainElementName": "EntryAbility"}' ;;
  "shell aa start -a EntryAbility -b org.example") echo "start ability successfully." ;;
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

// testPNG returns a 4x4 frame: one flat color when blank, otherwise a
// status bar over a background.
func testPNG(t *testing.T, blank bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := range 4 {
		for x := range 4 {
			c := color.RGBA{R: 30, G: 30, B: 30, A: 255}
			if y == 0 && !blank {
				c = color.RGBA{R: 240, G: 240, B: 240, A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDevEcoGraphicsCanary(t *testing.T) {
	dir := t.TempDir()
	for name, blank := range map[string]bool{"static": false, "blank": true} {
		if err := os.WriteFile(filepath.Join(dir, name), testPNG(t, blank), 0600); err != nil {
			t.Fatal(err)
		}
	}
	h := harmonyprov.HDC{Path: filepath.Join(dir, "hdc"), Target: "127.0.0.1:9020"}
	script := `#!/bin/sh
case "$1 $2" in
"tconn 127.0.0.1:9020") exit 0 ;;
"-t 127.0.0.1:9020") shift 2 ;;
*) exit 2 ;;
esac
case "$*" in
"shell param get bootevent.boot.completed") echo 1 ;;
"shell uitest screenCap -p "*) eval "$CAPTURE" ;;
"shell rm -f "*) exit 0 ;;
"file recv "*) echo "$4" >> "$0.frames"; eval "$RECV" ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(h.Path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, capture, recv, want string }{
		{"static", "exit 0", `cp "` + dir + `/static" "$4"`, ""},
		{"blank", "exit 0", `cp "` + dir + `/blank" "$4"`, "blank 4x4 frame: every pixel is #1e1e1e"},
		{"undecodable", "exit 0", `echo garbage > "$4"`, "png: invalid format"},
		{"capture error", "echo '[Fail]screen capture failed'", "exit 2", "[Fail]screen capture failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Remove(h.Path + ".frames")
			t.Setenv("CAPTURE", tc.capture)
			t.Setenv("RECV", tc.recv)
			ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
			defer cancel()
			network, graphics, err := harmonyadapter.VerifyDevEcoGuest(ctx, h)
			if !network || graphics != (tc.want == "") {
				t.Fatal(network, graphics, err)
			}
			if tc.want == "" {
				// One fresh capture of a static screen is enough.
				if b, _ := os.ReadFile(h.Path + ".frames"); err != nil || strings.Count(string(b), "\n") != 1 {
					t.Fatal(err, string(b))
				}
				return
			}
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "DevEco graphics canary") || !strings.Contains(err.Error(), tc.want) {
				t.Fatal(err)
			}
		})
	}
}
