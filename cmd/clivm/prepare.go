package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"clivm/internal/adapters/windows"
	"clivm/internal/bootstrap"
	p "clivm/internal/protocol"
	"clivm/internal/providers/qemu"
	"clivm/internal/storage"
	"clivm/internal/template"
)

// virtioWinURL is the stable virtio-win release published by the Fedora
// virtualization team.
const virtioWinURL = "https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/stable-virtio/virtio-win.iso"

type prepareOptions struct {
	source, name, out       string
	virtio, helper          string
	ipsw                    string
	download                bool
	appID, executable, json string
	roots                   []string
	diskSize                string
}

type guestConfig struct {
	AppID      string   `json:"app_id"`
	Executable string   `json:"executable"`
	Roots      []string `json:"roots"`
}

// prepareWindows turns an installed Windows template into one clivmd can
// run: virtio-win drivers, the guest helper, its firewall rule, the UEFI boot
// entry, the UTC hardware clock and a larger C: drive.
func (c *command) prepareWindows(o prepareOptions, root string) (any, error) {
	if o.source == "" || o.name == "" {
		return nil, errors.New("expected template prepare --target windows --source TEMPLATE --name NAME")
	}
	// A bare name can be a template in --out, where an earlier prepare
	// wrote it, or in the registry.
	source := o.source
	if filepath.Base(source) == source {
		for _, dir := range []string{".", o.out, root} {
			if _, err := os.Stat(filepath.Join(dir, source, "disk.qcow2")); err == nil {
				source = filepath.Join(dir, source)
				break
			}
		}
	}
	if _, err := os.Stat(filepath.Join(source, "disk.qcow2")); err != nil {
		return nil, fmt.Errorf("%s is not a Windows template: %w", source, err)
	}
	if strings.ContainsAny(o.name, `/\`) || o.name == "." || o.name == ".." {
		return nil, fmt.Errorf("invalid template name %q", o.name)
	}
	out := filepath.Join(o.out, o.name)
	if _, err := os.Lstat(out); err == nil {
		return nil, fmt.Errorf("%s already exists. Choose another --name or remove it", out)
	}
	size, err := qemu.ParseSize(o.diskSize)
	if err != nil {
		return nil, err
	}
	say := func(line string) { fmt.Fprintf(os.Stderr, "%s  %s\n", time.Now().Format("15:04:05"), line) }

	guest, err := guestJSON(o)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(o.out, 0755); err != nil {
		return nil, err
	}
	seed, err := os.MkdirTemp(o.out, ".seed-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(seed)
	helper, err := findHelper(c.ctx, o.helper, source, seed, say)
	if err != nil {
		return nil, err
	}
	if _, err := storage.NewDriver().CloneFile(c.ctx, helper, filepath.Join(seed, "ClivmWinHelper.exe")); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(seed, "guest.json"), guest, 0644); err != nil {
		return nil, err
	}
	for _, name := range []string{"setup.ps1", "prepare.ps1"} {
		data, err := template.GuestFile(p.TargetWindows, name)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(seed, name), data, 0644); err != nil {
			return nil, err
		}
	}
	virtio, err := findVirtioWin(c.ctx, o.virtio, o.download, say)
	if err != nil {
		return nil, err
	}

	cfg, err := qemu.ConfigFromEnv()
	if err != nil {
		return nil, err
	}
	if cfg.KernelPath != "" {
		return nil, errors.New("unset CLIVM_QEMU_KERNEL: it starts a Linux guest instead of Windows")
	}
	cfg.Probe, cfg.Reach, cfg.SyncClock = windows.ProbeGuest, windows.ReachGuest, windows.SyncGuestClock
	if cfg.Firmware == "" {
		saved, _ := bootstrap.LoadHostConfig()
		cfg.Firmware = saved.Effective().WindowsFirmware
	}
	if cfg.Firmware == "" {
		cfg.Firmware = bootstrap.WindowsFirmware(source)
	}
	if cfg.Firmware == "" {
		return nil, errors.New("no UEFI firmware found. Install QEMU or set CLIVM_QEMU_FIRMWARE")
	}
	cfg.DiagnosticsDir = filepath.Join(o.out, ".prepare-diagnostics")
	report, err := qemu.PrepareWindows(c.ctx, cfg, qemu.PrepareSpec{
		Source: source, Output: out, Seed: seed, VirtioWin: virtio, DiskSize: size, Progress: say,
	})
	if err == nil {
		if note := useTemplateNote(out); note != "" {
			if report.Notes == nil {
				report.Notes = map[string]string{}
			}
			report.Notes["next"] = note
		}
	}
	return report, err
}

// useTemplateNote says how to make clivmd start Windows sessions from a new
// template, unless the host configuration or the environment names it
// already. Otherwise clivmd keeps the unprepared source, as it looks for
// win11-arm64 and similar names in the registry.
func useTemplateNote(out string) string {
	if abs, err := filepath.Abs(out); err == nil {
		out = abs
	}
	saved, _ := bootstrap.LoadHostConfig()
	current := saved.Effective().WindowsTemplate
	if current != "" && filepath.Clean(current) == out {
		return ""
	}
	from := "the first Windows template it finds"
	if current != "" {
		from = current
	}
	return fmt.Sprintf("clivmd starts Windows sessions from %s. To use this template, run clivm setup --target windows --dir %s", from, out)
}

func guestJSON(o prepareOptions) ([]byte, error) {
	if o.json != "" {
		if o.appID != "" || o.executable != "" || len(o.roots) > 0 {
			return nil, errors.New("use --guest-json or --app-id with --executable, not both")
		}
		data, err := os.ReadFile(o.json)
		if err != nil {
			return nil, err
		}
		var g guestConfig
		if err := json.Unmarshal(data, &g); err != nil {
			return nil, fmt.Errorf("%s: %w", o.json, err)
		}
		o.appID, o.executable, o.roots = g.AppID, g.Executable, g.Roots
	}
	if o.appID == "" || o.executable == "" {
		return nil, errors.New(`the guest helper serves one app: pass --app-id ID --executable 'C:\Path\App.exe' [--root '%APPDATA%/App'], or --guest-json FILE`)
	}
	if !strings.Contains(o.executable, `\`) || !strings.HasSuffix(strings.ToLower(o.executable), ".exe") {
		return nil, fmt.Errorf("--executable %q must be a full Windows path to an .exe", o.executable)
	}
	if o.roots == nil {
		o.roots = []string{}
	}
	return json.MarshalIndent(guestConfig{o.appID, o.executable, o.roots}, "", "  ")
}

// findHelper returns ClivmWinHelper.exe: --helper, the template's
// provisioning folder, or a build from a CLIVM source checkout.
func findHelper(ctx context.Context, flag, source, work string, say func(string)) (string, error) {
	if flag != "" {
		return flag, nil
	}
	staged := filepath.Join(source, "provisioning", "ClivmWinHelper.exe")
	if _, err := os.Stat(staged); err == nil {
		return staged, nil
	}
	script := ""
	if dir, err := os.Getwd(); err == nil {
		for ; ; dir = filepath.Dir(dir) {
			candidate := filepath.Join(dir, "native", "win-helper", "build.sh")
			if _, err := os.Stat(candidate); err == nil {
				script = candidate
				break
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	dotnet := os.Getenv("DOTNET")
	if dotnet == "" {
		dotnet, _ = exec.LookPath("dotnet")
	}
	if script == "" || dotnet == "" {
		return "", errors.New("pass --helper PATH to ClivmWinHelper.exe. To build it, run native/win-helper/build.sh OUT_DIR in a CLIVM checkout with the .NET 8 SDK")
	}
	say("Building ClivmWinHelper.exe with " + dotnet)
	dir := filepath.Join(work, "helper")
	cmd := exec.CommandContext(ctx, script, dir)
	cmd.Env = append(os.Environ(), "DOTNET="+dotnet)
	if b, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build.sh: %w\n%s", err, tail(b))
	}
	return filepath.Join(dir, "ClivmWinHelper.exe"), nil
}

func tail(b []byte) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.Join(lines[max(0, len(lines)-15):], "\n")
}

// findVirtioWin returns --virtio-win, a cached download, or a new download.
func findVirtioWin(ctx context.Context, flag string, download bool, say func(string)) (string, error) {
	if flag != "" {
		if download {
			return "", errors.New("use --virtio-win or --download, not both")
		}
		return flag, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	cached := filepath.Join(home, ".clivm", "cache", "virtio-win.iso")
	if _, err := os.Stat(cached); err == nil {
		return cached, nil
	}
	if !download {
		return "", fmt.Errorf("pass --virtio-win PATH to the virtio-win driver ISO, or --download to fetch it from %s to %s", virtioWinURL, cached)
	}
	say("Downloading " + virtioWinURL)
	if err := fetch(ctx, virtioWinURL, cached); err != nil {
		return "", fmt.Errorf("download virtio-win: %w", err)
	}
	return cached, nil
}

func fetch(ctx context.Context, url, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, res.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".download-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = io.Copy(tmp, res.Body); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}
