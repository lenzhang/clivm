package bootstrap

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/template"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func host(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	for _, key := range []string{"CLIVM_HOST_CONFIG", "CLIVM_OPENHARMONY_DIR", "CLIVM_HDC_PATH", "CLIVM_ANDROID_AVD", "CLIVM_ANDROID_FASTUI_JAR", "CLIVM_IOS_TEMPLATE_UDID", "CLIVM_QEMU_FIRMWARE", "CLIVM_WIN_FIRMWARE", "CLIVM_WINDOWS_TEMPLATE_DIR", "CLIVM_MACOS_TEMPLATE_DIR", "CLIVM_QEMU_TEMPLATE_DIR", "CLIVM_UNIXNU_TEMPLATE_DIR", "CLIVM_TEMPLATE_DIR", "ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", root)
	t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(root, ".clivm/host.json"))
	t.Setenv("ANDROID_HOME", root)
	for _, key := range []string{"ANDROID_AVD_HOME", "ANDROID_USER_HOME", "ANDROID_EMULATOR_HOME", "ANDROID_SDK_HOME", "JAVA_HOME", "CLIVM_IOS_WDA_URL", "DEVECO_SDK_HOME"} {
		t.Setenv(key, "")
	}
	t.Setenv("PATH", filepath.Join(root, "bin"))
	return root
}

func write(t *testing.T, name string, b []byte) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(name), 0700))
	must(t, os.WriteFile(name, b, 0700))
}

func TestHostConfig(t *testing.T) {
	root := host(t)
	t.Setenv("CLIVM_HOST_CONFIG", "")
	cfg, err := LoadHostConfig()
	must(t, err)
	if cfg != (HostConfig{}) {
		t.Fatal(cfg)
	}
	for _, file := range []string{filepath.Join(root, ".clivm/host.json"), filepath.Join(root, "config/host.json")} {
		cfg := HostConfig{OpenHarmonyDir: root, AndroidAVD: "phone"}
		must(t, SaveHostConfig(cfg))
		st, err := os.Stat(file)
		must(t, err)
		if st.Mode().Perm() != 0600 {
			t.Fatal(st.Mode())
		}
		cfg.IOSTemplateUDID = "sim"
		must(t, SaveHostConfig(cfg))
		got, err := LoadHostConfig()
		must(t, err)
		if got != cfg {
			t.Fatal(got)
		}
		list, err := os.ReadDir(filepath.Dir(file))
		must(t, err)
		if len(list) != 1 {
			t.Fatal(list)
		}
		t.Setenv("CLIVM_HOST_CONFIG", filepath.Join(root, "config/host.json"))
	}
	t.Setenv("CLIVM_ANDROID_AVD", "override")
	if cfg.Effective().AndroidAVD != "override" {
		t.Fatal("env precedence")
	}
	write(t, os.Getenv("CLIVM_HOST_CONFIG"), []byte("{"))
	if _, err := LoadHostConfig(); err == nil {
		t.Fatal("malformed host config")
	}
}

func makeZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, body := range entries {
		w, err := z.Create(name)
		must(t, err)
		_, err = w.Write([]byte(body))
		must(t, err)
	}
	must(t, z.Close())
	return b.Bytes()
}

func sdkArchive(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tr := tar.NewWriter(gz)
	add := func(name string, data []byte) {
		must(t, tr.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}))
		_, err := tr.Write(data)
		must(t, err)
	}
	add("irrelevant/docs.zip", bytes.Repeat([]byte{0}, 1<<20))
	if runtime.GOOS != "windows" {
		add("sdk/windows/toolchains-windows-x86_64-1.zip", []byte("wrong platform"))
	}
	add("sdk/packages/ohos-sdk/"+runtime.GOOS+"/toolchains-"+runtime.GOOS+"-"+runtime.GOARCH+"-1.zip", makeZip(t, map[string]string{
		"toolchains/hdc": "#!/bin/sh\nexit 0", "toolchains/lib/hap-sign-tool.jar": "jar", "toolchains/libusb_shared.dylib": "usb",
		"toolchains/other": "skip", "toolchains/lib/dep": "lib",
	}))
	must(t, tr.Close())
	must(t, gz.Close())
	return b.Bytes()
}

func emulatorArchive(t *testing.T) []byte {
	return makeZip(t, map[string]string{
		"images/Image": "kernel", "images/ramdisk.img": "ramdisk", "images/updater.img": "updater", "images/system.img": "system",
		"images/vendor.img": "vendor", "images/userdata.img": strings.Repeat("\x00", 256<<10), "images/run.sh": "skip",
	})
}

func TestInteractiveDaemonSetting(t *testing.T) {
	host(t)
	t.Setenv("CLIVM_HOST_CONFIG", "")
	for _, on := range []bool{true, false} {
		r, err := Setup(t.Context(), SetupOptions{InteractiveDaemon: &on})
		if runtime.GOOS != "darwin" && on {
			if err == nil {
				t.Fatal("accepted without launchd")
			}
			continue
		}
		must(t, err)
		// It must not set up the targets as a side effect.
		if want := runtime.GOOS == "darwin"; r.Saved != want || want && len(r.Steps) != 1 {
			t.Fatalf("%+v", r)
		}
		cfg, err := LoadHostConfig()
		must(t, err)
		if cfg != (HostConfig{InteractiveDaemon: on}) {
			t.Fatalf("%+v", cfg)
		}
	}
	low := DoctorReport{Priority: "low"}.String()
	if normal := (DoctorReport{Priority: "normal"}).String(); !strings.Contains(low, "--interactive-daemon") || strings.Contains(normal, "priority") {
		t.Fatal(low, normal)
	}
}

func TestSetupAndDoctorOffline(t *testing.T) {
	root := host(t)
	ctx := t.Context()
	t.Setenv("CLIVM_HDC_PATH", filepath.Join(root, "absent"))
	o := SetupOptions{Target: protocol.TargetHarmonyOS, Dir: filepath.Join(root, "local"), DryRun: true}
	r, err := Setup(ctx, o)
	must(t, err)
	if !strings.Contains(r.String(), "oniro_emulator") || !strings.Contains(r.String(), "20260829.tar.gz") {
		t.Fatal(r)
	}
	if _, err := os.Stat(o.Dir); !os.IsNotExist(err) {
		t.Fatal("dry run wrote files")
	}
	t.Setenv("CLIVM_HDC_PATH", "")
	o.DryRun = false
	o.FromSDKArchive = filepath.Join(root, "sdk.tar.gz")
	write(t, o.FromSDKArchive, sdkArchive(t))
	emu, _ := defaultURLs()
	write(t, filepath.Join(o.Dir, "cache", filepath.Base(emu)), emulatorArchive(t))
	must(t, SaveHostConfig(HostConfig{AndroidAVD: "keep"}))
	r, err = Setup(ctx, o)
	must(t, err)
	if !strings.Contains(r.String(), "Reuse") || strings.Contains(r.String(), "Download") {
		t.Fatal(r)
	}
	cfg, err := LoadHostConfig()
	must(t, err)
	if cfg.AndroidAVD != "keep" || cfg.OpenHarmonyDir != o.Dir || cfg.HDCPath != filepath.Join(o.Dir, "toolchains/hdc") {
		t.Fatal(cfg)
	}
	st, err := os.Stat(cfg.HDCPath)
	must(t, err)
	if st.Mode().Perm() != 0755 {
		t.Fatal(st.Mode())
	}
	st, err = os.Stat(filepath.Join(o.Dir, "images/userdata.img"))
	must(t, err)
	if st.Size() != 256<<10 {
		t.Fatal(st.Size())
	}
	for _, name := range []string{"toolchains/lib/hap-sign-tool.jar", "toolchains/lib/dep", "toolchains/libusb_shared.dylib"} {
		if file(filepath.Join(o.Dir, name)) == "" {
			t.Fatal(name)
		}
	}
	for _, name := range []string{"toolchains/other", "irrelevant/docs.zip", "images/run.sh"} {
		if file(filepath.Join(o.Dir, name)) != "" {
			t.Fatal(name)
		}
	}
	for _, name := range []string{"qemu-system-aarch64", "qemu-img"} {
		script(t, "bin/"+name, `[ "$*" = "--version" ]`)
	}
	report, err := Doctor(ctx, o.Target)
	must(t, err)
	if len(report.Targets) != 1 || report.Targets[0].Status != "ready" || report.Targets[0].Optional["deveco-emu"] == "" {
		t.Fatal(report)
	}
	kernel := filepath.Join(o.Dir, "images/Image")
	write(t, kernel, []byte("installed"))
	o.FromEmulatorZip = filepath.Join(root, "local.zip")
	_, err = Setup(ctx, o)
	must(t, err)
	if b, _ := os.ReadFile(kernel); string(b) != "installed" {
		t.Fatal("extracted again")
	}
	o.Force = true
	write(t, o.FromEmulatorZip, emulatorArchive(t))
	_, err = Setup(ctx, o)
	must(t, err)
	if b, _ := os.ReadFile(kernel); string(b) != "kernel" {
		t.Fatal("force ignored")
	}
	must(t, os.Remove(kernel))
	report, err = Doctor(ctx, o.Target)
	must(t, err)
	if report.Targets[0].Status != "missing" || !strings.Contains(report.String(), "clivm setup --target harmonyos") {
		t.Fatal(report)
	}
}

func TestOfflineDiscovery(t *testing.T) {
	root := host(t)
	t.Setenv("CLIVM_HDC_PATH", filepath.Join(root, "absent"))
	script(t, "bin/adb", `[ "$*" = "-s emulator-5554 version" ]`)
	for _, name := range []string{"qemu-img", "qemu-system-aarch64", "swtpm", "clivm-fastui.jar", "ffmpeg"} {
		script(t, "bin/"+name, `[ "$*" = "--version" ]`)
	}
	write(t, "bin/emulator", []byte("#!/bin/sh\n[ \"$1\" = -list-avds ] || exit 1\necho Phone"))
	write(t, "bin/xcrun", []byte(`#!/bin/sh
[ "$1 $2 $3 $4" = "simctl list devices available" ] || exit 1
echo '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-18-0":[{"name":"CLIVM-iPhone","udid":"SIM","isAvailable":true}]}}'
`))
	t.Setenv("CLIVM_TEMPLATE_DIR", filepath.Join(root, "nas"))
	for _, name := range []string{"windows/disk.raw", "windows/edk2-aarch64-code.fd", "unixnu/edk2.fd", "unixnu/boot.img", "unixnu/systemos.img", "unixnu/data-store.img"} {
		write(t, "nas/"+name, []byte("template"))
	}
	r, err := Doctor(t.Context(), "")
	must(t, err)
	if len(r.Targets) != 5 || r.FFmpeg == "" {
		t.Fatal(r)
	}
	for _, target := range r.Targets[1:] {
		if target.Status != "ready" {
			t.Fatal(target)
		}
		_, err = Setup(t.Context(), SetupOptions{Target: target.Target})
		must(t, err)
	}
	cfg, err := LoadHostConfig()
	must(t, err)
	if cfg.IOSTemplateUDID != "SIM" || cfg.AndroidAVD != "Phone" || cfg.AndroidFastUIJar == "" || cfg.WindowsTemplate == "" || cfg.MacOSTemplate == "" {
		t.Fatal(cfg)
	}
	if _, err = Doctor(t.Context(), "other"); err == nil {
		t.Fatal("invalid target")
	}
}

func TestRejectInvalidArchives(t *testing.T) {
	root := host(t)
	src := filepath.Join(root, "bad.zip")
	for _, name := range []string{"../Image", "images/Image"} {
		write(t, src, makeZip(t, map[string]string{name: "bad"}))
		_, err := Setup(t.Context(), SetupOptions{Target: protocol.TargetHarmonyOS, FromEmulatorZip: src, FromSDKArchive: "missing"})
		if err == nil {
			t.Fatal("bad archive")
		}
		if file(filepath.Join(root, ".clivm/host.json"), filepath.Join(root, ".clivm/openharmony/images/Image")) != "" {
			t.Fatal("partial install")
		}
	}
}

func script(t *testing.T, path, body string) {
	t.Helper()
	write(t, path, []byte("#!/bin/sh\nset -eu\n"+body+"\n"))
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	must(t, err)
	return string(data)
}

func absent(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("%s unexpectedly exists or stat failed: %v", p, err)
		}
	}
}

type archiveTransport func(*http.Request) (*http.Response, error)

func (f archiveTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDownloadOptIn(t *testing.T) {
	root := host(t)
	t.Setenv("CLIVM_HDC_PATH", filepath.Join(root, "absent"))
	emu, sdk := defaultURLs()
	archives := map[string][]byte{emu: emulatorArchive(t), sdk: sdkArchive(t)}
	mockDownloads(t, func(req *http.Request) (*http.Response, error) {
		data, ok := archives[req.URL.String()]
		if !ok {
			t.Fatalf("unexpected request %v", req.URL)
		}
		delete(archives, req.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	for _, o := range []SetupOptions{{}, {Target: "all", Download: true, DryRun: true}} {
		_, err := Setup(t.Context(), o)
		must(t, err)
		if len(archives) != 2 {
			t.Fatal("unexpected download", o)
		}
	}
	_, err := Setup(t.Context(), SetupOptions{Target: "all", Download: true})
	must(t, err)
	cfg, err := LoadHostConfig()
	must(t, err)
	if len(archives) != 0 || file(cfg.HDCPath) == "" {
		t.Fatal(cfg)
	}
}

func TestAllLocalAndCached(t *testing.T) {
	root := host(t)
	t.Setenv("CLIVM_HDC_PATH", filepath.Join(root, "absent"))
	script(t, "bin/emulator", `[ "$*" = "-list-avds" ] && echo Existing`)
	write(t, ".clivm/android/clivm-fastui.jar", []byte("jar"))
	write(t, ".clivm/templates/win11-arm64/disk.raw", []byte("disk"))
	write(t, ".clivm/templates/win11-arm64/edk2-aarch64-code.fd", []byte("efi"))
	r, err := Setup(t.Context(), SetupOptions{})
	must(t, err)
	if r.Target != "all" || strings.Contains(r.String(), "Download http") || !strings.Contains(r.String(), "download skipped") {
		t.Fatal(r)
	}
	absent(t, ".clivm/openharmony")
	cfg, err := LoadHostConfig()
	must(t, err)
	if cfg.AndroidAVD != "Existing" || cfg.AndroidFastUIJar == "" || cfg.WindowsTemplate == "" || cfg.WindowsFirmware == "" || cfg.OpenHarmonyDir != "" {
		t.Fatal(cfg)
	}
	r, err = Setup(t.Context(), SetupOptions{Target: "all", Download: true, DryRun: true})
	must(t, err)
	if strings.Count(r.String(), "Download https://") != 2 {
		t.Fatal(r)
	}
	absent(t, ".clivm/openharmony")
	emu, sdk := defaultURLs()
	cache := filepath.Join(root, ".clivm/openharmony/cache")
	write(t, filepath.Join(cache, filepath.Base(emu)), emulatorArchive(t))
	write(t, filepath.Join(cache, filepath.Base(sdk)), sdkArchive(t))
	r, err = Setup(t.Context(), SetupOptions{Target: "all"})
	must(t, err)
	got, err := LoadHostConfig()
	must(t, err)
	if got.AndroidAVD != cfg.AndroidAVD || got.WindowsTemplate != cfg.WindowsTemplate || file(got.HDCPath) == "" || strings.Contains(r.String(), "Download") {
		t.Fatal(r, got)
	}
}

func TestAndroidProvisioning(t *testing.T) {
	for _, offline := range []bool{true, false} {
		name := "download"
		if offline {
			name = "offline"
		}
		t.Run(name, func(t *testing.T) {
			root := host(t)
			t.Setenv("ANDROID_HOME", "")
			sdk := filepath.Join(root, "Android/Sdk")
			abi := "x86_64"
			if runtime.GOARCH == "arm64" {
				abi = "arm64-v8a"
			}
			pkg := "system-images;android-35;google_apis;" + abi
			if offline {
				pkg = "system-images;android-34;default;" + abi
				write(t, filepath.Join(sdk, strings.ReplaceAll(pkg, ";", "/"), "system.img"), []byte("base"))
			}
			write(t, filepath.Join(sdk, "platforms/android-35/android.jar"), []byte("sdk"))
			script(t, filepath.Join(sdk, "emulator/emulator"), `[ "$*" = "-list-avds" ]`)
			script(t, filepath.Join(sdk, "platform-tools/adb"), `echo unexpected > "$HOME/adb-called"; exit 1`)
			script(t, filepath.Join(sdk, "cmdline-tools/latest/bin/avdmanager"), `
read -r answer
[ "$answer" = no ]
[ "$ANDROID_HOME" = "$HOME/Android/Sdk" ]
echo "$*" >> "$HOME/created"`)
			script(t, "bin/sdkmanager", `echo "$*" >> "$HOME/downloaded"`)
			script(t, "bin/javac", "exit 0")
			script(t, "native/android-fastui/build.sh", `
[ "$1" = "--out" ]
[ "$ANDROID_SDK_ROOT" = "$HOME/Android/Sdk" ]
printf jar > "$2"`)
			o := SetupOptions{Target: protocol.TargetAndroid, DryRun: true}
			r, err := Setup(t.Context(), o)
			must(t, err)
			if !strings.Contains(r.String(), pkg) || !strings.Contains(r.String(), "Build FastUI") {
				t.Fatal(r)
			}
			absent(t, "created", "downloaded", ".clivm")
			if !offline {
				_, err = Setup(t.Context(), SetupOptions{})
				must(t, err)
				absent(t, "created", "downloaded")
			}
			o.DryRun = false
			_, err = Setup(t.Context(), o)
			must(t, err)
			if offline {
				absent(t, "downloaded")
			} else if !strings.Contains(readText(t, "downloaded"), pkg) {
				t.Fatal("missing download")
			}
			if got := readText(t, "created"); got != "create avd -n clivm_api35 -k "+pkg+" --device pixel_6 --force\n" {
				t.Fatal(got)
			}
			cfg, err := LoadHostConfig()
			must(t, err)
			if cfg.AndroidAVD != "clivm_api35" || cfg.AndroidFastUIJar != filepath.Join(root, ".clivm/android/clivm-fastui.jar") || readText(t, cfg.AndroidFastUIJar) != "jar" {
				t.Fatal(cfg)
			}
			script(t, "native/android-fastui/build.sh", "exit 1")
			o.AVD = "Provided"
			_, err = Setup(t.Context(), o)
			must(t, err)
			cfg, err = LoadHostConfig()
			must(t, err)
			if cfg.AndroidAVD != "Provided" || strings.Count(readText(t, "created"), "create avd") != 1 {
				t.Fatal(cfg)
			}
			absent(t, "adb-called")
		})
	}
}

func TestAndroidAvoidOverwrite(t *testing.T) {
	host(t)
	script(t, "bin/avdmanager", "echo unsafe > created")
	script(t, "bin/sdkmanager", "echo unsafe > downloaded")
	script(t, "bin/emulator", "exit 1")
	o := SetupOptions{Target: protocol.TargetAndroid}
	_, err := Setup(t.Context(), o)
	must(t, err)
	script(t, "bin/emulator", "exit 0")
	write(t, ".android/avd/clivm_api35.ini", []byte("keep"))
	if _, err = Setup(t.Context(), o); err == nil {
		t.Fatal("overwriting unlisted AVD")
	}
	o.AVD = "../invalid"
	if _, err = Setup(t.Context(), o); err == nil {
		t.Fatal("unsafe AVD name")
	}
	absent(t, "created", "downloaded", os.Getenv("CLIVM_HOST_CONFIG"))
}

func TestSimulatorCreation(t *testing.T) {
	host(t)
	script(t, "bin/xcrun", `
case "$*" in
"simctl list devices available -j") echo '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-17-0":[{"udid":"PERSONAL","name":"iPhone 15","isAvailable":true}]}}' ;;
"simctl list runtimes -j") echo '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.tvOS-18-0","isAvailable":true},{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-19-0","isAvailable":false},{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-18-0","isAvailable":true}]}' ;;
"simctl list devicetypes -j") echo '{"devicetypes":[{"identifier":"com.apple.CoreSimulator.SimDeviceType.iPad-Pro"},{"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-16"}]}' ;;
"simctl create CLIVM-iPhone com.apple.CoreSimulator.SimDeviceType.iPhone-16 com.apple.CoreSimulator.SimRuntime.iOS-18-0") echo created >> "$HOME/created"; echo NEW ;;
*) echo "$*" > unexpected; exit 1 ;;
esac`)
	d, err := Doctor(t.Context(), protocol.TargetIOS)
	must(t, err)
	if d.Targets[0].Status == "ready" {
		t.Fatal("selected a personal device")
	}
	o := SetupOptions{Target: protocol.TargetIOS, DryRun: true}
	r, err := Setup(t.Context(), o)
	must(t, err)
	absent(t, "created", "unexpected", os.Getenv("CLIVM_HOST_CONFIG"))
	if runtime.GOOS == "darwin" {
		if !strings.Contains(r.String(), "CLIVM-iPhone") {
			t.Fatal(r)
		}
		o.DryRun = false
		_, err = Setup(t.Context(), o)
		must(t, err)
		cfg, err := LoadHostConfig()
		must(t, err)
		if cfg.IOSTemplateUDID != "NEW" {
			t.Fatal(cfg)
		}
	} else {
		var cfg HostConfig
		r.DryRun = false
		must(t, r.createSimulator(t.Context(), &cfg))
		if cfg.IOSTemplateUDID != "NEW" {
			t.Fatal(cfg)
		}
	}
	absent(t, "unexpected")
	if readText(t, "created") != "created\n" {
		t.Fatal("unexpected simulator creations")
	}
	script(t, "bin/xcrun", `echo '{"runtimes":[]}'`)
	r = SetupReport{}
	must(t, r.createSimulator(t.Context(), &HostConfig{}))
	if !strings.Contains(r.String(), "Run: xcodebuild -downloadPlatform iOS, then rerun clivm setup --target ios") {
		t.Fatal(r)
	}
}

func TestSimulatorSelection(t *testing.T) {
	host(t)
	script(t, "bin/xcrun", `
[ "$*" = "simctl list devices available -j" ]
echo '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-18-0":[{"udid":"OTHER","name":"iPhone","isAvailable":true},{"udid":"NAMED","name":"CLIVM-iPhone","isAvailable":true},{"udid":"CONFIG","name":"Other","isAvailable":true},{"udid":"BAD","name":"CLIVM-iPhone","isAvailable":false}]}}'`)
	for configured, want := range map[string]string{"": "NAMED", "CONFIG": "CONFIG", "BAD": "NAMED"} {
		must(t, SaveHostConfig(HostConfig{IOSTemplateUDID: configured}))
		_, err := Setup(t.Context(), SetupOptions{Target: protocol.TargetIOS})
		must(t, err)
		cfg, err := LoadHostConfig()
		must(t, err)
		if cfg.IOSTemplateUDID != want {
			t.Fatal(cfg)
		}
	}
}

func TestMacHelpers(t *testing.T) {
	host(t)
	for _, p := range []string{"macos-helper/Package.swift", "macos-vz-runner/Package.swift", "macos-vz-runner/clivm-vz.entitlements"} {
		write(t, "native/"+p, []byte("fixture"))
	}
	script(t, "bin/swift", `
[ "$1 $2 $4 $5 $6" = "build --package-path -c release --product" ]
echo "$7" >> built
/bin/mkdir -p "$3/.build/release"
printf product > "$3/.build/release/$7"
/bin/chmod 700 "$3/.build/release/$7"`)
	script(t, "bin/codesign", `
[ "$1 $2 $3 $4 $5" = "--force --sign - --entitlements native/macos-vz-runner/clivm-vz.entitlements" ]
printf signed >> "$6"`)
	r := SetupReport{DryRun: true}
	must(t, r.buildMacTools(t.Context(), guestTools...))
	absent(t, "built", ".clivm/bin", "bin/clivm-vz-runner")
	r.DryRun = false
	if runtime.GOOS == "darwin" {
		_, err := Setup(t.Context(), SetupOptions{Target: protocol.TargetMacOS})
		must(t, err)
	} else {
		must(t, r.buildMacTools(t.Context(), guestTools...))
	}
	must(t, r.buildMacTools(t.Context(), guestTools...))
	if readText(t, "built") != "clivm-macos-helper\nclivm-vz-runner\n" {
		t.Fatal("unexpected rebuild")
	}
	// A changed source rebuilds only its own tool.
	write(t, "native/macos-vz-runner/Sources/clivm-vz-runner/main.swift", []byte("changed"))
	future := time.Now().Add(time.Minute)
	must(t, os.Chtimes("native/macos-vz-runner/Sources/clivm-vz-runner/main.swift", future, future))
	must(t, r.buildMacTools(t.Context(), guestTools...))
	if readText(t, "built") != "clivm-macos-helper\nclivm-vz-runner\nclivm-vz-runner\n" {
		t.Fatal(readText(t, "built"))
	}
	for _, dir := range []string{"bin/", ".clivm/bin/"} {
		if readText(t, dir+"clivm-vz-runner") != "productsigned" || readText(t, dir+"clivm-macos-helper") != "product" {
			t.Fatal(dir)
		}
	}
}

func TestShareEncoderIsOptional(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	host(t)
	var r SetupReport
	r.buildShareEncoder(t.Context())
	if len(r.Steps) != 0 {
		t.Fatal("outside a checkout there is nothing to build", r.Steps)
	}
	write(t, "native/macos-encoder/Package.swift", []byte("fixture"))
	script(t, "bin/swift", "exit 1")
	r.buildShareEncoder(t.Context())
	if !strings.Contains(strings.Join(r.Steps, "\n"), "software compression") {
		t.Fatal(r.Steps)
	}
	script(t, "bin/swift", `
/bin/mkdir -p "$3/.build/release"
printf product > "$3/.build/release/$7"
/bin/chmod 700 "$3/.build/release/$7"`)
	r.buildShareEncoder(t.Context())
	if readText(t, "bin/clivm-macos-encoder") != "product" || readText(t, ".clivm/bin/clivm-macos-encoder") != "product" {
		t.Fatal(r.Steps)
	}
}

func TestWindowsFirmware(t *testing.T) {
	root := host(t)
	for _, tool := range []string{"qemu-system-x86_64", "qemu-img", "swtpm"} {
		script(t, "bin/"+tool, `[ "$*" = "--version" ]`)
	}
	fw := filepath.Join(root, "share/qemu/OVMF_CODE.fd")
	write(t, fw, []byte("fw"))
	write(t, ".clivm/templates/windows/disk.qcow2", []byte("disk"))
	_, err := Setup(t.Context(), SetupOptions{Target: protocol.TargetWindows})
	must(t, err)
	cfg, err := LoadHostConfig()
	must(t, err)
	if cfg.WindowsFirmware != fw || cfg.WindowsTemplate != filepath.Join(root, ".clivm/templates/windows") {
		t.Fatal(cfg)
	}
	d, err := Doctor(t.Context(), protocol.TargetWindows)
	must(t, err)
	if d.Targets[0].Status != "ready" || d.Targets[0].Found["qemu-system-x86_64"] == "" {
		t.Fatal(d)
	}
	t.Setenv("CLIVM_WIN_FIRMWARE", "win")
	if cfg.Effective().WindowsFirmware != "win" {
		t.Fatal("win override")
	}
	t.Setenv("CLIVM_QEMU_FIRMWARE", "qemu")
	if cfg.Effective().WindowsFirmware != "qemu" {
		t.Fatal("qemu override")
	}
}

func TestDesktopGuidance(t *testing.T) {
	root := host(t)
	script(t, "bin/qemu-img", `echo disk > "$4"`)
	for _, target := range []protocol.TargetOS{protocol.TargetWindows, protocol.TargetMacOS} {
		o := SetupOptions{Target: target}
		d, err := Doctor(t.Context(), target)
		must(t, err)
		r, err := Setup(t.Context(), o)
		must(t, err)
		if d.Targets[0].Setup != templateGuide(target) || !strings.Contains(r.String(), templateGuide(target)) {
			t.Fatal(d, r)
		}
		s := template.BuildSpec{Name: "custom-" + string(target), Target: target, OutputDir: filepath.Join(root, ".clivm/templates")}
		if target == protocol.TargetWindows {
			s.FromISO = "test.iso"
			write(t, s.FromISO, []byte("iso"))
		} else {
			s.FromIPSW = "test.ipsw"
			write(t, s.FromIPSW, []byte("ipsw"))
		}
		_, err = template.BuildTemplate(t.Context(), s)
		must(t, err)
		r, err = Setup(t.Context(), o)
		must(t, err)
		d, err = Doctor(t.Context(), target)
		must(t, err)
		if !strings.Contains(r.String(), s.Name) || d.Targets[0].Status == "ready" || !strings.Contains(d.Targets[0].Setup, "template inspect") {
			t.Fatal(d, r)
		}
		cfg, err := LoadHostConfig()
		must(t, err)
		if cfg.WindowsTemplate != "" || cfg.MacOSTemplate != "" {
			t.Fatal("registered an uninstalled guest")
		}
	}
}

func TestArchiveDownloadStalls(t *testing.T) {
	old := downloadIdle
	downloadIdle = 100 * time.Millisecond
	t.Cleanup(func() { downloadIdle = old })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.Write([]byte("x"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	root := t.TempDir()
	var report SetupReport
	start := time.Now()
	_, err := report.archive(t.Context(), true, root, "", srv.URL+"/archive.tar.gz")
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("stalled download took %s", elapsed)
	}
	if _, err := os.Stat(filepath.Join(root, "cache", "archive.tar.gz")); !os.IsNotExist(err) {
		t.Fatal("partial download left behind", err)
	}
}
