package qemu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"clivm/internal/protocol"
	"clivm/internal/providers"
)

// SeedFiles must be in PrepareSpec.Seed. prepare.ps1 runs setup.ps1.
var SeedFiles = []string{"ClivmWinHelper.exe", "guest.json", "setup.ps1", "prepare.ps1"}

// seedLabel names the seed disc. The bootstrap command finds it by label
// because Windows assigns drive letters in device order.
const seedLabel = "CLIVMSEED"

// The command typed into the Run box. It must be ASCII and shorter than the
// Run box's 259 characters.
const bootstrapCommand = `powershell -NoProfile -ExecutionPolicy Bypass -Command "& ((Get-Volume -FileSystemLabel ` + seedLabel + `).DriveLetter + ':\prepare.ps1')"`

// PrepareSpec describes one run of PrepareWindows.
type PrepareSpec struct {
	// Source is an installed Windows template. It is only read.
	Source string
	// Output is the new template directory. It must not exist.
	Output string
	// Seed is a directory with SeedFiles.
	Seed string
	// VirtioWin is the virtio-win driver ISO.
	VirtioWin string
	// DiskSize grows the disk to at least this many bytes. setup.ps1 then
	// extends C: into the new space.
	DiskSize int64
	// Timeout bounds the whole run. Zero means 40 minutes.
	Timeout time.Duration
	// Progress receives a line for each step.
	Progress func(string)
}

// PreparedFile records in a template what clivm template prepare installed.
const PreparedFile = "clivm-prepared.json"

// PreparedRecord is the content of PreparedFile.
type PreparedRecord struct {
	PreparedAt   time.Time       `json:"prepared_at"`
	Guest        json.RawMessage `json:"guest"` // guest.json given to the helper
	HelperSHA256 string          `json:"helper_sha256"`
	Verified     bool            `json:"verified"`
	ClockSkewMS  int64           `json:"clock_skew_ms"`
}

// ReadPrepared returns the record of a template that clivm template
// prepare wrote, or nil for another template.
func ReadPrepared(dir string) *PreparedRecord {
	data, err := os.ReadFile(filepath.Join(dir, PreparedFile))
	if err != nil {
		return nil
	}
	var r PreparedRecord
	if json.Unmarshal(data, &r) != nil {
		return nil
	}
	return &r
}

// PrepareReport describes a prepared template.
type PrepareReport struct {
	Template    string            `json:"template"`
	DiskBytes   int64             `json:"disk_bytes"`
	Verified    bool              `json:"verified"`
	ClockSkewMS int64             `json:"clock_skew_ms"`
	Notes       map[string]string `json:"notes,omitempty"`
	Seconds     int               `json:"seconds"`
}

// PrepareWindows installs the virtio-win drivers and the guest helper in a
// copy of an installed Windows template, without a person at the console.
// It boots the source from NVMe, which needs no extra driver, opens an
// elevated PowerShell through the Run box and the UAC prompt with virtual
// keyboard input, and runs setup.ps1 from a seed disc. When the helper
// answers, it shuts the guest down and writes a standalone template. It then
// boots that template with cfg as clivmd would and runs the restore barrier.
//
// Requirements: the guest signs in automatically to an administrator
// account with UAC prompts on the secure desktop, and its keyboard layout
// types ASCII like a US layout. A Pinyin-style input method is switched to
// English input.
func PrepareWindows(ctx context.Context, cfg Config, spec PrepareSpec) (*PrepareReport, error) {
	start := time.Now()
	say := spec.Progress
	if say == nil {
		say = func(string) {}
	}
	if cfg.Probe == nil {
		return nil, errors.New("guest probe required")
	}
	if spec.Timeout == 0 {
		spec.Timeout = 40 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()
	for _, name := range SeedFiles {
		if _, err := os.Stat(filepath.Join(spec.Seed, name)); err != nil {
			return nil, fmt.Errorf("seed: %w", err)
		}
	}
	if _, err := os.Stat(spec.VirtioWin); err != nil {
		return nil, fmt.Errorf("virtio-win ISO: %w", err)
	}
	out, err := filepath.Abs(spec.Output)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		return nil, fmt.Errorf("%s already exists", out)
	}
	if cfg.DiagnosticsDir == "" {
		cfg.DiagnosticsDir = filepath.Join(filepath.Dir(out), "diagnostics")
	}
	cfg = NewWindowsHVFProvider(cfg).cfg
	work, err := os.MkdirTemp(filepath.Dir(out), ".prepare-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)

	seed := filepath.Join(work, "seed.iso")
	if err = makeISO(ctx, spec.Seed, seedLabel, seed); err != nil {
		return nil, err
	}
	// Windows creates the viostor service only for a device that uses it.
	probe := filepath.Join(work, "probe.qcow2")
	if b, err := exec.CommandContext(ctx, cfg.QEMUImg, "create", "-q", "-f", "qcow2", probe, "64M").CombinedOutput(); err != nil {
		return nil, fmt.Errorf("qemu-img create: %w: %s", err, b)
	}
	virtio, err := filepath.Abs(spec.VirtioWin)
	if err != nil {
		return nil, err
	}
	setup := cfg
	setup.DiskBus, setup.DisplayDevice, setup.Resolution = DiskBusNVMe, "ramfb", ""
	setup.ExtraArgs = []string{
		"-drive", "if=none,id=virtio-win,media=cdrom,readonly=on,file=" + escapeOption(virtio), "-device", "usb-storage,drive=virtio-win",
		"-drive", "if=none,id=seed,media=cdrom,readonly=on,file=" + escapeOption(seed), "-device", "usb-storage,drive=seed",
		"-drive", "if=none,id=probe,format=qcow2,file=" + escapeOption(probe), "-device", "virtio-blk-pci,drive=probe",
	}
	p := NewWindowsHVFProvider(setup)
	const id = "prepare"
	h, err := p.Create(ctx, providers.InstanceSpec{InstanceID: id, TemplateDir: spec.Source, WorkDir: work, Recipe: protocol.EnvironmentRecipe{Target: setup.Target}})
	if err != nil {
		return nil, err
	}
	defer p.Destroy(context.WithoutCancel(ctx), id)
	overlay := filepath.Join(h.WorkDir, disk)
	if size, err := diskSize(overlay); err != nil {
		return nil, err
	} else if spec.DiskSize > size {
		say(fmt.Sprintf("Growing the disk from %d to %d GiB", size>>30, spec.DiskSize>>30))
		if err = p.image(ctx, "resize", "-q", overlay, strconv.FormatInt(spec.DiskSize, 10)); err != nil {
			return nil, err
		}
	}

	say("Starting Windows from NVMe with the virtio-win and seed discs")
	if err = p.Start(ctx, id); err != nil {
		return nil, err
	}
	g := &console{p: p, id: id}
	fail := func(step string, err error) error {
		err = fmt.Errorf("%s: %w", step, err)
		if path := g.save("prepare"); path != "" {
			err = fmt.Errorf("%w\n  screen: %s", err, path)
		}
		return err
	}
	say("Waiting for the desktop")
	if err = g.waitDesktop(ctx); err != nil {
		return nil, fail("desktop", err)
	}
	say("Opening an elevated PowerShell")
	if err = g.openRun(ctx); err != nil {
		return nil, fail("Run box", err)
	}
	if err = g.englishInput(ctx); err != nil {
		return nil, fail("input method", err)
	}
	if err = g.elevate(ctx, bootstrapCommand); err != nil {
		return nil, fail("elevation", err)
	}
	say("Installing the drivers and the guest helper. Windows shuts down when setup.ps1 is done")
	if err = g.waitShutdown(ctx, 30*time.Minute, 4*time.Minute); err != nil {
		return nil, fail("setup.ps1", fmt.Errorf("%w. The PowerShell window on the screen shows setup.ps1 output, and C:\\Clivm\\prepare.log in the guest has the full log", err))
	}

	say("Writing " + out)
	tmp, err := os.MkdirTemp(filepath.Dir(out), ".template-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	err = p.withInstance(id, func(i *instance) error {
		if err := p.copyPlatform(i.dir, tmp); err != nil {
			return err
		}
		input := "driver=qcow2,file.filename=" + escapeOption(overlay) + ",backing.read-only=on,backing.file.locking=off"
		return p.image(ctx, "convert", "--image-opts", "-O", "qcow2", input, filepath.Join(tmp, disk))
	})
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(tmp, 0755); err != nil {
		return nil, err
	}
	if err = os.Rename(tmp, out); err != nil {
		return nil, err
	}

	report := &PrepareReport{Template: out, Notes: TemplateNotes(out)}
	report.DiskBytes, _ = diskSize(filepath.Join(out, disk))
	// The record selects the display device, so write it before the check too.
	if err = writePrepared(spec.Seed, out, report); err != nil {
		return nil, err
	}
	say("Checking the new template as clivmd starts it")
	report.ClockSkewMS, err = verifyTemplate(ctx, cfg, out, work)
	report.Verified = err == nil
	if werr := writePrepared(spec.Seed, out, report); werr != nil && err == nil {
		err = werr
	}
	report.Seconds = int(time.Since(start).Seconds())
	if err != nil {
		return report, fmt.Errorf("%s was written, but a session failed to start from it: %w", out, err)
	}
	return report, nil
}

func writePrepared(seed, out string, report *PrepareReport) error {
	guest, err := os.ReadFile(filepath.Join(seed, "guest.json"))
	if err != nil {
		return err
	}
	helper, err := digest(filepath.Join(seed, "ClivmWinHelper.exe"))
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(PreparedRecord{PreparedAt: time.Now().UTC(), Guest: json.RawMessage(guest), HelperSHA256: helper,
		Verified: report.Verified, ClockSkewMS: report.ClockSkewMS}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, PreparedFile), append(b, '\n'), 0644)
}

// verifyTemplate boots dir with cfg and runs the restore barrier.
func verifyTemplate(ctx context.Context, cfg Config, dir, work string) (int64, error) {
	p := NewWindowsHVFProvider(cfg)
	const id = "verify"
	if _, err := p.Create(ctx, providers.InstanceSpec{InstanceID: id, TemplateDir: dir, WorkDir: work, Recipe: protocol.EnvironmentRecipe{Target: cfg.Target}}); err != nil {
		return 0, err
	}
	defer p.Destroy(context.WithoutCancel(ctx), id)
	if err := p.Start(ctx, id); err != nil {
		return 0, err
	}
	// The first boot with new devices installs their drivers.
	p.barrierWait = 5 * time.Minute
	r, err := p.VerifyRestoreBarrier(ctx, id)
	if err == nil && r.FailureReason != "" {
		err = errors.New(r.FailureReason)
	}
	return r.ClockSkewMS, err
}

// makeISO writes dir to an ISO 9660 image with Joliet names.
func makeISO(ctx context.Context, dir, label, out string) error {
	var cmd *exec.Cmd
	if path, err := exec.LookPath("hdiutil"); err == nil {
		cmd = exec.CommandContext(ctx, path, "makehybrid", "-quiet", "-iso", "-joliet", "-default-volume-name", label, "-o", out, dir)
	} else {
		for _, tool := range []string{"xorriso", "mkisofs", "genisoimage"} {
			path, err := exec.LookPath(tool)
			if err != nil {
				continue
			}
			args := []string{"-quiet", "-J", "-R", "-V", label, "-o", out, dir}
			if tool == "xorriso" {
				args = append([]string{"-as", "mkisofs"}, args...)
			}
			cmd = exec.CommandContext(ctx, path, args...)
			break
		}
	}
	if cmd == nil {
		return errors.New("making the seed disc needs hdiutil, xorriso, mkisofs or genisoimage")
	}
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", filepath.Base(cmd.Path), err, bytes.TrimSpace(b))
	}
	return nil
}

// console drives the guest with the virtual keyboard and watches the
// screen through QMP. It needs no software in the guest.
type console struct {
	p  *WindowsHVFProvider
	id string
}

func (g *console) qmp(ctx context.Context, fn func(*QMPClient) error) error {
	return g.p.withInstance(g.id, func(i *instance) error {
		if i.vm == nil {
			return errors.New("QEMU is not running")
		}
		select {
		case <-i.vm.done:
			return g.p.startupError(i, errors.New("QEMU exited"))
		default:
		}
		return i.command(ctx, fn)
	})
}

func (g *console) keys(ctx context.Context, keys ...string) error {
	return g.qmp(ctx, func(c *QMPClient) error { return c.SendKeys(ctx, keys...) })
}

func (g *console) text(ctx context.Context, s string) error {
	return g.qmp(ctx, func(c *QMPClient) error { return c.TypeText(ctx, s) })
}

func (g *console) frame(ctx context.Context) (image.Image, error) {
	data, _, _, err := g.p.CaptureFrame(ctx, g.id)
	if err != nil {
		return nil, err
	}
	return png.Decode(bytes.NewReader(data))
}

// save writes the current screen to the diagnostics directory.
func (g *console) save(name string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	data, _, _, err := g.p.CaptureFrame(ctx, g.id)
	if err != nil || os.MkdirAll(g.p.cfg.DiagnosticsDir, 0700) != nil {
		return ""
	}
	path := filepath.Join(g.p.cfg.DiagnosticsDir, name+"-"+time.Now().Format("20060102-150405")+".png")
	if os.WriteFile(path, data, 0600) != nil {
		return ""
	}
	return path
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// changed returns the fraction of pixels that differ visibly.
func changed(a, b image.Image) float64 {
	if a == nil || b == nil || a.Bounds() != b.Bounds() {
		return 1
	}
	r := a.Bounds()
	var diff, total int
	for y := r.Min.Y; y < r.Max.Y; y += 2 {
		for x := r.Min.X; x < r.Max.X; x += 2 {
			total++
			r1, g1, b1, _ := a.At(x, y).RGBA()
			r2, g2, b2, _ := b.At(x, y).RGBA()
			if far(r1, r2) || far(g1, g2) || far(b1, b2) {
				diff++
			}
		}
	}
	return float64(diff) / float64(max(total, 1))
}

func far(a, b uint32) bool { return a>>8 > b>>8+24 || b>>8 > a>>8+24 }

// dark reports a screen that is mostly black, as during firmware and boot.
func dark(img image.Image) bool {
	r := img.Bounds()
	var lit, total int
	for y := r.Min.Y; y < r.Max.Y; y += 8 {
		for x := r.Min.X; x < r.Max.X; x += 8 {
			total++
			if cr, cg, cb, _ := img.At(x, y).RGBA(); cr>>8+cg>>8+cb>>8 > 90 {
				lit++
			}
		}
	}
	return lit*5 < total
}

// waitDesktop waits until the screen is lit and still for 15 seconds, so
// that apps started at sign-in have opened their windows.
func (g *console) waitDesktop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	start := time.Now()
	var last image.Image
	still := 0
	for {
		if err := pause(ctx, 3*time.Second); err != nil {
			return fmt.Errorf("the screen did not settle on a desktop: %w", err)
		}
		img, err := g.frame(ctx)
		if err != nil {
			return err
		}
		if last != nil && changed(last, img) < 0.002 && !dark(img) {
			still++
		} else {
			still = 0
		}
		last = img
		if still >= 5 && time.Since(start) > 45*time.Second {
			return nil
		}
	}
}

// openRun closes the Start menu that first logon opens and opens the Run box.
// Until the shell is ready, as on the Welcome screen, Windows+R does nothing.
func (g *console) openRun(ctx context.Context) error {
	for deadline := time.Now().Add(4 * time.Minute); time.Now().Before(deadline); {
		for _, step := range [][]string{{"esc"}, {"esc"}} {
			if err := g.keys(ctx, step...); err != nil {
				return err
			}
			if err := pause(ctx, 700*time.Millisecond); err != nil {
				return err
			}
		}
		before, err := g.frame(ctx)
		if err != nil {
			return err
		}
		if err = g.keys(ctx, "meta_l", "r"); err != nil {
			return err
		}
		if err = pause(ctx, 2500*time.Millisecond); err != nil {
			return err
		}
		after, err := g.frame(ctx)
		if err != nil {
			return err
		}
		if changed(before, after) > 0.01 {
			return nil
		}
		if err = pause(ctx, 10*time.Second); err != nil {
			return err
		}
	}
	return errors.New("Windows+R did not open the Run box. Check that the guest signs in automatically")
}

// englishInput makes sure letters reach the Run box directly. An input
// method in Chinese mode opens a candidate window for a typed letter, which
// changes far more of the screen than the letter itself. Shift switches
// Microsoft Pinyin to English input. A sample counts only if Backspace
// restores the screen, so that a window opening elsewhere is not mistaken
// for a candidate window.
func (g *console) englishInput(ctx context.Context) error {
	toggled := false
	for attempt := 0; attempt < 8; attempt++ {
		before, err := g.frame(ctx)
		if err != nil {
			return err
		}
		// No Run box history entry starts with q, so autocomplete stays shut.
		if err = g.text(ctx, "q"); err != nil {
			return err
		}
		if err = pause(ctx, time.Second); err != nil {
			return err
		}
		typed, err := g.frame(ctx)
		if err != nil {
			return err
		}
		if err = g.keys(ctx, "backspace"); err != nil {
			return err
		}
		if err = pause(ctx, 700*time.Millisecond); err != nil {
			return err
		}
		after, err := g.frame(ctx)
		if err != nil {
			return err
		}
		switch {
		case changed(before, after) > 0.002:
			// Something else changed the screen. Sample again.
			if err = pause(ctx, 2*time.Second); err != nil {
				return err
			}
		case changed(before, typed) < 0.006:
			return nil
		case toggled:
			return errors.New("typed letters keep opening an input method window. Switch the guest to an English keyboard layout")
		default:
			if err = g.keys(ctx, "shift"); err != nil {
				return err
			}
			toggled = true
			if err = pause(ctx, 500*time.Millisecond); err != nil {
				return err
			}
		}
	}
	return errors.New("the screen kept changing while checking the input method")
}

// elevate runs command as administrator from the Run box and accepts the
// UAC prompt, which dims the whole screen on the secure desktop.
func (g *console) elevate(ctx context.Context, command string) error {
	if err := g.text(ctx, command); err != nil {
		return err
	}
	before, err := g.frame(ctx)
	if err != nil {
		return err
	}
	if err = g.keys(ctx, "ctrl", "shift", "ret"); err != nil {
		return err
	}
	for i := 0; i < 10; i++ {
		if err = pause(ctx, time.Second); err != nil {
			return err
		}
		img, err := g.frame(ctx)
		if err != nil {
			return err
		}
		// The secure desktop dims everything behind the prompt.
		if changed(before, img) > 0.5 {
			// Focus starts on No. Left moves it to Yes.
			if err = pause(ctx, 500*time.Millisecond); err != nil {
				return err
			}
			if err = g.keys(ctx, "left"); err != nil {
				return err
			}
			if err = pause(ctx, 300*time.Millisecond); err != nil {
				return err
			}
			return g.keys(ctx, "ret")
		}
	}
	// No prompt: UAC is off and the command already runs elevated.
	return nil
}

// waitShutdown waits for the guest to power off. A screen that stays the
// same for idle means setup.ps1 stopped at an error or a prompt.
func (g *console) waitShutdown(ctx context.Context, limit, idle time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var last image.Image
	since := time.Now()
	for {
		var exited bool
		err := g.p.withInstance(g.id, func(i *instance) error {
			select {
			case <-i.vm.done:
			default:
				return nil
			}
			exited = true
			if i.vm.err != nil {
				return g.p.startupError(i, i.vm.err)
			}
			// --terminate makes swtpm exit on QEMU disconnect. Wait for its
			// final state write.
			if i.chip != nil {
				select {
				case <-i.chip.done:
				case <-ctx.Done():
					return ctx.Err()
				}
				if i.chip.err != nil {
					return i.chip.err
				}
			}
			i.stop()
			return nil
		})
		if exited || err != nil {
			return err
		}
		if img, err := g.frame(ctx); err == nil {
			if changed(last, img) > 0.0005 {
				last, since = img, time.Now()
			} else if time.Since(since) > idle {
				return fmt.Errorf("the screen has not changed for %s", idle)
			}
		}
		if err := pause(ctx, 5*time.Second); err != nil {
			return fmt.Errorf("Windows did not shut down within %s", limit)
		}
	}
}

// ParseSize reads sizes such as 64G, 64GiB, 65536M or a byte count.
func ParseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	t = strings.TrimSuffix(strings.TrimSuffix(t, "IB"), "B")
	shift := 0
	switch {
	case strings.HasSuffix(t, "T"):
		shift = 40
	case strings.HasSuffix(t, "G"):
		shift = 30
	case strings.HasSuffix(t, "M"):
		shift = 20
	case strings.HasSuffix(t, "K"):
		shift = 10
	}
	if shift > 0 {
		t = t[:len(t)-1]
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n <= 0 || n > 1<<(63-shift)-1 {
		return 0, fmt.Errorf("invalid size %q: use a number with K, M, G or T, for example 64G", s)
	}
	return n << shift, nil
}
