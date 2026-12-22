package harmony

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/snapshot"
	"clivm/internal/storage"
)

func TestLocalOpenHarmonyBoot(t *testing.T) {
	root := os.Getenv("CLIVM_TEST_OPENHARMONY_DIR")
	if root == "" {
		t.Skip("set CLIVM_TEST_OPENHARMONY_DIR for a local headless VM")
	}
	p := NewOpenHarmonyQEMUProvider(OpenHarmonyQEMUConfig{})
	s := providers.InstanceSpec{InstanceID: "local", TemplateDir: root, WorkDir: t.TempDir(), Headless: true, Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetHarmonyOS}}
	h, err := p.Create(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := p.Destroy(t.Context(), s.InstanceID); err != nil {
			t.Error(err)
		}
	}()
	if err = p.Start(t.Context(), s.InstanceID); err != nil {
		log, _ := os.ReadFile(filepath.Join(h.WorkDir, "serial.log"))
		t.Fatalf("%v\n%s", err, log[max(0, len(log)-1500):])
	}
	verifyOHOS(t, p, h)
}

func verifyOHOS(t *testing.T, p *OpenHarmonyQEMUProvider, h *providers.InstanceHandle) {
	t.Helper()
	ctx, id := t.Context(), h.InstanceID
	r, err := p.VerifyRestoreBarrier(ctx, id)
	if err != nil || !r.ChannelOK || !r.NetworkResetOK || !r.GraphicsCanaryOK {
		t.Fatal(r, err)
	}
	if err = p.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err = p.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	frame, err := p.ScreendumpPNG(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(frame))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("guest frame %v, clock skew %d ms", img.Bounds(), r.ClockSkewMS)
}

func TestQMPHelper(t *testing.T) {
	if os.Getenv("OHOS_QMP_HELPER") != "1" {
		return
	}
	var socket string
	for n, arg := range os.Args {
		if arg == "-qmp" {
			socket = strings.Split(strings.TrimPrefix(os.Args[n+1], "unix:"), ",")[0]
		}
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = os.WriteFile(os.Getenv("OHOS_READY"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	enc, dec := json.NewEncoder(conn), json.NewDecoder(conn)
	enc.Encode(map[string]any{"QMP": map[string]any{"version": map[string]any{}}})
	log, err := os.Create(os.Getenv("OHOS_QMP_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	for {
		var msg struct {
			ID        int
			Execute   string
			Arguments json.RawMessage
		}
		if err := dec.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		var args struct{ Filename string }
		_ = json.Unmarshal(msg.Arguments, &args)
		log.WriteString(msg.Execute + "\n")
		result := map[string]any{}
		switch msg.Execute {
		case "screendump":
			// Two different pixels, or the frame the test left in OHOS_FRAME.
			frame := []byte("P6\n2 1\n255\n\x20\x0a\x23\x00\x00\x00")
			if data, err := os.ReadFile(os.Getenv("OHOS_FRAME")); err == nil {
				frame = data
			}
			if err := os.WriteFile(args.Filename, frame, 0600); err != nil {
				t.Fatal(err)
			}
		case "query-status":
			result = map[string]any{"status": "running", "running": true}
		case "query-migrate":
			result = map[string]any{"status": "completed"}
		}
		enc.Encode(map[string]any{"id": msg.ID, "return": result})
		if msg.Execute == "quit" {
			return
		}
	}
}

// setFrame replaces the fake QEMU's next screendump atomically.
func setFrame(t *testing.T, ppm string) {
	path := os.Getenv("OHOS_FRAME")
	if err := os.WriteFile(path+".new", []byte(ppm), 0600); err != nil {
		t.Error(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Error(err)
	}
}

func TestFrameDetail(t *testing.T) {
	encode := func(img image.Image) []byte {
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	black := image.NewRGBA(image.Rect(0, 0, 360, 720))
	draw.Draw(black, black.Bounds(), image.NewUniform(color.Black), image.Point{}, draw.Src)
	static := image.NewRGBA(black.Bounds())
	draw.Draw(static, static.Bounds(), image.NewUniform(color.Black), image.Point{}, draw.Src)
	static.Set(359, 719, color.RGBA{0x30, 0x30, 0x30, 0xff}) // a lone status bar pixel
	gray := image.NewGray(image.Rect(0, 0, 4, 4))
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"static", encode(static), ""},
		{"black", encode(black), "360x720 screen is a single color (#000000)"},
		{"gray", encode(gray), "4x4 screen is a single color"},
		{"garbage", []byte("P6\n1 1\n255\nABC"), "not a PNG"},
		{"empty", nil, "not a PNG"},
	} {
		err := frameDetail(tc.data)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func ohosFixture(t *testing.T, kernel string) (OpenHarmonyQEMUConfig, providers.InstanceSpec) {
	t.Helper()
	dir := t.TempDir()
	base := filepath.Join(dir, "base")
	images := base
	if kernel == "Image" {
		images = filepath.Join(base, "images")
	}
	if err := os.MkdirAll(images, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(file, body string) string {
		if err := os.WriteFile(file, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		return file
	}
	for _, name := range []string{kernel, "system.img", "vendor.img", "ramdisk.img", "updater.img", "userdata.img"} {
		write(filepath.Join(images, name), "base")
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OHOS_BIN", bin)
	t.Setenv("OHOS_READY", filepath.Join(dir, "ready"))
	t.Setenv("OHOS_QMP_LOG", filepath.Join(dir, "monitor"))
	t.Setenv("OHOS_HDC_LOG", filepath.Join(dir, "hdc.log"))
	t.Setenv("OHOS_FRAME", filepath.Join(dir, "frame.ppm"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	write(filepath.Join(dir, "qemu-img"), `#!/bin/sh
[ "$1 $2 $3 $4 $5 $6" = "create -f qcow2 -F raw -b" ] || exit 1
[ -f "$7" ] || exit 1
echo "$7" > "$8"
`)
	write(filepath.Join(dir, "qemu-system-aarch64"), `#!/bin/sh
[ "$1" = --version ] && { echo "QEMU emulator version 11.1.4"; exit; }
[ "$1 $2" = "-display help" ] && { printf 'Available display backend types:\nnone\ndbus\n'; exit; }
echo "$@" > args
if [ -n "$OHOS_QEMU_FAIL" ]; then
  i=0
  while [ $i -lt 40 ]; do echo "qemu-system-aarch64: warning: early line $i" >&2; i=$((i+1)); done
  for arg; do case "$arg" in file:*serial.log) echo "Kernel panic - not syncing: VFS: Unable to mount root fs" > "${arg#file:}" ;; esac; done
  echo "qemu-system-aarch64: -accel hvf: Error: HV_UNSUPPORTED" >&2
  exit 3
fi
for arg; do case "$arg" in file:*serial.log) echo "init: start service foundation" > "${arg#file:}" ;; esac; done
export OHOS_QMP_HELPER=1
exec "$OHOS_BIN" -test.run=^TestQMPHelper$ -- "$@"
`)
	hdc := write(filepath.Join(dir, "hdc"), `#!/bin/sh
echo "$*" >> "$OHOS_HDC_LOG"
case "$2" in 127.0.0.1:*) ;; *) exit 1 ;; esac
if [ -n "$OHOS_PRIVATE" ]; then
  case "$1" in
    tconn) echo "Connect server failed"; exit 1 ;;
    -s) if [ "$5" = -m ]; then exec sleep 30; fi
        [ "$3" = tconn ] && exit 0
        exit 1 ;;
    -t) [ "$3" = -s ] || exit 1; target="$2"; shift 4; set -- -t "$target" "$@" ;;
  esac
fi
if [ "$1" = tconn ]; then
  if [ -n "$OHOS_NO_GUEST" ]; then echo "[Fail]Connect failed"; exit 1; fi
  exit 0
fi
[ "$1" = -t ] || exit 1
shift 2
case "$*" in
"shell param get bootevent.boot.completed") if [ -z "$OHOS_NEVER" ] && [ -f "$OHOS_READY" ]; then echo true; else echo 0; fi ;;
"shell param get") printf '    bootevent.wms.ready = true\r\n    bootevent.boot.completed = false\r\n    bootevent.appfwk.ready = false\r\n    const.product.name = ohos\r\n' ;;
"shell date +%s") if [ -n "$OHOS_CLOCK" ]; then echo "$OHOS_CLOCK"; else date +%s; fi ;;
*) exit 2 ;;
esac
`)
	return OpenHarmonyQEMUConfig{HDCPath: hdc, Accel: "tcg", BootTimeout: 5 * time.Second},
		providers.InstanceSpec{InstanceID: "one", TemplateDir: base, WorkDir: filepath.Join(dir, "work"), Recipe: protocol.EnvironmentRecipe{Target: protocol.TargetHarmonyOS, AppID: "org.test"}}
}

func TestOpenHarmonyQEMU(t *testing.T) {
	cfg, s := ohosFixture(t, "Image")
	p := NewOpenHarmonyQEMUProvider(cfg)
	caps := p.LifecycleCapabilities()
	if caps.PauseResume != protocol.CapAvailable || caps.SaveRestore != protocol.CapAvailable || caps.ConcurrentMemoryFork != protocol.CapUnsupported {
		t.Fatal(caps)
	}
	ctx := t.Context()
	h, err := p.Create(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy(ctx, h.InstanceID)
	if h.ProviderName != "openharmony-qemu" || h.Metadata["app_id"] != "org.test" || h.Metadata["hdc"] != cfg.HDCPath || ValidateTarget(h.ControlEndpoint) != nil {
		t.Fatal(h)
	}
	if _, err = p.Create(ctx, s); err == nil {
		t.Fatal("duplicate instance")
	}
	s.InstanceID = "two"
	h2, err := p.Create(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if h2.WorkDir == h.WorkDir || h2.ControlEndpoint == h.ControlEndpoint {
		t.Fatal("shared instance")
	}
	if err = p.Destroy(ctx, h2.InstanceID); err != nil {
		t.Fatal(err)
	}
	read := func(file string) string {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	base := filepath.Join(s.TemplateDir, "images")
	for _, name := range []string{"updater", "userdata"} {
		if read(filepath.Join(h.WorkDir, name+".qcow2")) != filepath.Join(base, name+".img") {
			t.Fatal("backing file", name)
		}
	}
	if err = p.Start(ctx, h.InstanceID); err != nil {
		t.Fatal(err)
	}
	args := read(filepath.Join(h.WorkDir, "args"))
	for _, part := range []string{"-display dbus,p2p=yes", "-audiodev none,id=snd0", "-monitor none", "-machine virt,gic-version=3 -accel tcg,thread=multi -cpu max,pauth-impdef=on",
		"video=Virtual-1:360x720 console=ttyAMA0,115200", "timeout_ratio=20 ohos.boot.appfreeze_ratio=9999",
		"hostfwd=tcp:" + h.ControlEndpoint + "-:55555", "-device virtio-tablet-pci", "-device virtio-keyboard-pci", "-qmp unix:" + h.Metadata["qmp"],
		"file=" + h.WorkDir + "/updater.qcow2,format=qcow2,id=updater,index=0",
		"file=" + base + "/system.img,format=raw,id=system,index=1,readonly=on,file.locking=off",
		"file=" + base + "/vendor.img,format=raw,id=vendor,index=2,readonly=on,file.locking=off",
		"file=" + h.WorkDir + "/userdata.qcow2,format=qcow2,id=userdata,index=3"} {
		if !strings.Contains(args, part) {
			t.Errorf("missing %q in %s", part, args)
		}
	}
	verifyOHOS(t, p, h)
	// A screen of one color fails the canary. One that is drawn while the
	// barrier retries passes.
	p.graphicsWait = 0
	setFrame(t, "P6\n2 1\n255\n\x00\x00\x00\x00\x00\x00")
	if r, err := p.VerifyRestoreBarrier(ctx, h.InstanceID); err == nil || r.GraphicsCanaryOK || !strings.Contains(r.FailureReason, "2x1 screen is a single color (#000000)") {
		t.Fatal(r, err)
	}
	p.graphicsWait = 5 * time.Second
	time.AfterFunc(700*time.Millisecond, func() { setFrame(t, "P6\n2 1\n255\n\x00\x00\x00\xff\xff\xff") })
	if r, err := p.VerifyRestoreBarrier(ctx, h.InstanceID); err != nil || !r.GraphicsCanaryOK {
		t.Fatal(r, err)
	}
	t.Setenv("OHOS_CLOCK", "1")
	if r, err := p.VerifyRestoreBarrier(ctx, h.InstanceID); err == nil || r.FailureReason == "" {
		t.Fatal("accepted stale guest clock")
	}
	if err := p.Destroy(ctx, h.InstanceID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.WorkDir); !os.IsNotExist(err) || len(p.instances) != 0 {
		t.Fatal("instance leaked")
	}
	if got := read(os.Getenv("OHOS_QMP_LOG")); !regexp.MustCompile(`^qmp_capabilities\nscreendump\nstop\ncont\nscreendump\nscreendump\n(screendump\n){2,}quit$`).MatchString(got) {
		t.Fatal(got)
	}
	lines := strings.Split(read(os.Getenv("OHOS_HDC_LOG")), "\n")
	for _, line := range lines {
		if line != "tconn "+h.ControlEndpoint && line != "tconn "+h.ControlEndpoint+" -remove" && !strings.HasPrefix(line, "-t "+h.ControlEndpoint+" shell ") {
			t.Fatal("unscoped hdc", line)
		}
	}
	if lines[len(lines)-1] != "tconn "+h.ControlEndpoint+" -remove" {
		t.Fatal(lines)
	}
	for _, name := range []string{"system", "vendor", "userdata", "updater"} {
		if read(filepath.Join(base, name+".img")) != "base" {
			t.Fatal("base changed")
		}
	}
}

func TestOpenHarmonyValidationAndTimeout(t *testing.T) {
	cfg, s := ohosFixture(t, "bzImage")
	cfg.QEMU = "qemu-system-aarch64" // fake monitor helper
	t.Setenv("OHOS_NEVER", "1")
	cfg.BootTimeout = 150 * time.Millisecond
	cfg.Width, cfg.Height = 432, 864
	cfg.Accel = "kvm"
	ctx := t.Context()
	for name, bad := range map[string]func(*OpenHarmonyQEMUConfig){
		"width":   func(c *OpenHarmonyQEMUConfig) { c.Width = 100 },
		"height":  func(c *OpenHarmonyQEMUConfig) { c.Height = -720 },
		"cpus":    func(c *OpenHarmonyQEMUConfig) { c.CPUs = -1 },
		"one cpu": func(c *OpenHarmonyQEMUConfig) { c.CPUs = 1 },
		"memory":  func(c *OpenHarmonyQEMUConfig) { c.MemoryMiB = 512 },
		"timeout": func(c *OpenHarmonyQEMUConfig) { c.BootTimeout = -time.Second },
	} {
		c := cfg
		bad(&c)
		if _, err := NewOpenHarmonyQEMUProvider(c).Create(ctx, s); err == nil {
			t.Errorf("%s: accepted %+v", name, c)
		}
	}
	if entries, _ := os.ReadDir(s.WorkDir); len(entries) != 0 {
		t.Fatal("invalid configuration left files", entries)
	}
	p := NewOpenHarmonyQEMUProvider(cfg)
	nested := s
	nested.WorkDir = filepath.Join(s.TemplateDir, "work")
	if _, err := p.Create(ctx, nested); err == nil {
		t.Fatal("work under template")
	}
	h, err := p.Create(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy(ctx, s.InstanceID)
	i := p.instances[s.InstanceID]
	args, _, err := p.args(ctx, i, "none")
	if err != nil || i.images.QEMU != "qemu-system-x86_64" || !strings.Contains(strings.Join(args, " "), "-machine q35 -enable-kvm -cpu host") || !strings.Contains(strings.Join(args, " "), "432x864 console=ttyS0") {
		t.Fatal(args, err)
	}
	if err = p.Start(ctx, h.InstanceID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if i.cmd != nil || i.done != nil {
		t.Fatal("VM still tracked after a failed start")
	}
	if err = os.Remove(filepath.Join(s.TemplateDir, "vendor.img")); err != nil {
		t.Fatal(err)
	}
	s.InstanceID = "missing"
	if _, err := p.Create(ctx, s); err == nil || !strings.Contains(err.Error(), "vendor.img") {
		t.Fatal(err)
	}
}

// A QEMU that exits during boot reports its exit status and the end of
// qemu.log and serial.log, where the fatal lines are.
func TestOpenHarmonyStartFailure(t *testing.T) {
	cfg, s := ohosFixture(t, "Image")
	p := NewOpenHarmonyQEMUProvider(cfg)
	ctx := t.Context()
	h, err := p.Create(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy(ctx, h.InstanceID)
	t.Setenv("OHOS_QEMU_FAIL", "1")
	err = p.Start(ctx, h.InstanceID)
	if err == nil {
		t.Fatal("started")
	}
	msg := err.Error()
	for _, want := range []string{"QEMU exited before boot completed: exit status 3", "qemu.log:\n", "early line 39\nqemu-system-aarch64: -accel hvf: Error: HV_UNSUPPORTED",
		"serial.log:\nKernel panic - not syncing"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in %s", want, msg)
		}
	}
	if strings.Contains(msg, "early line 0\n") {
		t.Error("kept the start of qemu.log instead of its end", msg)
	}
	// The failed instance can start again without Destroy, on its own port.
	i := p.instances[s.InstanceID]
	if i.cmd != nil || i.reservation == nil || i.reservation.Addr().String() != h.ControlEndpoint {
		t.Fatal("failed start left the instance unusable")
	}
	t.Setenv("OHOS_QEMU_FAIL", "")
	if err = p.Start(ctx, h.InstanceID); err != nil {
		t.Fatal(err)
	}
	if hdc, err := p.HDC(h.InstanceID); err != nil || hdc.Target != h.ControlEndpoint {
		t.Fatal(hdc, err)
	}
	if err = p.Start(ctx, h.InstanceID); err == nil {
		t.Fatal("started twice")
	}
}

// A boot that does not finish names the stalled step and its last error,
// the QEMU state, a saved screen, a hint and the console tail. Reset shares it.
func TestOpenHarmonyBootDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, accel, env string
		reset            bool
		want             []string
	}{
		{"tcg", "tcg", "OHOS_NEVER", false, []string{`but bootevent.boot.completed stayed "0" within`, "boot events not reached: bootevent.appfwk.ready=false\n",
			"hint: QEMU emulates this arm64 guest with TCG", "CLIVM_OPENHARMONY_ACCEL=hvf", "CLIVM_OPENHARMONY_BOOT_TIMEOUT (now 2s)"}},
		{"no guest", "kvm", "OHOS_NO_GUEST", false, []string{"(guest TCP 55555) within", "attempts, last error: hdc tconn: exit status 1: [Fail]Connect failed: context deadline exceeded\n",
			"hint: hdcd in the guest never answered"}},
		{"reset", "kvm", "OHOS_NEVER", true, []string{"OpenHarmony boot after reset: ", `but bootevent.boot.completed stayed "0" within`, "hint: the guest runs but has not finished booting", "shell hilog"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, s := ohosFixture(t, "Image")
			cfg.Accel, cfg.BootTimeout = tc.accel, 2*time.Second
			p := NewOpenHarmonyQEMUProvider(cfg)
			ctx := t.Context()
			h, err := p.Create(ctx, s)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Destroy(ctx, h.InstanceID)
			if tc.reset {
				if err = p.Start(ctx, h.InstanceID); err != nil {
					t.Fatal(err)
				}
				t.Setenv(tc.env, "1")
				err = p.Reset(ctx, h.InstanceID, protocol.ResetDevice)
			} else {
				t.Setenv(tc.env, "1")
				err = p.Start(ctx, h.InstanceID)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			screen := filepath.Join(filepath.Dir(h.WorkDir), "diagnostics", filepath.Base(h.WorkDir)+"-boot.png")
			for _, want := range append(tc.want, "on "+h.ControlEndpoint, "QEMU: running", "screen: "+screen, "serial.log:\ninit: start service foundation") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q in %v", want, err)
				}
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

func TestPrivateHDCServer(t *testing.T) {
	cfg, s := ohosFixture(t, "Image")
	t.Setenv("OHOS_PRIVATE", "1")
	p := NewOpenHarmonyQEMUProvider(cfg)
	ctx := t.Context()
	h, err := p.Create(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy(ctx, h.InstanceID)
	if err = p.Start(ctx, h.InstanceID); err != nil {
		t.Fatal(err)
	}
	hdc, err := p.HDC(h.InstanceID)
	if err != nil || !strings.HasPrefix(hdc.Server, "127.0.0.1:") || hdc.Target != h.ControlEndpoint || hdc.Server == hdc.Target {
		t.Fatal(hdc, err)
	}
	hdc.Server = "192.168.1.1:8710"
	if _, err = hdc.Run(ctx, "shell", "date", "+%s"); err == nil {
		t.Fatal("remote server accepted")
	}
	server := p.instances[s.InstanceID].server
	if err = p.Destroy(ctx, s.InstanceID); err != nil || server.ProcessState == nil {
		t.Fatal("server not reaped", err)
	}
}

func TestDiscoverHDC(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sdk := filepath.Join(home, "sdk")
	t.Setenv("DEVECO_SDK_HOME", sdk)
	candidates := []string{filepath.Join(home, "explicit"), filepath.Join(home, "env"), filepath.Join(home, ".clivm/openharmony/toolchains/hdc"), filepath.Join(sdk, "toolchains/hdc")}
	for _, path := range candidates {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CLIVM_HDC_PATH", candidates[1])
	for n, want := range candidates {
		explicit := ""
		if n == 0 {
			explicit = want
		}
		if n == 2 {
			t.Setenv("CLIVM_HDC_PATH", "")
		}
		got, err := DiscoverHDC(explicit)
		if err != nil || got != want {
			t.Fatal(got, err)
		}
		if err := os.Remove(want); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenHarmonySnapshotFork(t *testing.T) {
	img, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip(err)
	}
	cfg, spec := ohosFixture(t, "Image")
	cfg.QEMUImg = img
	ctx := t.Context()
	p := NewOpenHarmonyQEMUProvider(cfg)
	h, err := p.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy(ctx, h.InstanceID)
	if err = p.Start(ctx, h.InstanceID); err != nil {
		t.Fatal(err)
	}
	store := snapshot.NewStore(t.TempDir())
	info, err := store.Create(ctx, protocol.SnapshotInfo{Name: "first"}, spec.TemplateDir, func(dir string) (providers.SnapshotArtifact, error) {
		return p.SaveSnapshot(ctx, h.InstanceID, dir, providers.SnapshotSaveOptions{Name: "first"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Files) != 2 || info.Files[1].BackingRel != "images/userdata.img" {
		t.Fatal(info)
	}
	log, err := os.ReadFile(os.Getenv("OHOS_QMP_LOG"))
	if err != nil || !strings.HasSuffix(string(log), "stop\nmigrate-set-capabilities\nmigrate-set-parameters\nmigrate\nquery-migrate\ncont\n") {
		t.Fatal(string(log), err)
	}
	args, err := os.ReadFile(filepath.Join(h.WorkDir, "args"))
	if err != nil || bytes.Count(args, []byte("backing.read-only=on,backing.file.locking=off")) != 2 {
		t.Fatal(string(args), err)
	}
	_, spec.CheckpointPath, err = store.Resolve("first")
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		h   *providers.InstanceHandle
		err error
	}
	results := make(chan result, 2)
	for _, id := range []string{"a", "b"} {
		s := spec
		s.InstanceID = id
		go func() { h, err := p.Create(ctx, s); results <- result{h, err} }()
	}
	for range 2 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		defer p.Destroy(ctx, got.h.InstanceID)
		backing, err := storage.QCOW2Backing(filepath.Join(got.h.WorkDir, "userdata.qcow2"))
		if err != nil || backing != filepath.Join(spec.CheckpointPath, "userdata.qcow2") {
			t.Fatal(backing, err)
		}
	}
	bundle := filepath.Join(t.TempDir(), "out.tgz")
	if _, err = store.Export(ctx, "first", bundle, false); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Import(ctx, bundle, "imported"); err != nil {
		t.Fatal(err)
	}
	_, spec.CheckpointPath, err = store.Resolve("imported")
	if err != nil {
		t.Fatal(err)
	}
	moved := spec.TemplateDir + "-moved"
	if err = os.Rename(spec.TemplateDir, moved); err != nil {
		t.Fatal(err)
	}
	spec.TemplateDir, spec.InstanceID = moved, "other-host"
	restored, err := p.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Destroy(ctx, restored.InstanceID)
	for _, name := range []string{"userdata", "updater"} {
		base, err := storage.QCOW2Backing(filepath.Join(restored.WorkDir, name+".qcow2"))
		if err != nil || filepath.Dir(base) != restored.WorkDir {
			t.Fatal(base, err)
		}
		raw, err := storage.QCOW2Backing(base)
		if err != nil || raw != filepath.Join(moved, "images", name+".img") {
			t.Fatal(raw, err)
		}
	}
	next := t.TempDir()
	if _, err = p.SaveSnapshot(ctx, restored.InstanceID, next, providers.SnapshotSaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if backing, err := storage.QCOW2Backing(filepath.Join(next, "userdata.qcow2")); err != nil || backing != "" {
		t.Fatal("snapshot refers to a private session disk", backing, err)
	}
	if err = snapshot.Verify(spec.CheckpointPath); err != nil {
		t.Fatal(err)
	}
}

func TestQEMUClockSyncAndRemeasure(t *testing.T) {
	for _, mode := range []string{"epoch", "fallback", "persistent"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("SYNC_MODE", mode)
			h, calls := clockHDC(t, `
case "$*" in
"+%s%3N")
  if [ ! -f "$0.synced" ]; then
    echo "$(( $(date +%s) - 3 ))000"
  elif [ "$SYNC_MODE" = persistent ]; then
    echo "$(( $(date +%s) + 3 ))000"
  else
    echo "$(date +%s)500"
  fi ;;
"-u -s @"*)
  if [ "$SYNC_MODE" = fallback ]; then echo 'date: invalid date'; exit 0; fi
  touch "$0.synced" ;;
"-u "*) touch "$0.synced" ;;
*) exit 2 ;;
esac`)
			p := NewOpenHarmonyQEMUProvider(OpenHarmonyQEMUConfig{VerifyGuest: func(context.Context, HDC) (bool, bool, error) {
				return true, true, nil
			}})
			p.instances["guest"] = &ohosInstance{hdc: h, cmd: &exec.Cmd{}}
			r, err := p.VerifyRestoreBarrier(t.Context(), "guest")
			pattern := `^\+%s%3N\n-u -s @[0-9]{10}\n`
			if mode == "fallback" {
				pattern += `-u [0-9]{12}\.[0-9]{2}\n`
			}
			if !regexp.MustCompile(pattern + `\+%s%3N\n$`).MatchString(calls()) {
				t.Fatalf("unexpected guest commands %q", calls())
			}
			if mode == "persistent" {
				if err == nil || !strings.Contains(r.FailureReason, "1000 ms") || r.ClockSkewMS <= 1000 || r.ClockSkewMS >= 5000 || r.NetworkResetOK {
					t.Fatal(r, err)
				}
			} else if err != nil || !r.GraphicsCanaryOK || r.ClockSkewMS < -1000 || r.ClockSkewMS > 1000 {
				t.Fatal(r, err)
			}
		})
	}
}

// The barrier swipes the lock screen away and keeps the display on until
// the guest reports both.
func TestKeepAwake(t *testing.T) {
	dir := t.TempDir()
	h := HDC{Path: filepath.Join(dir, "fake-hdc"), Target: "127.0.0.1:9020"}
	script := `#!/bin/sh
shift 3
echo "$*" >> "$0.log"
state=$(dirname "$0")
case "$*" in
"power-shell timeout -o 2147483647") touch "$state/override" ;;
"uitest uiInput swipe 180 648 180 144 2500") touch "$state/unlocked" ;;
"hidumper -s 3704 -a -all") [ -e "$state/unlocked" ] && echo " * screenLocked  		false" || echo " * screenLocked  		true" ;;
"hidumper -s 3301 -a -a") [ -e "$state/override" ] && echo "OverrideTimeout=2147483647ms" || echo "OverrideTimeout=10000ms" ;;
esac
`
	if err := os.WriteFile(h.Path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	p := NewOpenHarmonyQEMUProvider(OpenHarmonyQEMUConfig{})
	keepAwake(t.Context(), h, p.cfg.Width, p.cfg.Height)
	log, err := os.ReadFile(h.Path + ".log")
	if err != nil {
		t.Fatal(err)
	}
	want := "power-shell timeout -o 2147483647\npower-shell wakeup\nhidumper -s 3704 -a -all\nuitest uiInput swipe 180 648 180 144 2500\nhidumper -s 3704 -a -all\n" +
		"power-shell timeout -o 2147483647\npower-shell wakeup\nhidumper -s 3301 -a -a\n"
	if string(log) != want {
		t.Fatalf("%s", log)
	}
}
