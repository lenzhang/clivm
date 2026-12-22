package bootstrap

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	adapter "clivm/internal/adapters/harmony"
	"clivm/internal/protocol"
	"clivm/internal/providers/harmony"
)

type SetupOptions struct {
	Target                                                    protocol.TargetOS
	Dir, EmulatorURL, SDKURL, FromEmulatorZip, FromSDKArchive string
	AVD                                                       string
	// DevEco names an emulator device of DevEco Studio. Dir then has it.
	DevEco                  string
	DryRun, Force, Download bool
	// InteractiveDaemon changes who starts clivmd. With target all, Setup
	// then does only that.
	InteractiveDaemon *bool
}

type SetupReport struct {
	Target     protocol.TargetOS `json:"target"`
	DryRun     bool              `json:"dry_run"`
	Steps      []string          `json:"steps"`
	ConfigPath string            `json:"config_path,omitempty"`
	// Saved is true when Setup wrote a changed host configuration.
	Saved bool `json:"saved,omitempty"`
}

func (r SetupReport) String() string {
	title := "Setup " + string(r.Target)
	if r.DryRun {
		title += " (dry run)"
	}
	return title + "\n  " + strings.Join(r.Steps, "\n  ")
}

func defaultURLs() (string, string) {
	const oniro = "https://github.com/eclipse-oniro4openharmony/device_board_oniro/releases/latest/download/"
	const sdk = "https://repo.huaweicloud.com/openharmony/os/7.0-Release/"
	image := "oniro_emulator.zip"
	if runtime.GOARCH == "arm64" {
		image = "oniro_emulator_arm64.zip"
	}
	archive := "ohos-sdk-windows_linux-public_20260829.tar.gz"
	if runtime.GOOS == "darwin" {
		archive = "ohos-sdk-mac-public_20260829.tar.gz"
		if runtime.GOARCH == "arm64" {
			archive = "L2-SDK-MAC-M1-PUBLIC_20260829.tar.gz"
		}
	}
	return oniro + image, sdk + archive
}

var targets = []protocol.TargetOS{protocol.TargetHarmonyOS, protocol.TargetAndroid, protocol.TargetIOS, protocol.TargetMacOS, protocol.TargetWindows}

func Setup(ctx context.Context, o SetupOptions) (SetupReport, error) {
	if o.Target == "" {
		o.Target = "all"
	}
	r := SetupReport{Target: o.Target, DryRun: o.DryRun}
	if o.Target != protocol.TargetHarmonyOS && (o.EmulatorURL != "" || o.SDKURL != "" || o.FromEmulatorZip != "" || o.FromSDKArchive != "" || o.Force) {
		return r, errors.New("archive and force flags require --target harmonyos")
	}
	if o.Dir != "" && o.Target != protocol.TargetHarmonyOS && o.Target != protocol.TargetMacOS && o.Target != protocol.TargetWindows {
		return r, errors.New("--dir requires harmonyos, macos or windows")
	}
	if o.AVD != "" && (o.Target != protocol.TargetAndroid && o.Target != "all" || !validAVD(o.AVD)) {
		return r, errors.New("--avd requires a valid Android AVD name and target android or all")
	}
	if o.DevEco != "" && (o.Target != protocol.TargetHarmonyOS || o.EmulatorURL != "" || o.SDKURL != "" || o.FromEmulatorZip != "" || o.FromSDKArchive != "") {
		return r, errors.New("--deveco requires --target harmonyos and takes only --dir, --force and --dry-run")
	}
	cfg, err := LoadHostConfig()
	if err != nil {
		return r, err
	}
	original := cfg
	selected := targets
	if o.InteractiveDaemon != nil {
		if *o.InteractiveDaemon && runtime.GOOS != "darwin" {
			return r, errors.New("--interactive-daemon requires macOS")
		}
		cfg.InteractiveDaemon = *o.InteractiveDaemon
		if o.Target == "all" {
			selected = nil
		}
	}
	if o.Target != "all" {
		selected = []protocol.TargetOS{o.Target}
		o.Download = true
	}
	if len(selected) > 0 {
		r.buildShareEncoder(ctx)
	}
	var failures []error
	for _, target := range selected {
		if ctx.Err() != nil {
			break
		}
		if r.Target == "all" {
			r.Steps = append(r.Steps, string(target))
			if target == protocol.TargetIOS && runtime.GOOS != "darwin" {
				r.Steps = append(r.Steps, "Skip iOS Simulator (requires macOS)")
				continue
			}
		}
		o.Target = target
		next := cfg
		if err := r.setupTarget(ctx, o, &next); err != nil {
			// The images are independently usable even if SDK repair failed.
			if target == protocol.TargetHarmonyOS {
				cfg.OpenHarmonyDir = next.OpenHarmonyDir
			}
			failures = append(failures, fmt.Errorf("%s: %w", target, err))
			continue
		}
		cfg = next
	}
	setupErr := errors.Join(failures...)
	if err := ctx.Err(); err != nil && !errors.Is(setupErr, err) {
		setupErr = errors.Join(setupErr, err)
	}
	if cfg != original {
		r.ConfigPath, err = configPath()
		if err != nil {
			return r, errors.Join(setupErr, err)
		}
		if o.DryRun {
			r.Steps = append(r.Steps, "Would save "+r.ConfigPath)
		} else {
			if err := SaveHostConfig(cfg); err != nil {
				return r, errors.Join(setupErr, err)
			}
			r.Steps = append(r.Steps, "Saved "+r.ConfigPath)
			r.Saved = true
		}
	}
	return r, setupErr
}

// setupDevEco has clivmd offer a copy of a device of DevEco Studio's emulator
// beside OpenHarmony. The device itself stays as it is.
func (r *SetupReport) setupDevEco(ctx context.Context, o SetupOptions, cfg *HostConfig) error {
	dir := o.Dir
	if dir != "" {
		var err error
		if dir, err = filepath.Abs(dir); err != nil {
			return err
		}
	}
	device, err := harmony.FindDevice(o.DevEco, first(dir, harmony.DeviceDir()))
	if err != nil {
		return fmt.Errorf("%w. Create it in DevEco Studio's Device Manager or with Emulator -create, or pass --dir", err)
	}
	tools, err := harmony.DiscoverTools(harmony.Tools{})
	if err != nil {
		return err
	}
	r.Steps = append(r.Steps, "DevEco emulator "+tools.Emulator, "Device "+device)
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	// Sessions start from a copy, which the user's work in DevEco does not
	// change and which can hold a state that is known to be good.
	prepared := filepath.Join(home, ".clivm", "deveco", o.DevEco)
	switch {
	case o.DryRun:
		r.Steps = append(r.Steps, "Would prepare "+prepared)
	case harmony.HasSavedMemory(prepared) && !o.Force:
		r.Steps = append(r.Steps, "Prepared before at "+prepared+". --force prepares it again, as after an update of the device")
	default:
		err := harmony.PrepareDevice(ctx, harmony.Config{Tools: tools, Name: o.DevEco, ImageRoot: os.Getenv("CLIVM_HARMONY_IMAGE_ROOT"),
			MaxClockSkewMS: 600000, VerifyGuest: adapter.VerifyDevEcoGuest}, device, prepared, func(step string) { r.Steps = append(r.Steps, step) })
		if err != nil {
			return err
		}
		r.Steps = append(r.Steps, "Prepared "+prepared)
	}
	cfg.DevEcoDevice, cfg.DevEcoDir = o.DevEco, prepared
	r.Steps = append(r.Steps, "Start it with clivm up --target harmonyos --provider deveco-emu")
	return nil
}

func (r *SetupReport) setupTarget(ctx context.Context, o SetupOptions, cfg *HostConfig) error {
	effective := cfg.Effective()
	switch o.Target {
	case protocol.TargetHarmonyOS:
		if o.DevEco != "" {
			return r.setupDevEco(ctx, o, cfg)
		}
		root := first(o.Dir, effective.OpenHarmonyDir)
		if root == "" {
			return errors.New("provide --dir for OpenHarmony")
		}
		root, err := filepath.Abs(root)
		if err != nil {
			return err
		}
		if err = r.install(ctx, o, root, effective.HDCPath, cfg); errors.Is(err, errUncached) {
			r.Steps = append(r.Steps, "OpenHarmony download skipped. Run clivm setup --target harmonyos or clivm setup --target all --download.")
			return nil
		}
		return err
	case protocol.TargetAndroid:
		effective.AndroidAVD = first(o.AVD, effective.AndroidAVD)
		return r.setupAndroid(ctx, o, effective, cfg)
	case protocol.TargetMacOS:
		effective.MacOSTemplate = first(o.Dir, effective.MacOSTemplate)
		if runtime.GOOS == "darwin" {
			if err := r.buildMacTools(ctx, guestTools...); err != nil {
				return err
			}
		}
	case protocol.TargetWindows:
		effective.WindowsTemplate = first(o.Dir, effective.WindowsTemplate)
	}
	check, err := inspect(ctx, o.Target, effective)
	if err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(check.Found)) {
		r.Steps = append(r.Steps, key+" "+check.Found[key])
	}
	switch o.Target {
	case protocol.TargetIOS:
		if udid := check.Found["iOS simulator"]; udid != "" {
			cfg.IOSTemplateUDID = udid
		} else if runtime.GOOS == "darwin" && check.Found["simctl"] != "" {
			return r.createSimulator(ctx, cfg)
		} else {
			r.Steps = append(r.Steps, "Install Xcode on macOS with iOS Simulator support.")
		}
		return nil
	case protocol.TargetMacOS:
		cfg.MacOSTemplate = first(check.Found["macOS template"], cfg.MacOSTemplate)
		for _, name := range []string{"clivm-macos-helper", "clivm-vz-runner"} {
			if value := check.Optional[name]; value != "" {
				r.Steps = append(r.Steps, name+" "+value)
			}
		}
	case protocol.TargetWindows:
		cfg.WindowsTemplate = first(check.Found["Windows template"], cfg.WindowsTemplate)
		cfg.WindowsFirmware = first(check.Found["UEFI firmware"], cfg.WindowsFirmware)
	}
	if len(check.Missing) > 0 {
		r.Steps = append(r.Steps, "Missing "+strings.Join(check.Missing, ", "))
		if check.Setup != "clivm setup --target "+string(o.Target) {
			r.Steps = append(r.Steps, check.Setup)
		}
	}
	return nil
}

var errUncached = errors.New("archive is not cached")

func (r *SetupReport) install(ctx context.Context, o SetupOptions, root, explicitHDC string, cfg *HostConfig) error {
	emu, _ := defaultURLs()
	_, imageErr := harmony.ResolveImages(root)
	if imageErr != nil || o.Force {
		src, err := r.archive(ctx, o.Download, root, o.FromEmulatorZip, first(o.EmulatorURL, emu))
		if err != nil {
			return err
		}
		r.Steps = append(r.Steps, "Extract boot images")
		if !o.DryRun {
			if err := installZip(ctx, src, root, false); err != nil {
				return fmt.Errorf("emulator ZIP: %w", err)
			}
		}
	} else {
		r.Steps = append(r.Steps, "Reuse installed images")
	}
	if !o.DryRun {
		img, err := harmony.ResolveImages(root)
		if err != nil {
			return err
		}
		cfg.OpenHarmonyDir = root
		if executable(img.QEMU) == "" || executable("qemu-img") == "" {
			r.Steps = append(r.Steps, "Install QEMU with "+img.QEMU+" and qemu-img on PATH, then run clivm doctor --target harmonyos.")
		}
	}
	r.Steps = append(r.Steps, "OpenHarmony "+root)

	if !o.Force && o.FromSDKArchive == "" && o.SDKURL == "" {
		if hdc := discoverHDC(ctx, root, explicitHDC); hdc != "" {
			cfg.HDCPath = hdc
			r.Steps = append(r.Steps, "Reuse existing HDC "+hdc)
			return nil
		}
	}
	if err := r.installHDC(ctx, o, root); err != nil {
		if o.DryRun || errors.Is(err, errUncached) {
			return err
		}
		return fmt.Errorf("boot images are installed at %s. Only hdc setup failed (%w). "+
			"Set CLIVM_HDC_PATH to an existing hdc such as DevEco Studio's, "+
			"or rerun clivm setup --target harmonyos with --from-sdk-archive PATH or --sdk-url URL to install just the SDK toolchains", root, err)
	}
	cfg.HDCPath = filepath.Join(root, "toolchains", "hdc")
	r.Steps = append(r.Steps, "HDC "+cfg.HDCPath)
	return nil
}

func (r *SetupReport) installHDC(ctx context.Context, o SetupOptions, root string) error {
	_, sdk := defaultURLs()
	src, err := r.archive(ctx, o.Download, root, o.FromSDKArchive, first(o.SDKURL, sdk))
	if err != nil {
		return err
	}
	r.Steps = append(r.Steps, "Extract SDK toolchains only")
	if !o.DryRun {
		if err := installSDK(ctx, src, root); err != nil {
			return fmt.Errorf("SDK archive: %w", err)
		}
	}
	return nil
}

func (r *SetupReport) archive(ctx context.Context, download bool, root, local, remote string) (string, error) {
	if local != "" {
		if file(local) == "" && !r.DryRun {
			return "", fmt.Errorf("archive not found: %s", local)
		}
		r.Steps = append(r.Steps, "Use "+local)
		return local, nil
	}
	u, err := url.Parse(remote)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || !filepath.IsLocal(path.Base(u.Path)) || path.Base(u.Path) == "." {
		return "", fmt.Errorf("invalid archive URL %q", remote)
	}
	cache := filepath.Join(root, "cache")
	dest := filepath.Join(cache, path.Base(u.Path))
	if st, err := os.Stat(dest); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		r.Steps = append(r.Steps, "Reuse "+dest)
		return dest, nil
	}
	if !download {
		return "", errUncached
	}
	r.Steps = append(r.Steps, "Download "+remote)
	if r.DryRun {
		return dest, nil
	}
	// Cancel a transfer that stalls without progress. Large SDK archives can
	// take minutes on a slow link, so bound inactivity rather than total time.
	downloadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := time.AfterFunc(downloadIdle, cancel)
	defer timer.Stop()
	req, err := http.NewRequestWithContext(downloadCtx, http.MethodGet, remote, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() == nil && downloadCtx.Err() != nil {
			return "", fmt.Errorf("download %s stalled for %s", remote, downloadIdle)
		}
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: %s", remote, resp.Status)
	}
	if err = os.MkdirAll(cache, 0700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(cache, ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	body := &progressReader{r: resp.Body, progress: func() { timer.Reset(downloadIdle) }}
	n, err := io.Copy(tmp, io.LimitReader(body, maxArchiveDownload+1))
	if err == nil && n > maxArchiveDownload {
		err = fmt.Errorf("download %s exceeds %d bytes", remote, maxArchiveDownload)
	}
	if err != nil && ctx.Err() == nil && downloadCtx.Err() != nil {
		err = fmt.Errorf("download %s stalled for %s", remote, downloadIdle)
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return "", err
	}
	return dest, os.Rename(tmp.Name(), dest)
}

const maxArchiveDownload = 8 << 30

var downloadIdle = 60 * time.Second

type progressReader struct {
	r        io.Reader
	progress func()
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 || err == nil {
		p.progress()
	}
	return n, err
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(b)
}

// Only the nested toolchains ZIP needs random access. Stream past every
// unrelated tar member without materializing the SDK tree.
func installSDK(ctx context.Context, src, root string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(contextReader{ctx, gz})
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("no toolchains ZIP for %s/%s", runtime.GOOS, runtime.GOARCH)
		}
		if err != nil {
			return err
		}
		name := strings.ToLower(path.Base(h.Name))
		if h.Typeflag != tar.TypeReg || !strings.HasPrefix(name, "toolchains-") || !strings.HasSuffix(name, ".zip") {
			continue
		}
		member := strings.ToLower(h.Name)
		if strings.Contains(member, "windows") && runtime.GOOS != "windows" ||
			strings.Contains(member, "linux") && runtime.GOOS != "linux" ||
			strings.Contains(member, "darwin") && runtime.GOOS != "darwin" ||
			strings.Contains(name, "arm64") && runtime.GOARCH != "arm64" ||
			strings.Contains(name, "x86_64") && runtime.GOARCH != "amd64" {
			continue
		}
		if err = os.MkdirAll(root, 0700); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(root, ".toolchains-*.zip")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		_, err = io.Copy(tmp, tr)
		if err = errors.Join(err, tmp.Close()); err != nil {
			return err
		}
		return installZip(ctx, tmp.Name(), root, true)
	}
}

// Stage and validate a complete set before replacing any installed file.
// Only publish known names, leaving unrelated user files in place.
func installZip(ctx context.Context, src, root string, tools bool) error {
	z, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer z.Close()
	if err = os.MkdirAll(root, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(root, ".extract-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	seen := map[string]bool{}
	var files []string
	for _, entry := range z.File {
		if !entry.Mode().IsRegular() {
			continue
		}
		if !filepath.IsLocal(entry.Name) || strings.Contains(entry.Name, "\\") || strings.Contains("/"+entry.Name, "/../") {
			return fmt.Errorf("invalid ZIP path %q", entry.Name)
		}
		name := path.Base(entry.Name)
		mode := os.FileMode(0600)
		if tools {
			_, rel, ok := strings.Cut("/"+entry.Name, "/toolchains/")
			if !ok {
				continue
			}
			switch rel {
			case "hdc":
				mode = 0755
			case "libusb_shared.dylib", "libusb_shared.so", "hap-sign-tool.jar":
			default:
				if !strings.HasPrefix(rel, "lib/") {
					continue
				}
			}
			if path.Clean(rel) != rel || !filepath.IsLocal(rel) {
				return fmt.Errorf("invalid toolchain path %q", rel)
			}
			name = "toolchains/" + rel
		} else {
			switch name {
			case "Image", "bzImage", "system.img", "vendor.img", "ramdisk.img", "userdata.img", "updater.img":
			default:
				continue
			}
			name = "images/" + name
		}
		if seen[name] {
			return fmt.Errorf("duplicate ZIP entry %s", name)
		}
		seen[name] = true
		files = append(files, name)
		if err := extract(ctx, entry, filepath.Join(stage, name), mode); err != nil {
			return err
		}
	}
	if tools {
		if !seen["toolchains/hdc"] {
			return errors.New("missing toolchains/hdc")
		}
	} else if _, err := harmony.ResolveImages(stage); err != nil {
		return err
	}
	dest, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dest.Close()
	for _, name := range files {
		if err = dest.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		if err = dest.Rename(filepath.Join(filepath.Base(stage), name), name); err != nil {
			return err
		}
	}
	return nil
}

func extract(ctx context.Context, entry *zip.File, dest string, mode os.FileMode) error {
	in, err := entry.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	if err = os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer out.Close()
	// Preserve holes in the multi-gigabyte raw partitions.
	buf := make([]byte, 128<<10)
	zero := make([]byte, len(buf))
	var size int64
	for {
		n, err := io.ReadFull(contextReader{ctx, in}, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if n == 0 {
			break
		}
		size += int64(n)
		if bytes.Equal(buf[:n], zero[:n]) {
			_, err = out.Seek(int64(n), io.SeekCurrent)
		} else {
			_, err = out.Write(buf[:n])
		}
		if err != nil {
			return err
		}
	}
	if uint64(size) != entry.UncompressedSize64 {
		return io.ErrUnexpectedEOF
	}
	return out.Truncate(size)
}

func runTool(cmd *exec.Cmd) error {
	configureCommand(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", filepath.Base(cmd.Path), err, strings.TrimSpace(string(out)))
	}
	return nil
}
