package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"clivm/internal/providers/android"
)

type androidTools struct {
	root, adb, emulator, avd, avdPath, jar string
	adbSource, emulatorSource              string
	listed                                 bool
}

const brewTools = "/opt/homebrew/share/android-commandlinetools"

func androidRoot() string {
	home, _ := os.UserHomeDir()
	for _, root := range []string{os.Getenv("ANDROID_HOME"), os.Getenv("ANDROID_SDK_ROOT"), filepath.Join(home, "Library/Android/sdk"), filepath.Join(home, "Android/Sdk")} {
		if st, err := os.Stat(root); err == nil && st.IsDir() {
			abs, _ := filepath.Abs(root)
			return abs
		}
	}
	// Homebrew's command-line tools alone are not a complete SDK.
	for _, dir := range []string{"platform-tools", "emulator", "platforms", "system-images"} {
		if st, err := os.Stat(filepath.Join(brewTools, dir)); err == nil && st.IsDir() {
			return brewTools
		}
	}
	return ""
}

func (a androidTools) source(path string) string {
	if path == "" {
		return ""
	}
	if a.root != "" {
		if rel, err := filepath.Rel(a.root, path); err == nil && filepath.IsLocal(rel) {
			return ""
		}
	}
	source := "PATH"
	if strings.Contains(path, "/homebrew/") || strings.Contains(path, "/Cellar/") {
		source = "Homebrew/PATH"
	}
	if a.root != "" {
		source += " (outside Android SDK)"
	}
	return source
}

func (a androidTools) tool(name string, dirs ...string) string {
	if path := executable(name); path != "" {
		return path
	}
	if a.root != "" {
		for _, dir := range dirs {
			if path := executable(filepath.Join(a.root, dir, name)); path != "" {
				return path
			}
		}
	}
	return ""
}

func (a androidTools) manager(name string) string {
	dirs := []string{"cmdline-tools/latest/bin", "cmdline-tools/bin", "tools/bin", "bin"}
	if a.root != "" {
		entries, _ := os.ReadDir(filepath.Join(a.root, "cmdline-tools"))
		for _, entry := range entries {
			dirs = append(dirs, filepath.Join("cmdline-tools", entry.Name(), "bin"))
		}
	}
	return a.tool(name, dirs...)
}

func validAVD(name string) bool {
	_, err := android.EmulatorArgs(name, 5554)
	return err == nil
}

func discoverAndroid(ctx context.Context, cfg HostConfig) androidTools {
	a := androidTools{root: androidRoot(), avd: cfg.AndroidAVD}
	a.adb = a.tool("adb", "platform-tools")
	a.emulator = a.tool("emulator", "emulator")
	a.adbSource = a.source(a.adb)
	a.emulatorSource = a.source(a.emulator)
	home, _ := os.UserHomeDir()
	bin, _ := os.Executable()
	a.jar = file(cfg.AndroidFastUIJar, "bin/clivm-fastui.jar", filepath.Join(home, ".clivm/android/clivm-fastui.jar"), filepath.Join(filepath.Dir(bin), "clivm-fastui.jar"))
	if a.avd == "" && a.emulator != "" {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, a.emulator, "-list-avds").Output()
		if err == nil {
			a.listed = true
			for _, line := range strings.Split(string(out), "\n") {
				if name := strings.TrimSpace(line); validAVD(name) {
					a.avd = name
					break
				}
			}
		}
	}
	a.avdPath = resolveAVDPath(home, a.avd)
	return a
}

func resolveAVDPath(home, name string) string {
	if !validAVD(name) {
		return ""
	}
	dir := avdHome(home)
	ini := filepath.Join(dir, name+".ini")
	// AVDs created with a custom data directory point to it in their .ini.
	if data, err := os.ReadFile(ini); err == nil {
		for line := range strings.Lines(string(data)) {
			if path, ok := strings.CutPrefix(strings.TrimSpace(line), "path="); ok && filepath.IsAbs(path) {
				return path
			}
		}
	}
	path := filepath.Join(dir, name+".avd")
	if st, err := os.Stat(path); err == nil && st.IsDir() {
		return path
	}
	return file(ini)
}

func avdHome(home string) string {
	user := first(os.Getenv("ANDROID_USER_HOME"), filepath.Join(first(os.Getenv("ANDROID_SDK_HOME"), home), ".android"))
	return first(os.Getenv("ANDROID_AVD_HOME"), filepath.Join(first(os.Getenv("ANDROID_EMULATOR_HOME"), user), "avd"))
}

func (r *SetupReport) setupAndroid(ctx context.Context, o SetupOptions, effective HostConfig, cfg *HostConfig) error {
	a := discoverAndroid(ctx, effective)
	if a.root == "" {
		// A command-line-only installation can still provision an SDK.
		if st, err := os.Stat(brewTools); err == nil && st.IsDir() {
			a.root = brewTools
		}
	}
	if a.root != "" {
		r.Steps = append(r.Steps, "Android SDK "+a.root)
		if first(os.Getenv("ANDROID_HOME"), os.Getenv("ANDROID_SDK_ROOT")) == "" {
			r.Steps = append(r.Steps, "Set ANDROID_HOME="+a.root+" for clivmd if the SDK tools are outside PATH.")
		}
	}
	if a.adb == "" || a.emulator == "" {
		r.Steps = append(r.Steps, "Install Android SDK platform-tools and emulator.")
	}
	if a.avd == "" && !a.listed {
		r.Steps = append(r.Steps, "Cannot list AVDs. Check emulator -list-avds or pass --avd NAME.")
	} else if a.avd == "" {
		if err := r.createAVD(ctx, &a, o.Download); err != nil {
			return err
		}
	}
	if a.avd != "" {
		cfg.AndroidAVD = a.avd
		r.Steps = append(r.Steps, "AVD "+a.avd)
	}
	if a.jar == "" {
		if err := r.buildFastUI(ctx, &a); err != nil {
			return err
		}
	}
	if a.jar != "" {
		cfg.AndroidFastUIJar = a.jar
		r.Steps = append(r.Steps, "clivm-fastui.jar "+a.jar)
	}
	return nil
}

func (r *SetupReport) buildFastUI(ctx context.Context, a *androidTools) error {
	const script = "native/android-fastui/build.sh"
	jdk := executable("javac")
	for _, root := range []string{os.Getenv("JAVA_HOME"), "/opt/homebrew/opt/openjdk@21", "/usr/local/opt/openjdk@21"} {
		if root != "" && executable(filepath.Join(root, "bin/javac")) != "" {
			jdk = filepath.Join(root, "bin/javac")
			break
		}
	}
	// The checked-in build.sh compiles against the API 35 android.jar.
	if a.root == "" || file(filepath.Join(a.root, "platforms/android-35/android.jar")) == "" || jdk == "" || executable(script) == "" {
		r.Steps = append(r.Steps, "For FastUI, run setup from the CLIVM checkout with a JDK, Android SDK Platform 35 and build-tools, or set CLIVM_ANDROID_FASTUI_JAR.")
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	out := filepath.Join(home, ".clivm/android/clivm-fastui.jar")
	r.Steps = append(r.Steps, "Build FastUI "+out)
	if !r.DryRun {
		if err := os.MkdirAll(filepath.Dir(out), 0700); err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, script, "--out", out)
		cmd.Env = append(os.Environ(), "ANDROID_SDK_ROOT="+a.root, "ANDROID_HOME="+a.root)
		if err := runTool(cmd); err != nil {
			return err
		}
		if st, err := os.Stat(out); err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			return errors.New("FastUI build did not produce a jar")
		}
	}
	a.jar = out
	return nil
}

func installedImage(root, abi string) string {
	if root == "" {
		return ""
	}
	base := filepath.Join(root, "system-images")
	platforms, _ := os.ReadDir(base)
	slices.Reverse(platforms)
	for _, platform := range platforms {
		if !strings.HasPrefix(platform.Name(), "android-") {
			continue
		}
		tags, _ := os.ReadDir(filepath.Join(base, platform.Name()))
		for _, tag := range tags {
			dir := filepath.Join(base, platform.Name(), tag.Name(), abi)
			if file(filepath.Join(dir, "system.img"), filepath.Join(dir, "package.xml"), filepath.Join(dir, "source.properties")) != "" {
				return strings.Join([]string{"system-images", platform.Name(), tag.Name(), abi}, ";")
			}
		}
	}
	return ""
}

func (r *SetupReport) createAVD(ctx context.Context, a *androidTools, download bool) error {
	const name = "clivm_api35"
	manager := a.manager("avdmanager")
	if manager == "" {
		r.Steps = append(r.Steps, "Install Android SDK command-line tools for avdmanager.")
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := avdHome(home)
	// --force is safe only for a new dedicated AVD. A broken AVD may be
	// absent from -list-avds while still containing user data.
	for _, suffix := range []string{".ini", ".avd"} {
		if _, err := os.Lstat(filepath.Join(dir, name+suffix)); !os.IsNotExist(err) {
			return fmt.Errorf("refusing to overwrite %s in %s", name, dir)
		}
	}
	abi := "x86_64"
	if runtime.GOARCH == "arm64" {
		abi = "arm64-v8a"
	}
	pkg := installedImage(a.root, abi)
	if pkg == "" {
		pkg = "system-images;android-35;google_apis;" + abi
		sdk := a.manager("sdkmanager")
		if !download || sdk == "" {
			r.Steps = append(r.Steps, "Missing "+pkg+". Install sdkmanager and run clivm setup --target android.")
			return nil
		}
		r.Steps = append(r.Steps, "Install "+pkg)
		if !r.DryRun {
			args := []string{pkg}
			if a.root != "" {
				args = append([]string{"--sdk_root=" + a.root}, args...)
			}
			if err := runTool(exec.CommandContext(ctx, sdk, args...)); err != nil {
				return err
			}
		}
	}
	r.Steps = append(r.Steps, "Create headless AVD "+name+" with "+pkg)
	if !r.DryRun {
		cmd := exec.CommandContext(ctx, manager, "create", "avd", "-n", name, "-k", pkg, "--device", "pixel_6", "--force")
		if a.root != "" {
			cmd.Env = append(os.Environ(), "ANDROID_HOME="+a.root, "ANDROID_SDK_ROOT="+a.root)
		}
		cmd.Stdin = strings.NewReader("no\n")
		if err := runTool(cmd); err != nil {
			return err
		}
	}
	a.avd = name
	return nil
}
