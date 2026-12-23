package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"clivm/internal/adapters/apple"
	"clivm/internal/protocol"
	"clivm/internal/providers/android"
	"clivm/internal/providers/apksim"
	"clivm/internal/providers/darwin"
	"clivm/internal/providers/harmony"
	"clivm/internal/providers/qemu"
	"clivm/internal/providers/vphone"
	"clivm/internal/snapshot"
)

type TaskCapability struct {
	Status   string   `json:"status"` // ready, partial or missing
	Backend  string   `json:"backend,omitempty"`
	Requires []string `json:"requires,omitempty"`
}

type TargetReport struct {
	Target   protocol.TargetOS         `json:"target"`
	Status   string                    `json:"status"`
	Found    map[string]string         `json:"found"`
	Missing  []string                  `json:"missing,omitempty"`
	Optional map[string]string         `json:"optional,omitempty"`
	Setup    string                    `json:"setup,omitempty"`
	Tasks    map[string]TaskCapability `json:"tasks,omitempty"`
}

type DoctorReport struct {
	Targets []TargetReport `json:"targets"`
	FFmpeg  string         `json:"ffmpeg"`
	// ShareEncoder compresses shared screens on the graphics hardware. It
	// is empty where the daemon compresses them itself.
	ShareEncoder string `json:"share_encoder"`
	Hypervisor   string `json:"hypervisor"`
	// Priority is "low" where macOS limits programs started from this
	// terminal, and so the guests of a clivmd started from it.
	Priority string `json:"priority,omitempty"`
	// OutdatedSkills lists the agents whose installed skill is not the one
	// of this clivm.
	OutdatedSkills []string `json:"outdated_skills,omitempty"`
}

func (r DoctorReport) String() string {
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "TARGET\tSTATUS\tDETAILS")
	for _, t := range r.Targets {
		t.writeTasks(w)
		for _, key := range slices.Sorted(maps.Keys(t.Found)) {
			label := "required"
			switch key {
			case "Android SDK":
				label = "optional"
			case "AVD path", "installation media":
				label = "info"
			}
			fmt.Fprintf(w, "\t%s\t%s  %s\n", label, key, t.Found[key])
		}
		if len(t.Missing) > 0 {
			fmt.Fprintf(w, "\trequired\tMissing %s\n", strings.Join(t.Missing, ", "))
		}
		for _, key := range slices.Sorted(maps.Keys(t.Optional)) {
			label := "optional"
			switch {
			case strings.HasSuffix(key, " source") || strings.HasSuffix(key, " check") || key == "display" || key == "disk bus" || key == "system type" || key == "ready means" || key == "fast start":
				label = "info"
			case strings.HasPrefix(key, "template "):
				label = "warning"
			}
			fmt.Fprintf(w, "\t%s\t%s  %s\n", label, key, t.Optional[key])
		}
		if t.Setup != "" {
			fmt.Fprintf(w, "\tsetup\t%s\n", t.Setup)
		}
	}
	w.Flush()
	sharing := "software"
	if r.ShareEncoder != "" {
		sharing = "hardware"
	}
	fmt.Fprintf(&b, "Host   ffmpeg %s   acceleration %s   share encoding %s\n", first(r.FFmpeg, "missing (MP4 unavailable)"), r.Hypervisor, sharing)
	if r.Priority == "low" {
		b.WriteString("Host   warning  macOS runs programs started from this terminal at low priority. Guests start slowly and draw far fewer pictures: 10 to 40 per second instead of close to 60.\n" +
			"       A launchd agent without ProcessType Interactive probably started it. Set that in the agent and restart it, or run clivm setup --interactive-daemon.\n")
	}
	if len(r.OutdatedSkills) > 0 {
		fmt.Fprintf(&b, "Host   warning  The clivm skill installed for %s is from another version and may miss commands or advice.\n       Update it with clivm skill install --agent NAME, then read it again.\n", strings.Join(r.OutdatedSkills, ", "))
	}
	b.WriteString("Doctor checks host device tools. It does not check whether an app is installed or running.")
	return b.String()
}

func (r TargetReport) writeTasks(w *tabwriter.Writer) {
	fmt.Fprintf(w, "%s\t%s\ttasks", r.Target, r.Status)
	// List shared prerequisites once and keep the status line short.
	needs := make(map[string][]string)
	for _, name := range []string{"boot", "deploy", "screenshot", "interact", "sqlite"} {
		task, ok := r.Tasks[name]
		if !ok {
			continue
		}
		fmt.Fprintf(w, "  %s:%s", name, task.Status)
		for _, need := range task.Requires {
			if !slices.Contains(r.Missing, need) {
				needs[need] = append(needs[need], name)
			}
		}
	}
	fmt.Fprintln(w)
	for _, need := range slices.Sorted(maps.Keys(needs)) {
		fmt.Fprintf(w, "\tdetails\t%s  →  %s\n", strings.Join(needs[need], ", "), need)
	}
}

func capability(backend string, missing ...string) TaskCapability {
	status := "ready"
	if len(missing) > 0 {
		status = "missing"
	}
	return TaskCapability{Status: status, Backend: backend, Requires: slices.Clone(missing)}
}

func (r *TargetReport) setTasks(task TaskCapability, names ...string) {
	for _, name := range names {
		r.Tasks[name] = task
	}
}

// A bootable desktop may still need a helper inside the guest.
func (r *TargetReport) guestTask(backend, need string) TaskCapability {
	task := capability(backend, r.Missing...)
	if need != "" {
		task.Requires = append(task.Requires, need)
		if len(r.Missing) == 0 {
			task.Status = "partial"
		}
	}
	return task
}

func (r *TargetReport) sqliteTask(bridge string) {
	var missing []string
	if r.Found[bridge] == "" {
		missing = append(missing, bridge)
	}
	if path := executable("sqlite3"); path != "" {
		r.Optional["sqlite3"] = path
	} else {
		missing = append(missing, "sqlite3")
	}
	task := capability(bridge+" / sqlite3", missing...)
	if len(missing) != 0 {
		task.Status = "partial"
	}
	r.Tasks["sqlite"] = task
}

func executable(name string) string {
	bin, _ := exec.LookPath(name)
	return bin
}

func file(paths ...string) string {
	for _, path := range paths {
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
			abs, _ := filepath.Abs(path)
			return abs
		}
	}
	return ""
}

func (r *TargetReport) check(name, path string) {
	if path == "" {
		r.Missing = append(r.Missing, name)
	} else {
		r.Found[name] = path
	}
}

func (r *TargetReport) checkQEMU(ctx context.Context, name string) {
	path := executable(name)
	if path != "" && !verifyToolVersion(ctx, path, "--version") {
		r.Optional[name+" check"] = "version check failed at " + path
		path = ""
	}
	r.check(name, path)
}

func (r *TargetReport) inspectAndroid(ctx context.Context, cfg HostConfig) {
	a := discoverAndroid(ctx, cfg)
	if a.adb != "" && !verifyADB(ctx, a.adb) {
		r.Optional["adb check"] = "version check failed at " + a.adb
		a.adb = ""
	}
	r.check("adb", a.adb)
	r.check("emulator", a.emulator)
	r.check("AVD", a.avd)
	if a.avdPath != "" {
		r.Found["AVD path"] = a.avdPath
	}
	if a.root != "" {
		r.Found["Android SDK"] = a.root
	} else if a.adb != "" || a.emulator != "" {
		r.Optional["Android SDK"] = "not set (using PATH tools)"
	}
	if a.adbSource != "" {
		r.Optional["adb source"] = a.adbSource
	}
	if a.emulatorSource != "" {
		r.Optional["emulator source"] = a.emulatorSource
	}
	if a.avdPath != "" {
		r.Optional["fast start"] = fastStartNote(protocol.TargetAndroid, cfg, func(_ protocol.SnapshotInfo, dir string) error {
			return android.SnapshotFits(dir, a.avd)
		})
	}
	if apksim.Supported() {
		sim := apksim.New(FindApksim(), "")
		if err := sim.Available(); err != nil {
			r.Optional["apksim"] = err.Error()
		} else {
			r.Optional["apksim"] = sim.Binary + ": runs single apps without an emulator (experimental), with clivm up --target android --provider apksim"
		}
	}
	r.Optional["clivm-fastui.jar"] = first(a.jar, "not installed (fallback: adb uiautomator)")
	r.setTasks(capability("emulator/adb", r.Missing...), "boot", "deploy", "screenshot")
	backend := "adb uiautomator (slower; build clivm-fastui.jar for FastUI)"
	if a.jar != "" {
		backend = "FastUI"
	}
	if a.adb == "" {
		r.Tasks["interact"] = capability(backend, "adb")
	} else {
		r.Tasks["interact"] = capability(backend)
	}
	r.sqliteTask("adb")
}

func inspect(ctx context.Context, target protocol.TargetOS, cfg HostConfig) (TargetReport, error) {
	r := TargetReport{
		Target: target, Status: "ready",
		Found: map[string]string{}, Optional: map[string]string{}, Tasks: map[string]TaskCapability{},
	}
	switch target {
	case protocol.TargetHarmonyOS:
		img, err := harmony.ResolveImages(cfg.OpenHarmonyDir)
		bin := img.QEMU
		if bin == "" {
			bin = "qemu-system-aarch64"
			if runtime.GOARCH == "amd64" {
				bin = "qemu-system-x86_64"
			}
		}
		if err != nil {
			r.check("openharmony-qemu images", "")
		} else {
			r.check("openharmony-qemu images", img.Dir)
		}
		r.checkQEMU(ctx, bin)
		r.checkQEMU(ctx, "qemu-img")
		r.Tasks["boot"] = capability("openharmony-qemu", r.Missing...)
		r.check("hdc", discoverHDC(ctx, cfg.OpenHarmonyDir, cfg.HDCPath))
		r.setTasks(capability("hdc / uitest", r.Missing...), "deploy", "screenshot", "interact")
		r.sqliteTask("hdc")
		if err == nil {
			r.Optional["fast start"] = fastStartNote(target, cfg, fitsTemplate(cfg.OpenHarmonyDir))
		}
		inspectDevEco(&r, cfg, img, err)
	case protocol.TargetAndroid:
		r.inspectAndroid(ctx, cfg)
	case protocol.TargetIOS:
		cmd, udid := simulator(ctx, cfg.IOSTemplateUDID)
		r.check("simctl", cmd)
		r.check("iOS simulator", udid)
		r.setTasks(capability("simctl", r.Missing...), "boot", "deploy", "screenshot", "sqlite")
		if axe := executable("axe"); axe != "" {
			r.Optional["axe"] = axe
		}
		if strings.TrimSpace(os.Getenv("CLIVM_IOS_WDA_URL")) != "" {
			r.Tasks["interact"] = capability("WDA")
		} else if apple.BaguettePath() != "" {
			r.Tasks["interact"] = capability("baguette")
		} else {
			r.Tasks["interact"] = capability("baguette", "baguette (brew install baguette), or a WebDriverAgent (set CLIVM_IOS_WDA_URL)")
		}
		if vphone.Supported() {
			phones := vphone.New(VPhoneConfig(cfg))
			if err := phones.Available(); err != nil {
				r.Optional["vphone"] = err.Error()
			} else {
				r.Optional["vphone"] = fmt.Sprintf("%s: virtual iPhones that run device builds, up to %d at once, with clivm up --target ios --provider vphone", phones.Binary, phones.Limit())
				r.Optional["fast start"] = fastStartNote(target, cfg, func(_ protocol.SnapshotInfo, dir string) error { return phones.SnapshotFits(dir) })
			}
		}
	case protocol.TargetMacOS, protocol.TargetWindows:
		dir, staged := findTemplate(target, cfg)
		if target == protocol.TargetMacOS {
			r.check("macOS template", dir)
			backend := "unixnu-virt"
			vz := dir != "" && darwin.IsVZBundle(dir)
			if vz {
				backend = "apple-vz"
				runner := macHelper("clivm-vz-runner")
				r.check("clivm-vz-runner", runner)
				if runner != "" {
					if err := darwin.CheckRunner(ctx, runner); err != nil {
						r.Missing = append(r.Missing, "current clivm-vz-runner (run clivm setup --target macos)")
						r.Optional["clivm-vz-runner"] = err.Error()
					}
				}
			} else {
				r.checkQEMU(ctx, "qemu-system-aarch64")
				r.Optional["clivm-vz-runner"] = first(macHelper("clivm-vz-runner"), "not installed")
			}
			r.Tasks["boot"] = capability(backend, r.Missing...)
			helper := macHelper("clivm-macos-helper")
			r.Optional["clivm-macos-helper"] = first(helper, "not installed")
			if vz {
				// The helper runs in the guest. Only a template that clivm
				// template prepare wrote records that it is installed.
				task := r.guestTask("clivm-macos-helper", "guest helper in the template (clivm template prepare --target macos)")
				if rec := darwin.ReadPrepared(dir); rec != nil {
					task = capability("clivm-macos-helper", r.Missing...)
					note := fmt.Sprintf("helper %s installed by clivm template prepare on %s in macOS %s (%s), user %s",
						rec.HelperVersion, rec.PreparedAt.Format("2006-01-02"), rec.OSVersion, rec.OSBuild, rec.User)
					if !rec.Verified {
						note += "; its check boot failed"
					}
					r.Optional["guest helper"] = note
				} else if len(r.Missing) == 0 {
					r.Setup = first(r.Setup, "Install the guest helper: clivm template prepare --target macos --source "+dir+" --name NAME")
				}
				r.setTasks(task, "deploy", "screenshot", "interact", "sqlite")
			} else {
				var need string
				if helper == "" {
					need = "clivm-macos-helper"
				}
				task := r.guestTask("clivm-macos-helper", need)
				r.setTasks(task, "deploy", "screenshot", "interact", "sqlite")
			}
		} else {
			r.check("Windows template", dir)
			r.checkQEMU(ctx, windowsQEMU())
			r.checkQEMU(ctx, "qemu-img")
			r.check("swtpm", executable("swtpm"))
			firmware := cfg.WindowsFirmware
			if firmware == "" {
				firmware = WindowsFirmware(first(dir, staged, cfg.WindowsTemplate))
			}
			r.check("UEFI firmware", file(firmware))
			if dir != "" {
				for key, note := range qemu.TemplateNotes(dir) {
					r.Optional["template "+key] = note
				}
			}
			r.Optional["display"], r.Optional["disk bus"] = windowsDevices()
			if dir != "" {
				r.Optional["fast start"] = fastStartNote(target, cfg, fitsTemplate(dir))
			}
			r.Tasks["boot"] = capability("QEMU / swtpm", r.Missing...)
			// The Windows helper runs inside the guest. Only a template that
			// clivm template prepare wrote records that it is installed.
			task := r.guestTask("ClivmWinHelper", "interactive guest helper (ClivmWinHelper.exe)")
			if rec := qemu.ReadPrepared(dir); dir != "" && rec != nil {
				task = capability("ClivmWinHelper", r.Missing...)
				var guest struct {
					AppID string `json:"app_id"`
				}
				_ = json.Unmarshal(rec.Guest, &guest)
				note := fmt.Sprintf("installed by clivm template prepare on %s for %s", rec.PreparedAt.Format("2006-01-02"), guest.AppID)
				if !rec.Verified {
					note += "; its check boot failed"
				}
				r.Optional["guest helper"] = note
			} else if dir != "" && len(r.Missing) == 0 {
				r.Setup = first(r.Setup, "Install the guest helper: clivm template prepare --target windows --source "+dir+" --name NAME --app-id ID --executable PATH --download")
			}
			r.setTasks(task, "screenshot", "interact")
			r.setTasks(capability("windows-uia", "unsupported by Windows adapter"), "deploy", "sqlite")
		}
		if dir == "" {
			r.Setup = templateGuide(target)
			if staged != "" {
				r.Found["installation media"] = staged
				r.Setup = fmt.Sprintf("Finish guest installation first. See clivm template inspect %q --json", staged)
			}
		}
	default:
		return r, fmt.Errorf("unknown target %q", target)
	}
	if len(r.Missing) > 0 {
		r.Status = "missing"
		r.Setup = first(r.Setup, "clivm setup --target "+string(target))
	}
	return r, ctx.Err()
}

// fitsTemplate checks a snapshot against the images in the directory template.
func fitsTemplate(template string) func(protocol.SnapshotInfo, string) error {
	return func(snap protocol.SnapshotInfo, _ string) error {
		if !snapshot.FitsTemplate(snap, template) {
			return errors.New("the template has changed since")
		}
		return nil
	}
}

// fastStartNote tells how plain clivm up starts the target's guest. fits
// tells why a snapshot and its directory do not go with the target's images.
func fastStartNote(target protocol.TargetOS, cfg HostConfig, fits func(protocol.SnapshotInfo, string) error) string {
	setup := "clivm setup --target " + string(target) + " --fast-start"
	name, up := *cfg.FastStart(target), "clivm up"
	if target == protocol.TargetIOS {
		up += " --provider vphone"
	}
	if name == "" {
		return "off: " + up + " boots the template every time. " + setup + " has it continue a booted guest within seconds"
	}
	root := snapshot.ResolveRoot()
	snap, err := snapshot.NewStore(root).Inspect(name)
	if err == nil {
		err = fits(snap, filepath.Join(root, name))
	}
	if err != nil {
		return fmt.Sprintf("not usable, so %s boots the template: %v. Repeat %s", up, err, setup)
	}
	return fmt.Sprintf("on: %s continues a guest booted on %s. --cold boots the template", up, snap.CreatedAt.Local().Format("2006-01-02"))
}

// inspectDevEco reports the DevEco Emulator side of HarmonyOS. It only reads
// files and configuration; it starts nothing.
func inspectDevEco(r *TargetReport, cfg HostConfig, img harmony.OpenHarmonyImages, imgErr error) {
	tools, _ := harmony.DiscoverTools(harmony.Tools{})
	emulator := tools.Emulator
	r.Optional["deveco-emu"] = first(emulator, "not installed")
	if name := cfg.DevEcoDevice; name != "" {
		dir, err := harmony.FindDevice(name, cfg.DevEcoDir, harmony.DeviceDir())
		if err != nil {
			r.Optional["emulator name"] = err.Error()
		} else if harmony.HasSavedMemory(dir) {
			r.Optional["emulator name"] = name + " (Quick Boot)"
		} else {
			r.Optional["emulator name"] = name + " (boots each time, as it has no Quick Boot state)"
		}
	} else {
		r.Optional["emulator name"] = "none (choose one with clivm setup --target harmonyos --deveco NAME)"
	}
	system := "no OpenHarmony QEMU images in " + cfg.OpenHarmonyDir
	if imgErr == nil {
		system = "OpenHarmony QEMU images at " + img.Dir
	}
	if emulator != "" {
		system += "; HarmonyOS DevEco at " + emulator
	} else {
		system += "; no HarmonyOS DevEco Emulator found"
	}
	r.Optional["system type"] = system
	r.Optional["ready means"] = "the device tools are usable, not that an app is installed"
}

// inheritedPriority reads the priority of a new process that has not used the
// processor yet, since macOS lowers the shown value with use. An ordinary
// program gets 31. One that launchd limits gets 20 or less.
func inheritedPriority(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, "/bin/sh", "-c", `sleep 2 & ps -o pri= -p $!; kill $!`).Output()
	if err != nil {
		return ""
	}
	pri, err := strconv.Atoi(strings.TrimSpace(string(out)))
	switch {
	case err != nil:
		return ""
	case pri <= 20:
		return "low"
	}
	return "normal"
}

func Doctor(ctx context.Context, target protocol.TargetOS) (DoctorReport, error) {
	var r DoctorReport
	cfg, err := LoadHostConfig()
	if err != nil {
		return r, err
	}
	selected := targets
	if target != "" && target != "all" {
		selected = []protocol.TargetOS{target}
	}
	for _, target := range selected {
		t, err := inspect(ctx, target, cfg.Effective())
		if err != nil {
			return r, err
		}
		r.Targets = append(r.Targets, t)
	}
	r.FFmpeg = executable("ffmpeg")
	if runtime.GOOS == "darwin" {
		r.ShareEncoder = macHelper(shareEncoder.name)
		if !cfg.InteractiveDaemon {
			r.Priority = inheritedPriority(ctx)
		}
	}
	r.Hypervisor = harmony.HostAcceleration(ctx)
	return r, ctx.Err()
}
