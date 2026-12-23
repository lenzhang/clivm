package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"clivm/internal/protocol"
)

func TestRunCommandOutputGrandchildTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix shell")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()

	// The background process inherits stdout and keeps it open if only the
	// waiting shell is killed. Limit the sleep so a regression also terminates.
	out, err := runCommandOutput(ctx, "/bin/sh", "-c", "(echo ready; exec sleep 5) & wait")
	delay := time.Since(deadline)
	if string(out) != "ready\n" || err == nil || ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("output = %q, error = %v, context = %v", out, err, ctx.Err())
	}
	if delay > time.Second {
		t.Fatalf("command returned %v after the deadline, want within 1s", delay)
	}
}

func checkTask(t *testing.T, r TargetReport, name, status, backend string, requires ...string) {
	t.Helper()
	task, ok := r.Tasks[name]
	if !ok || task.Status != status || task.Backend != backend || !slices.Equal(task.Requires, requires) {
		t.Fatalf("%s %s = %+v, want %s via %q requiring %v", r.Target, name, task, status, backend, requires)
	}
}

func checkText(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Fatalf("missing %q in\n%s", part, text)
		}
	}
}

func mockDownloads(t *testing.T, transport archiveTransport) {
	t.Helper()
	old := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = old })
	http.DefaultClient = &http.Client{Transport: transport}
}

func TestSetupReuseHDC(t *testing.T) {
	for _, source := range []string{"CLIVM_HDC_PATH", "DEVECO_SDK_HOME", "custom directory"} {
		t.Run(source, func(t *testing.T) {
			root := host(t)
			mockDownloads(t, func(req *http.Request) (*http.Response, error) {
				t.Fatalf("unexpected download %s", req.URL)
				return nil, nil
			})
			o := SetupOptions{Target: protocol.TargetHarmonyOS, Dir: filepath.Join(root, "oh"), FromEmulatorZip: "emu.zip"}
			write(t, o.FromEmulatorZip, emulatorArchive(t))
			hdc := filepath.Join(o.Dir, "toolchains/hdc")
			switch source {
			case "CLIVM_HDC_PATH":
				hdc = filepath.Join(root, "custom/hdc")
				t.Setenv(source, hdc)
			case "DEVECO_SDK_HOME":
				sdk := filepath.Join(root, "sdk")
				t.Setenv(source, sdk)
				hdc = filepath.Join(sdk, "default/openharmony/toolchains/hdc")
			}
			// Simulate a client accepting only the long version command.
			script(t, hdc, `
[ "$1" = "-t" ] && [ "$2" = "127.0.0.1:5555" ] || exit 2
echo "$3" >> "$HOME/probes"
[ "$3" = version ]`)
			r, err := Setup(t.Context(), o)
			must(t, err)
			cfg, err := LoadHostConfig()
			must(t, err)
			if cfg.OpenHarmonyDir != o.Dir || cfg.HDCPath != hdc {
				t.Fatal(cfg)
			}
			checkText(t, r.String(), "Reuse existing HDC "+hdc)
			absent(t, filepath.Join(o.Dir, "cache"))
			d, err := Doctor(t.Context(), o.Target)
			must(t, err)
			if d.Targets[0].Found["hdc"] != hdc || readText(t, "probes") != "-v\nversion\n-v\nversion\n" {
				t.Fatal(d)
			}
			// Supplying an archive explicitly must override a working client.
			o.FromSDKArchive = "sdk.tar.gz"
			write(t, o.FromSDKArchive, sdkArchive(t))
			r, err = Setup(t.Context(), o)
			must(t, err)
			checkText(t, r.String(), "Reuse installed images", "Extract SDK toolchains only")
		})
	}
}

func TestSetupRequiresSDK(t *testing.T) {
	for _, reason := range []string{"broken client", "force", "explicit URL"} {
		t.Run(reason, func(t *testing.T) {
			root := host(t)
			hdc := filepath.Join(root, "bin/hdc")
			t.Setenv("CLIVM_HDC_PATH", hdc)
			o := SetupOptions{Target: protocol.TargetHarmonyOS, FromEmulatorZip: "emu.zip"}
			write(t, o.FromEmulatorZip, emulatorArchive(t))
			_, sdk := defaultURLs()
			switch reason {
			case "broken client":
				script(t, hdc, "exit 1")
			case "force":
				o.Force = true
				script(t, hdc, "exit 0")
			case "explicit URL":
				o.SDKURL = "https://example.invalid/override.tar.gz"
				sdk = o.SDKURL
				script(t, hdc, "exit 0")
			}
			o.DryRun = true
			r, err := Setup(t.Context(), o)
			must(t, err)
			checkText(t, r.String(), "Download "+sdk)
			absent(t, ".clivm")
		})
	}
}

func TestSetupPartialHarmonyRepair(t *testing.T) {
	root := host(t)
	must(t, SaveHostConfig(HostConfig{AndroidAVD: "keep"}))
	t.Setenv("CLIVM_HDC_PATH", filepath.Join(root, "absent"))
	o := SetupOptions{Target: protocol.TargetHarmonyOS, Dir: filepath.Join(root, "images-root"), FromEmulatorZip: "emu.zip", SDKURL: "https://example.invalid/sdk.tar.gz"}
	write(t, o.FromEmulatorZip, emulatorArchive(t))
	var requests int
	mockDownloads(t, func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.String() != o.SDKURL {
			t.Fatalf("unexpected request %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	r, err := Setup(t.Context(), o)
	if err == nil || requests != 1 {
		t.Fatalf("setup = %+v, %v (%d requests)", r, err, requests)
	}
	checkText(t, err.Error(), "403 Forbidden", "boot images", o.Dir, "hdc", "CLIVM_HDC_PATH", "DevEco Studio", "--from-sdk-archive PATH", "--sdk-url URL")
	cfg, err := LoadHostConfig()
	must(t, err)
	if cfg != (HostConfig{OpenHarmonyDir: o.Dir, AndroidAVD: "keep"}) || r.ConfigPath != os.Getenv("CLIVM_HOST_CONFIG") || !r.Saved {
		t.Fatal(cfg, r)
	}
	for _, tool := range []string{"qemu-system-aarch64", "qemu-img"} {
		script(t, "bin/"+tool, `[ "$*" = "--version" ]`)
	}
	d, err := Doctor(t.Context(), o.Target)
	must(t, err)
	h := d.Targets[0]
	if !slices.Equal(h.Missing, []string{"hdc"}) {
		t.Fatal(d)
	}
	checkTask(t, h, "boot", "ready", "openharmony-qemu")
	for _, name := range []string{"deploy", "screenshot", "interact"} {
		checkTask(t, h, name, "missing", "hdc / uitest", "hdc")
	}

	// Repair with just the SDK. The saved directory must suffice without --dir.
	must(t, os.Remove(o.FromEmulatorZip))
	t.Setenv("CLIVM_HDC_PATH", "")
	write(t, "sdk.tar.gz", sdkArchive(t))
	r, err = Setup(t.Context(), SetupOptions{Target: o.Target, FromSDKArchive: "sdk.tar.gz"})
	must(t, err)
	checkText(t, r.String(), "Reuse installed images")
	script(t, "bin/sqlite3", "exit 0")
	d, err = Doctor(t.Context(), o.Target)
	must(t, err)
	checkTask(t, d.Targets[0], "interact", "ready", "hdc / uitest")
	checkTask(t, d.Targets[0], "sqlite", "ready", "hdc / sqlite3")
}

func TestDoctorAndroidSplitSDK(t *testing.T) {
	root := host(t)
	t.Setenv("ANDROID_HOME", "")
	sdk := filepath.Join(root, "Library/Android/sdk")
	brew := filepath.Join(root, "opt/homebrew/bin")
	t.Setenv("PATH", brew)
	adb := filepath.Join(brew, "adb")
	emulator := filepath.Join(sdk, "emulator/emulator")
	script(t, adb, `[ "$*" = "-s emulator-5554 version" ]`)
	script(t, filepath.Join(sdk, "platform-tools/adb"), "exit 1")
	script(t, emulator, `[ "$*" = "-list-avds" ] && echo Phone`)
	avd := filepath.Join(root, "other/Phone.avd")
	must(t, os.MkdirAll(avd, 0700))
	write(t, ".android/avd/Phone.ini", []byte("path="+avd+"\n"))
	d, err := Doctor(t.Context(), protocol.TargetAndroid)
	must(t, err)
	a := d.Targets[0]
	if a.Status != "ready" || len(a.Missing) != 0 || a.Optional["clivm-fastui.jar"] != "not installed (fallback: adb uiautomator)" {
		t.Fatal(d)
	}
	for key, path := range map[string]string{"Android SDK": sdk, "adb": adb, "emulator": emulator, "AVD": "Phone", "AVD path": avd} {
		if a.Found[key] != path {
			t.Fatal(key, a)
		}
		checkText(t, d.String(), path)
	}
	checkText(t, d.String(), "Homebrew/PATH", "outside Android SDK", "required", "optional", "fallback: adb uiautomator", "interact:ready", "sqlite:partial", "sqlite3", "installed or running")
	for _, name := range []string{"boot", "deploy", "screenshot"} {
		checkTask(t, a, name, "ready", "emulator/adb")
	}
	checkTask(t, a, "interact", "ready", "adb uiautomator (slower; build clivm-fastui.jar for FastUI)")
	checkTask(t, a, "sqlite", "partial", "adb / sqlite3", "sqlite3")

	jar := filepath.Join(root, ".clivm/android/clivm-fastui.jar")
	write(t, jar, []byte("jar"))
	script(t, filepath.Join(brew, "sqlite3"), "exit 0")
	d, err = Doctor(t.Context(), protocol.TargetAndroid)
	must(t, err)
	if d.Targets[0].Optional["clivm-fastui.jar"] != jar {
		t.Fatal(d)
	}
	checkText(t, d.String(), jar)
	checkTask(t, d.Targets[0], "interact", "ready", "FastUI")
	checkTask(t, d.Targets[0], "sqlite", "ready", "adb / sqlite3")
}

func TestDoctorIOSInteraction(t *testing.T) {
	host(t)
	script(t, "bin/xcrun", `
[ "$*" = "simctl list devices available -j" ]
echo '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-18-0":[{"udid":"SIM","name":"CLIVM-iPhone","isAvailable":true}]}}'`)
	script(t, "bin/axe", "exit 1")
	t.Setenv("CLIVM_BAGUETTE", filepath.Join(t.TempDir(), "none")) // not the one of this computer
	d, err := Doctor(t.Context(), protocol.TargetIOS)
	must(t, err)
	ios := d.Targets[0]
	if ios.Status != "ready" || ios.Optional["axe"] == "" {
		t.Fatal(d)
	}
	for _, name := range []string{"boot", "deploy", "screenshot", "sqlite"} {
		checkTask(t, ios, name, "ready", "simctl")
	}
	checkTask(t, ios, "interact", "missing", "baguette", "baguette (brew install baguette), or a WebDriverAgent (set CLIVM_IOS_WDA_URL)")
	checkText(t, d.String(), "boot:ready", "interact:missing", "brew install baguette", "CLIVM_IOS_WDA_URL")
	data, err := json.Marshal(ios)
	must(t, err)
	checkText(t, string(data), `"tasks":`, `"interact":{"status":"missing","backend":"baguette","requires":`)
	script(t, "bin/baguette", "exit 0")
	t.Setenv("CLIVM_BAGUETTE", "")
	d, err = Doctor(t.Context(), protocol.TargetIOS)
	must(t, err)
	checkTask(t, d.Targets[0], "interact", "ready", "baguette")
	t.Setenv("CLIVM_IOS_WDA_URL", "http://127.0.0.1:8100")
	d, err = Doctor(t.Context(), protocol.TargetIOS)
	must(t, err)
	checkTask(t, d.Targets[0], "interact", "ready", "WDA")
	checkText(t, d.String(), "interact:ready")
}

func TestDoctorRejectsBrokenShims(t *testing.T) {
	root := host(t)
	t.Setenv("CLIVM_HDC_PATH", filepath.Join(root, "bin/hdc"))
	for _, tool := range []string{"hdc", "adb", "qemu-system-aarch64", "qemu-system-x86_64", "qemu-img"} {
		script(t, "bin/"+tool, "exit 1")
	}
	d, err := Doctor(t.Context(), "all")
	must(t, err)
	for _, target := range d.Targets {
		if len(target.Tasks) != 5 || target.Tasks["boot"].Status != "missing" {
			t.Fatal(target)
		}
		var broken []string
		switch target.Target {
		case protocol.TargetHarmonyOS:
			broken = []string{"hdc", "qemu-img"}
		case protocol.TargetAndroid:
			broken = []string{"adb"}
		case protocol.TargetMacOS:
			broken = []string{"qemu-system-aarch64"}
		}
		for _, key := range broken {
			if !slices.Contains(target.Missing, key) || target.Found[key] != "" {
				t.Fatal(target)
			}
		}
	}
}

func TestDoctorHarmonyDevEco(t *testing.T) {
	for _, tc := range []struct {
		name, emulatorName string
		deveco, images     bool
	}{
		{"both present", "Phone", true, true},
		{"name not configured", "", true, true},
		{"deveco missing", "Phone", false, true},
		{"images missing", "Phone", true, false},
		{"neither present", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := host(t)
			t.Setenv("CLIVM_HARMONY_EMULATOR", tc.emulatorName)
			write(t, ".Huawei/Emulator/deployed/Phone/config.ini", nil)
			t.Setenv("DEVECO_HOME", filepath.Join(root, "deveco"))
			if tc.deveco {
				script(t, "deveco/tools/emulator/Emulator", `echo ran > "$HOME/emu-ran"; exit 1`)
			}
			if tc.images {
				for _, name := range []string{"Image", "ramdisk.img", "updater.img", "system.img", "vendor.img", "userdata.img"} {
					write(t, ".clivm/openharmony/images/"+name, []byte("img"))
				}
			}
			d, err := Doctor(t.Context(), protocol.TargetHarmonyOS)
			must(t, err)
			h := d.Targets[0]
			emulator := "not installed"
			if tc.deveco {
				emulator = filepath.Join(root, "deveco/tools/emulator/Emulator")
			}
			if h.Optional["deveco-emu"] != emulator {
				t.Fatal(h.Optional)
			}
			want := "none (choose one with clivm setup"
			if tc.emulatorName != "" {
				want = "Phone (boots each time"
			}
			if !strings.HasPrefix(h.Optional["emulator name"], want) {
				t.Fatal(h.Optional)
			}
			wantImages := "no OpenHarmony QEMU images in " + filepath.Join(root, ".clivm/openharmony")
			if tc.images {
				wantImages = "OpenHarmony QEMU images at " + filepath.Join(root, ".clivm/openharmony/images")
			}
			wantDeveco := "no HarmonyOS DevEco Emulator found"
			if tc.deveco {
				wantDeveco = "HarmonyOS DevEco at " + emulator
			}
			if h.Optional["system type"] != wantImages+"; "+wantDeveco {
				t.Fatal(h.Optional)
			}
			if h.Optional["ready means"] != "the device tools are usable, not that an app is installed" {
				t.Fatal(h.Optional)
			}
			// The report only looks at files and configuration.
			absent(t, filepath.Join(root, "emu-ran"))
			checkText(t, d.String(), "system type", "emulator name", emulator, "ready means", "info")
		})
	}
}

func TestDoctorAndroidPATHOnly(t *testing.T) {
	host(t)
	t.Setenv("ANDROID_HOME", "")
	script(t, "bin/adb", `[ "$*" = "-s emulator-5554 version" ]`)
	script(t, "bin/emulator", `[ "$*" = "-list-avds" ] && echo Phone`)
	d, err := Doctor(t.Context(), protocol.TargetAndroid)
	must(t, err)
	a := d.Targets[0]
	if a.Status != "ready" || a.Optional["Android SDK"] != "not set (using PATH tools)" || a.Optional["emulator source"] != "PATH" {
		t.Fatal(d)
	}
}

func TestDoctorDesktopTasks(t *testing.T) {
	root := host(t)
	for _, name := range []string{"Disk.img", "Aux.img", "HardwareModel.bin", "MachineIdentifier.bin"} {
		write(t, ".clivm/templates/macos/"+name, []byte("template"))
	}
	d, err := Doctor(t.Context(), protocol.TargetMacOS)
	must(t, err)
	checkTask(t, d.Targets[0], "boot", "missing", "apple-vz", "clivm-vz-runner")
	// A runner from before this CLIVM, or one without the entitlement.
	script(t, "bin/clivm-vz-runner", "exit 1")
	d, err = Doctor(t.Context(), protocol.TargetMacOS)
	must(t, err)
	stale := "current clivm-vz-runner (run clivm setup --target macos)"
	checkTask(t, d.Targets[0], "boot", "missing", "apple-vz", stale)
	if !strings.Contains(d.Targets[0].Optional["clivm-vz-runner"], "older than this CLIVM") {
		t.Fatal(d.Targets[0].Optional)
	}
	script(t, "bin/clivm-vz-runner", `[ "$1" = version ] && echo '{"protocol":2,"virtualization_entitlement":false}'`)
	d, err = Doctor(t.Context(), protocol.TargetMacOS)
	must(t, err)
	if !strings.Contains(d.Targets[0].Optional["clivm-vz-runner"], "com.apple.security.virtualization") {
		t.Fatal(d.Targets[0].Optional)
	}
	script(t, "bin/clivm-vz-runner", `[ "$1" = version ] && echo '{"protocol":2,"virtualization_entitlement":true}'`)
	d, err = Doctor(t.Context(), protocol.TargetMacOS)
	must(t, err)
	checkTask(t, d.Targets[0], "boot", "ready", "apple-vz")
	// The helper must be in the template; one on the host does not count.
	script(t, "bin/clivm-macos-helper", "exit 1")
	d, err = Doctor(t.Context(), protocol.TargetMacOS)
	must(t, err)
	inGuest := "guest helper in the template (clivm template prepare --target macos)"
	checkTask(t, d.Targets[0], "interact", "partial", "clivm-macos-helper", inGuest)
	if !strings.Contains(d.Targets[0].Setup, "clivm template prepare --target macos --source ") {
		t.Fatal(d.Targets[0].Setup)
	}
	write(t, ".clivm/templates/macos/clivm-prepared.json", []byte(`{"user":"clivm","helper_version":"0.3.0","os_version":"27.3","os_build":"26C62","verified":true,"prepared_at":"2026-12-20T00:00:00Z"}`))
	d, err = Doctor(t.Context(), protocol.TargetMacOS)
	must(t, err)
	for _, name := range []string{"deploy", "screenshot", "interact", "sqlite"} {
		checkTask(t, d.Targets[0], name, "ready", "clivm-macos-helper")
	}
	if note := d.Targets[0].Optional["guest helper"]; !strings.Contains(note, "helper 0.3.0") || !strings.Contains(note, "macOS 27.3 (26C62)") {
		t.Fatal(note)
	}

	write(t, ".clivm/templates/windows/disk.qcow2", []byte("disk"))
	fw := filepath.Join(root, "test.fd")
	t.Setenv("CLIVM_WIN_FIRMWARE", fw)
	for _, bin := range []string{"qemu-system-aarch64", "qemu-img"} {
		script(t, "bin/"+bin, `[ "$*" = "--version" ]`)
	}
	d, err = Doctor(t.Context(), protocol.TargetWindows)
	must(t, err)
	checkTask(t, d.Targets[0], "boot", "missing", "QEMU / swtpm", "swtpm", "UEFI firmware")
	script(t, "bin/swtpm", "exit 1")
	write(t, fw, []byte("firmware"))
	d, err = Doctor(t.Context(), protocol.TargetWindows)
	must(t, err)
	checkTask(t, d.Targets[0], "boot", "ready", "QEMU / swtpm")
	for _, name := range []string{"screenshot", "interact"} {
		checkTask(t, d.Targets[0], name, "partial", "ClivmWinHelper", "interactive guest helper (ClivmWinHelper.exe)")
	}
	for _, name := range []string{"deploy", "sqlite"} {
		checkTask(t, d.Targets[0], name, "missing", "windows-uia", "unsupported by Windows adapter")
	}
	// Template problems and device choices are visible before the first boot.
	win := d.Targets[0]
	if !strings.Contains(win.Optional["display"], "ramfb") || !strings.Contains(win.Optional["disk bus"], "viostor") || win.Optional["template boot entry"] != "" {
		t.Fatal(win.Optional)
	}
	write(t, ".clivm/templates/windows/uefi_nvram.fd", make([]byte, 64))
	t.Setenv("CLIVM_QEMU_RESOLUTION", "1920x1080")
	t.Setenv("CLIVM_QEMU_DISK_BUS", "nvme")
	d, err = Doctor(t.Context(), protocol.TargetWindows)
	must(t, err)
	win = d.Targets[0]
	if !strings.Contains(win.Optional["template boot entry"], "Windows Boot Manager") || win.Optional["display"] != "virtio-gpu-pci 1920x1080: needs the virtio-win viogpudo driver in the guest" ||
		!strings.HasPrefix(win.Optional["disk bus"], "nvme") || !regexp.MustCompile(`warning +template boot entry`).MatchString(d.String()) {
		t.Fatal(win.Optional, d)
	}
	if !strings.Contains(win.Setup, "clivm template prepare --target windows") {
		t.Fatal(win.Setup)
	}
	// How plain clivm up starts the guest.
	fast := func(want string) {
		t.Helper()
		d, err := Doctor(t.Context(), protocol.TargetWindows)
		must(t, err)
		if got := d.Targets[0].Optional["fast start"]; !strings.HasPrefix(got, want) || !strings.Contains(got, "clivm") || !regexp.MustCompile(`info +fast start`).MatchString(d.String()) {
			t.Fatal(got, d)
		}
	}
	fast("off: ")
	t.Setenv("CLIVM_SNAPSHOT_DIR", filepath.Join(root, "snapshots"))
	cfg, err := LoadHostConfig()
	must(t, err)
	cfg.WindowsFastStart = "ready"
	must(t, SaveHostConfig(cfg))
	fast("not usable, so clivm up boots the template: ")
	template := filepath.Join(root, ".clivm/templates/windows")
	st, err := os.Stat(filepath.Join(template, "disk.qcow2"))
	must(t, err)
	stamp := sha256.Sum256(fmt.Appendf(nil, "disk.qcow2\x00%d\x00%d\x00", st.Size(), st.ModTime().UnixNano()))
	digest := strings.Repeat("0", 64)
	write(t, filepath.Join(root, "snapshots/ready/snapshot.json"), fmt.Appendf(nil, `{"version":1,"name":"ready","target":"windows","provider":"qemu-hvf-win","size_bytes":4,"files":[{"path":"disk.qcow2","size_bytes":4,"sha256":%q,"backing_rel":"disk.qcow2"}],"metadata":{"template_stamp":"%x"},"created_at":"2026-12-23T08:00:00Z"}`, digest, stamp))
	write(t, filepath.Join(root, "snapshots/ready/disk.qcow2"), []byte("disk"))
	fast("on: clivm up continues a guest booted on 2026-12-23")
	write(t, ".clivm/templates/windows/disk.qcow2", []byte("another disk"))
	fast("not usable, so clivm up boots the template: the template has changed since")

	// A template from clivm template prepare records its helper.
	write(t, ".clivm/templates/windows/clivm-prepared.json", []byte(`{"prepared_at":"2026-12-20T08:00:00Z","guest":{"app_id":"com.demo"},"verified":true}`))
	d, err = Doctor(t.Context(), protocol.TargetWindows)
	must(t, err)
	win = d.Targets[0]
	for _, name := range []string{"screenshot", "interact"} {
		checkTask(t, win, name, "ready", "ClivmWinHelper")
	}
	if win.Optional["guest helper"] != "installed by clivm template prepare on 2026-12-20 for com.demo" || strings.Contains(win.Setup, "template prepare") {
		t.Fatal(win.Optional, win.Setup)
	}
}

func TestSetupDevEco(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires executable scripts")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(home, "host.json"))
	t.Setenv("DEVECO_HOME", filepath.Join(home, "deveco"))
	t.Setenv("DEVECO_SDK_HOME", "")
	t.Setenv("CLIVM_HARMONY_EMULATOR", "")
	write := func(path string) string {
		path = filepath.Join(home, path)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0700), os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0700)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("deveco/tools/emulator/Emulator")
	write("deveco/sdk/default/openharmony/toolchains/hdc")
	setup := func(o SetupOptions) (SetupReport, error) {
		o.Target, o.DevEco = protocol.TargetHarmonyOS, "My Phone"
		return Setup(t.Context(), o)
	}
	if _, err := setup(SetupOptions{DryRun: true}); err == nil || !strings.Contains(err.Error(), "Device Manager") {
		t.Fatal(err)
	}
	write(".Huawei/Emulator/deployed/My Phone/config.ini")
	r, err := setup(SetupOptions{DryRun: true})
	prepared := filepath.Join(home, ".clivm", "deveco", "My Phone")
	if err != nil || !strings.Contains(r.String(), "Would prepare "+prepared) || r.Saved {
		t.Fatal(r, err)
	}
	if _, err := setup(SetupOptions{SDKURL: "https://example.com"}); err == nil {
		t.Fatal("took options of OpenHarmony")
	}

	// Prepared before.
	memory := write(".clivm/deveco/My Phone/ram.bin")
	if err := os.Truncate(memory, 1<<30); err != nil {
		t.Fatal(err)
	}
	if r, err = setup(SetupOptions{}); err != nil || !r.Saved {
		t.Fatal(r, err)
	}
	cfg, err := LoadHostConfig()
	if err != nil || cfg.DevEcoDevice != "My Phone" || cfg.DevEcoDir != prepared || cfg.OpenHarmonyDir != "" {
		t.Fatalf("%+v, %v", cfg, err)
	}
	t.Setenv("CLIVM_HARMONY_EMULATOR", "Tablet")
	if cfg = cfg.Effective(); cfg.DevEcoDevice != "Tablet" || cfg.DevEcoDir != "" {
		t.Fatalf("another device with the directory of the first: %+v", cfg)
	}
}
